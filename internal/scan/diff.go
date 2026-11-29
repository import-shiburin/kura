package scan

import (
	"sort"
	"strings"

	"kura/internal/catalog"
)

// Reuse names bytes already on media for a file that matches them: a move, a
// copy, or content back from deletion (DESIGN §6.1).
type Reuse struct {
	From *catalog.Record
	To   *File
}

type Delta struct {
	New       []*File
	Modified  []*File
	Reused    []Reuse
	Deleted   []*catalog.Record
	Refreshed []*File // read identical; only the stat data moved

	UnchangedFiles int64
	UnchangedBytes int64
	NewBytes       int64
	ModifiedBytes  int64
	ReusedBytes    int64
	DeletedBytes   int64

	HashedFiles int64 // opened to resolve a match or settle a suspect
	HashedBytes int64

	ReplacingLost int64 // rewritten because the catalog's copy is lost: damage, not activity

	Suspect       int64 // size and mtime matched, ctime or inode did not
	CaughtByCTime int64 // suspects that had changed, which mtime alone misses
	Unverifiable  int64

	Unknown    int64 // unreadable paths; nothing beneath one is in Deleted
	Incomplete int64 // split files rewritten because their record lacks a fragment
}

type Options struct {
	// IgnoreCTime and IgnoreInode relax the corroborating checks (DESIGN §6).
	IgnoreCTime bool
	IgnoreInode bool
}

func (d *Delta) ToWrite() []*File {
	out := make([]*File, 0, len(d.New)+len(d.Modified))
	out = append(out, d.New...)
	out = append(out, d.Modified...)
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func (d *Delta) WriteBytes() int64 { return d.NewBytes + d.ModifiedBytes }

// Diff opens a file only when its size collides with a hashed record or its
// ctime or inode disagrees with its own (DESIGN §6).
func Diff(files []*File, cat *catalog.Catalog, opt Options, onErr func(string, error)) *Delta {
	d := new(Delta)
	onDisk := make(map[string]bool, len(files))

	var candidates []*File
	var suspects []suspect
	var unknown []string
	for _, f := range files {
		if f.Unreadable { // on neither side of the comparison
			unknown = append(unknown, f.Path)
			continue
		}
		if !f.Mode.IsRegular() { // not the file the catalog may hold here
			continue
		}
		onDisk[f.Path] = true
		if f.HardLinkTo != "" {
			continue
		}

		rec, known := cat.Lookup(f.Path)
		if !known {
			candidates = append(candidates, f)
			continue
		}
		if rec.IsLost() { // rewritten whatever the stat data says (DESIGN §5.1)
			d.ReplacingLost++
			d.Modified = append(d.Modified, f)
			d.ModifiedBytes += f.Size
			continue
		}
		if !rec.Complete() { // the stat data says nothing about a missing fragment
			d.Incomplete++
			d.Modified = append(d.Modified, f)
			d.ModifiedBytes += f.Size
			continue
		}
		switch classify(rec, f, opt) {
		case stateUnchanged:
			d.UnchangedFiles++
			d.UnchangedBytes += f.Size
		case stateSuspect:
			suspects = append(suspects, suspect{file: f, rec: rec})
		default:
			d.Modified = append(d.Modified, f)
			d.ModifiedBytes += f.Size
		}
	}
	d.resolveSuspects(suspects, onErr)

	for _, rec := range cat.LiveRecords() {
		if onDisk[rec.Path] || under(unknown, rec.Path) {
			continue
		}
		d.Deleted = append(d.Deleted, rec)
		d.DeletedBytes += rec.Size
	}
	d.Unknown = int64(len(unknown))

	if len(candidates) == 0 {
		d.finishNew(candidates)
		sortFiles(d.Modified)
		return d
	}

	// Tombstoned records are in the pool (DESIGN §6.1); a lost one would turn one
	// damaged object into two unrestorable paths.
	bySize := make(map[int64][]*catalog.Record)
	for _, rec := range cat.Records {
		if rec.Hash != "" && rec.Volume != "" && !rec.IsLost() {
			bySize[rec.Size] = append(bySize[rec.Size], rec)
		}
	}

	var needHash, plainNew []*File
	for _, f := range candidates {
		if len(bySize[f.Size]) > 0 {
			needHash = append(needHash, f)
			d.HashedFiles++
			d.HashedBytes += SampleBytes(f.Size)
		} else {
			plainNew = append(plainNew, f)
		}
	}

	hashes := hashAll(needHash, onErr)
	claimed := make(map[*catalog.Record]bool)

	for _, f := range needHash {
		h, ok := hashes[f.Path]
		if !ok {
			plainNew = append(plainNew, f)
			continue
		}
		matched := d.pick(f, h, bySize[f.Size], claimed, onErr)
		if matched == nil {
			plainNew = append(plainNew, f)
			continue
		}
		claimed[matched] = true
		d.Reused = append(d.Reused, Reuse{From: matched, To: f})
		d.ReusedBytes += f.Size
	}

	d.finishNew(plainNew)
	sortFiles(d.Modified)
	return d
}

type fileState int

const (
	stateUnchanged fileState = iota
	stateModified
	stateSuspect
)

type suspect struct {
	file *File
	rec  *catalog.Record
}

// Ctime and inode corroborate mtime, which userspace sets freely; DESIGN §6.
func classify(rec *catalog.Record, f *File, opt Options) fileState {
	if rec.Size != f.Size || rec.ModTime != f.ModTime {
		return stateModified
	}
	if !opt.IgnoreCTime && rec.CTime != f.CTime {
		return stateSuspect
	}
	if !opt.IgnoreInode && rec.Inode != f.Ino {
		return stateSuspect
	}
	return stateUnchanged
}

// Suspects are hashed, not rewritten: a false "changed" costs a write. DESIGN §6.
func (d *Delta) resolveSuspects(suspects []suspect, onErr func(string, error)) {
	if len(suspects) == 0 {
		return
	}
	d.Suspect = int64(len(suspects))
	parallel(suspects, func(s suspect) verdict { return check(s, onErr) }, func(v verdict) {
		d.HashedFiles++
		d.HashedBytes += v.read
		switch {
		case v.unknown: // nothing to compare against, or unreadable: write it again
			d.Unverifiable++
			d.Modified = append(d.Modified, v.s.file)
			d.ModifiedBytes += v.s.file.Size
		case v.changed:
			d.CaughtByCTime++
			d.Modified = append(d.Modified, v.s.file)
			d.ModifiedBytes += v.s.file.Size
		default:
			d.UnchangedFiles++
			d.UnchangedBytes += v.s.file.Size
			d.Refreshed = append(d.Refreshed, v.s.file)
		}
	})
	sortFiles(d.Refreshed)
}

type verdict struct {
	s       suspect
	changed bool
	unknown bool
	read    int64
}

func check(s suspect, onErr func(string, error)) (v verdict) {
	v.s = s
	switch {
	case s.rec.FullHash != "":
		h, err := FullHash(s.file.OpenPath())
		if err != nil {
			onErr(s.file.OpenPath(), err)
			v.unknown = true
			return v
		}
		v.read = s.file.Size
		v.changed = h != s.rec.FullHash
	case s.rec.Hash != "" && s.rec.HashKind == catalog.HashKindSample:
		h, err := SampleHash(s.file.OpenPath(), s.file.Size)
		if err != nil {
			onErr(s.file.OpenPath(), err)
			v.unknown = true
			return v
		}
		v.read = SampleBytes(s.file.Size)
		v.changed = h != s.rec.Hash
	case len(s.rec.Parts) > 0 && everyPartDigested(s.rec.Parts):
		// no whole-file digest, as no one write saw the whole file: compare range by range
		changed, err := fragmentsDiffer(s.file.OpenPath(), s.rec.Parts)
		if err != nil {
			onErr(s.file.OpenPath(), err)
			v.unknown = true
			return v
		}
		v.read = s.file.Size
		v.changed = changed
	default:
		v.unknown = true
	}
	return v
}

func everyPartDigested(parts []catalog.Part) bool {
	for _, p := range parts {
		if p.Hash == "" {
			return false
		}
	}
	return true
}

// Sampled digests miss mid-file differences, so the full digest decides. DESIGN §6.1.
func (d *Delta) pick(f *File, sampled string, pool []*catalog.Record, claimed map[*catalog.Record]bool, onErr func(string, error)) *catalog.Record {
	var shortlist []*catalog.Record
	for _, rec := range pool {
		if claimed[rec] || rec.HashKind != catalog.HashKindSample || rec.Hash != sampled {
			continue
		}
		shortlist = append(shortlist, rec)
	}
	if len(shortlist) == 0 {
		return nil
	}

	full, err := FullHash(f.OpenPath())
	if err != nil {
		onErr(f.OpenPath(), err)
		return nil
	}
	d.HashedBytes += f.Size
	for _, rec := range shortlist {
		if rec.FullHash == full {
			return rec
		}
	}
	return nil // a sampled collision the full digest disproved
}

func (d *Delta) finishNew(files []*File) {
	d.New = files
	for _, f := range files {
		d.NewBytes += f.Size
	}
	sortFiles(d.New)
}

func under(prefixes []string, path string) bool {
	for _, p := range prefixes {
		if path == p || strings.HasPrefix(path, p+"/") {
			return true
		}
	}
	return false
}

func sortFiles(f []*File) {
	sort.Slice(f, func(i, j int) bool { return f[i].Path < f[j].Path })
}
