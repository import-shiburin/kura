package plan

import (
	"errors"
	"fmt"
	"slices"
	"sort"

	"kura/internal/catalog"
	"kura/internal/scan"
)

// Volume is what the packer decided goes on one unit of media.
type Volume struct {
	ID       string `json:"id"`
	Capacity int64  `json:"capacity"` // usable bytes, net of Reserved
	Reserved int64  `json:"reserved"`
	Used     int64  `json:"used"`

	Items   []Item  `json:"items"` // the grouped view, for reading the plan by eye
	Splits  []Entry `json:"-"`
	Entries []Entry `json:"entries"` // all a writer reads: Item.Files is not in the plan file
}

// Entry is one file, or one fragment of a split file, bound for a volume.
type Entry struct {
	Path      string `json:"path"`
	Source    string `json:"source,omitempty"` // when not Path: a snapshot, or a symlinked root
	Size      int64  `json:"size"`             // a fragment's own length when split
	ModTime   int64  `json:"mtime"`
	Container string `json:"container,omitempty"` // the tar this file goes inside

	Offset   int64 `json:"offset,omitempty"`
	Part     int   `json:"part,omitempty"`
	OfParts  int   `json:"of_parts,omitempty"`
	FileSize int64 `json:"file_size,omitempty"` // the whole file a fragment belongs to
}

func (e *Entry) ReadFrom() string {
	if e.Source != "" {
		return e.Source
	}
	return e.Path
}

func (e *Entry) Split() bool { return e.OfParts > 1 }

func (v *Volume) Free() int64 { return v.Capacity - v.Used }

func splitOf(f *scan.File, offset, length int64) Entry {
	return Entry{Path: f.Path, Source: f.Real, ModTime: f.ModTime, FileSize: f.Size, Offset: offset, Size: length}
}

const Format = "kura-plan/1"

type Plan struct {
	Format     string `json:"_format"`
	Generation int    `json:"generation"`
	Created    string `json:"created"`

	// These pair the plan with its catalog (DESIGN §10.2).
	Archive string `json:"archive,omitempty"`
	ID      string `json:"id,omitempty"`

	Volumes []*Volume `json:"volumes"`

	// settled without writing a byte; the scan that found them does not reach the writer
	Deleted   []string          `json:"deleted,omitempty"`
	Reused    []*catalog.Record `json:"reused,omitempty"`    // content already on media
	Refreshed []Refreshed       `json:"refreshed,omitempty"` // read identical, stat data moved

	SavedBySplit int `json:"-"` // volumes compact dissolved, for the report
}

type Refreshed struct {
	Path string `json:"path"`
	catalog.Stat
}

type PackOptions struct {
	Capacity        int64 // raw capacity of a blank volume
	Headroom        int64 // bytes held back on every volume
	AllowSplit      bool
	SplitMin        int64 // smallest hole worth splitting a file into
	NamePrefix      string
	Taken           []string // IDs in service, skipped: numbering starts at 1 every run
	MetadataReserve int64    // header and catalog copies: certain to be used, unlike Headroom
}

// Pack is First-Fit-Decreasing: filling in directory order strands up to the
// largest file per volume.
func Pack(items []Item, opt PackOptions) (*Plan, error) {
	p := &Plan{Format: Format}
	usable := opt.Capacity - opt.Headroom - opt.MetadataReserve
	if usable <= 0 {
		return nil, fmt.Errorf("headroom and metadata reserve (%s) leave nothing of a %s volume",
			FormatBytes(opt.Headroom+opt.MetadataReserve), FormatBytes(opt.Capacity))
	}

	ordered := append([]Item(nil), items...)
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].Size != ordered[j].Size {
			return ordered[i].Size > ordered[j].Size
		}
		return ordered[i].Name < ordered[j].Name
	})

	taken := make(map[string]bool, len(opt.Taken))
	for _, id := range opt.Taken {
		taken[id] = true
	}
	next := 1
	newVolume := func() *Volume {
		for taken[fmt.Sprintf("%s%03d", opt.NamePrefix, next)] {
			next++
		}
		v := &Volume{
			ID:       fmt.Sprintf("%s%03d", opt.NamePrefix, next),
			Capacity: usable,
			Reserved: opt.Headroom + opt.MetadataReserve,
		}
		next++
		p.Volumes = append(p.Volumes, v)
		return v
	}

	var errs []error
	for _, it := range ordered {
		if place(p.Volumes, it) {
			continue
		}
		if it.Size > usable {
			switch { // only a file can span volumes, and framing lifts a group past -max-group
			case len(it.Files) != 1:
				errs = append(errs, fmt.Errorf("%s is %s, more than a volume's %s holds; lower -max-group",
					it.Name, FormatBytes(it.Size), FormatBytes(usable)))
			case !opt.AllowSplit:
				errs = append(errs, fmt.Errorf("%s is %s, larger than one volume; enable -allow-split to store it",
					it.Name, FormatBytes(it.Size)))
			default:
				spreadOversized(p, it.Files[0], opt.SplitMin, newVolume)
			}
			continue
		}
		v := newVolume()
		v.Items = append(v.Items, it)
		v.Used += it.Size
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	if opt.AllowSplit {
		p.SavedBySplit = compact(p, opt.SplitMin)
	}
	return p, nil
}

func place(volumes []*Volume, it Item) bool {
	for _, v := range volumes {
		if v.Free() >= it.Size {
			v.Items = append(v.Items, it)
			v.Used += it.Size
			return true
		}
	}
	return false
}

// worthCutting is false for an empty hole even at a zero splitMin, which would
// take fragments of nothing forever.
func worthCutting(free, splitMin int64) bool { return free > 0 && free >= splitMin }

func spreadOversized(p *Plan, f *scan.File, splitMin int64, newVolume func() *Volume) {
	var placed []*Volume
	var offset int64
	for offset < f.Size {
		var v *Volume
		if i := slices.IndexFunc(p.Volumes, func(v *Volume) bool { return worthCutting(v.Free(), splitMin) }); i >= 0 {
			v = p.Volumes[i]
		} else {
			v = newVolume()
		}
		n := min(v.Free(), f.Size-offset)
		v.Splits = append(v.Splits, splitOf(f, offset, n))
		v.Used += n
		offset += n
		placed = append(placed, v)
	}
	for i, v := range placed {
		s := &v.Splits[len(v.Splits)-1]
		s.Part, s.OfParts = i+1, len(placed)
	}
}

// compact returns how many trailing volumes it dissolved into the others' free space.
func compact(p *Plan, splitMin int64) int {
	saved := 0
	for len(p.Volumes) > 1 {
		last := p.Volumes[len(p.Volumes)-1]
		if len(last.Splits) > 0 {
			break
		}
		if !drain(last, p.Volumes[:len(p.Volumes)-1], splitMin) {
			break
		}
		p.Volumes = p.Volumes[:len(p.Volumes)-1]
		saved++
	}
	return saved
}

type move struct {
	volume int
	item   Item
}

type frag struct {
	volume int
	offset int64
	length int64
}

type fragmented struct {
	file  *scan.File
	frags []frag
}

// drain moves all of src onto dst, or nothing. A container moves whole: split,
// its members would be costed short of their framing and multiply the objects.
func drain(src *Volume, dst []*Volume, splitMin int64) bool {
	var units []Item
	for _, it := range src.Items {
		for _, f := range it.Loose {
			units = append(units, Item{Name: f.Path, Size: f.Size, Count: 1,
				Files: []*scan.File{f}, Loose: []*scan.File{f}})
		}
		for _, c := range it.Containers {
			units = append(units, Item{Name: it.Name, Size: c.Size, Count: len(c.Files), Dir: it.Dir,
				Files: c.Files, Containers: []Container{c}})
		}
	}
	sort.SliceStable(units, func(i, j int) bool { return units[i].Size > units[j].Size })

	free := make([]int64, len(dst))
	var total int64
	for i, v := range dst {
		free[i] = v.Free()
		total += free[i]
	}
	if total < src.Used {
		return false
	}

	var moves []move
	var leftovers []*scan.File
	for _, u := range units {
		i := slices.IndexFunc(free, func(n int64) bool { return n >= u.Size })
		switch {
		case i >= 0:
			free[i] -= u.Size
			moves = append(moves, move{volume: i, item: u})
		case len(u.Containers) > 0:
			return false
		default:
			leftovers = append(leftovers, u.Loose[0])
		}
	}

	var cuts []fragmented
	for _, f := range leftovers {
		var frags []frag
		var offset int64
		for offset < f.Size {
			idx := slices.IndexFunc(free, func(n int64) bool { return worthCutting(n, splitMin) })
			if idx < 0 {
				return false
			}
			n := min(free[idx], f.Size-offset)
			free[idx] -= n
			frags = append(frags, frag{volume: idx, offset: offset, length: n})
			offset += n
		}
		cuts = append(cuts, fragmented{file: f, frags: frags})
	}

	for _, m := range moves {
		dst[m.volume].Items = append(dst[m.volume].Items, m.item)
	}
	for _, c := range cuts {
		for i, fr := range c.frags {
			sp := splitOf(c.file, fr.offset, fr.length)
			sp.Part, sp.OfParts = i+1, len(c.frags)
			dst[fr.volume].Splits = append(dst[fr.volume].Splits, sp)
		}
	}
	for i, v := range dst {
		v.Used = v.Capacity - free[i]
	}
	return true
}

// FormatBytes uses decimal units, the way media capacities are quoted.
func FormatBytes(n int64) string {
	const unit = 1000
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit && exp < 4; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.2f %cB", float64(n)/float64(div), "kMGTP"[exp])
}

func (p *Plan) Finalize(d *scan.Delta) {
	p.Deleted = make([]string, 0, len(d.Deleted))
	for _, rec := range d.Deleted {
		p.Deleted = append(p.Deleted, rec.Path)
	}
	p.Reused = make([]*catalog.Record, 0, len(d.Reused))
	for _, r := range d.Reused {
		p.Reused = append(p.Reused, reuseRecord(r, p.Generation))
	}
	p.Refreshed = make([]Refreshed, 0, len(d.Refreshed))
	for _, f := range d.Refreshed {
		p.Refreshed = append(p.Refreshed, Refreshed{Path: f.Path, Stat: statOf(f)})
	}
	for _, v := range p.Volumes {
		v.buildEntries()
	}
}

// Unplaced is every file the volumes do not carry in full. It reads Entries,
// all a writer sees, so it catches a file however grouping or packing dropped it.
func (p *Plan) Unplaced(files []*scan.File) []*scan.File {
	carried := make(map[string]int64)
	for _, v := range p.Volumes {
		for _, e := range v.Entries {
			carried[e.Path] += e.Size
		}
	}
	var out []*scan.File
	for _, f := range files {
		if n, ok := carried[f.Path]; !ok || n != f.Size {
			out = append(out, f)
		}
	}
	return out
}

func (v *Volume) buildEntries() {
	for _, it := range v.Items {
		for _, f := range it.Loose {
			v.Entries = append(v.Entries, entryOf(f, ""))
		}
		for _, c := range it.Containers {
			for _, f := range c.Files {
				v.Entries = append(v.Entries, entryOf(f, c.Name))
			}
		}
	}
	v.Entries = append(v.Entries, v.Splits...)
	sort.Slice(v.Entries, func(i, j int) bool { // path order keeps an LTFS copy sequential
		if v.Entries[i].Path != v.Entries[j].Path {
			return v.Entries[i].Path < v.Entries[j].Path
		}
		return v.Entries[i].Offset < v.Entries[j].Offset
	})
}

func reuseRecord(r scan.Reuse, gen int) *catalog.Record {
	rec := *r.From
	rec.Path = r.To.Path
	rec.Gen = gen
	rec.DeletedGen = 0 // the matched version may be long tombstoned: re-added content is what reuse is for
	rec.SetStat(statOf(r.To))
	rec.Parts = append([]catalog.Part(nil), r.From.Parts...)
	return &rec
}

func statOf(f *scan.File) catalog.Stat {
	return catalog.Stat{ModTime: f.ModTime, CTime: f.CTime, Inode: f.Ino, Mode: uint32(f.Mode.Perm())}
}

func entryOf(f *scan.File, container string) Entry {
	return Entry{
		Path: f.Path, Source: f.Real, Size: f.Size, ModTime: f.ModTime,
		Container: container,
	}
}
