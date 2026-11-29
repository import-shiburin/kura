package plan

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"kura/internal/catalog"
	"kura/internal/scan"
)

func pack(t *testing.T, items []Item, opt PackOptions) *Plan {
	t.Helper()
	p, err := Pack(items, opt)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// checkConservation: every byte placed once, no volume overfilled, and Used true
// to what is on it, framing included.
func checkConservation(t *testing.T, p *Plan, files []*scan.File) {
	t.Helper()

	placed := make(map[string]int64)
	frags := make(map[string][]Entry)
	containers := make(map[string]string)

	for _, v := range p.Volumes {
		if v.Used > v.Capacity {
			t.Errorf("volume %s overfilled: used %d > capacity %d", v.ID, v.Used, v.Capacity)
		}
		if v.Free() < 0 {
			t.Errorf("volume %s has negative free space: %d", v.ID, v.Free())
		}
		var sum int64
		for _, it := range v.Items {
			for _, f := range it.Files {
				placed[f.Path] += f.Size
			}
			stored, laidOut := int64(0), len(it.Loose)
			for _, f := range it.Loose {
				stored += f.Size
			}
			for _, c := range it.Containers {
				if prev, ok := containers[c.Name]; ok {
					t.Errorf("container %s is placed on both %s and %s", c.Name, prev, v.ID)
				}
				containers[c.Name] = v.ID
				stored += c.Size
				laidOut += len(c.Files)
			}
			if stored != it.Size {
				t.Errorf("item %s claims %d bytes but holds %d", it.Name, it.Size, stored)
			}
			if laidOut != len(it.Files) {
				t.Errorf("item %s lays out %d of its %d files", it.Name, laidOut, len(it.Files))
			}
			sum += stored
		}
		for _, sp := range v.Splits {
			placed[sp.Path] += sp.Size
			frags[sp.Path] = append(frags[sp.Path], sp)
			sum += sp.Size
		}
		if sum != v.Used {
			t.Errorf("volume %s: Used=%d but contents total %d", v.ID, v.Used, sum)
		}
	}

	want := make(map[string]int64, len(files))
	for _, f := range files {
		want[f.Path] = f.Size
	}
	for path, n := range placed {
		if want[path] != n {
			t.Errorf("%s: placed %d bytes, file is %d", path, n, want[path])
		}
	}
	for path, size := range want {
		if _, ok := placed[path]; !ok && size > 0 {
			t.Errorf("%s (%d bytes) was never placed", path, size)
		}
	}

	for path, parts := range frags {
		sort.Slice(parts, func(i, j int) bool { return parts[i].Offset < parts[j].Offset })
		var next int64
		for _, sp := range parts {
			if sp.Offset != next {
				t.Errorf("%s: fragment starts at %d, expected %d", path, sp.Offset, next)
			}
			if sp.OfParts != len(parts) {
				t.Errorf("%s: fragment claims %d parts, found %d", path, sp.OfParts, len(parts))
			}
			next += sp.Size
		}
		if next != want[path] {
			t.Errorf("%s: fragments cover %d bytes, file is %d", path, next, want[path])
		}
	}
}

func TestPackConservation(t *testing.T) {
	var files []*scan.File
	for i := range 200 {
		files = append(files, mkfile(fmt.Sprintf("/storage/dir%02d/file%03d", i/20, i), int64(i+1)*7*gb))
	}
	items := Group(files, 200*gb, Layout{})
	p := pack(t, items, PackOptions{Capacity: 2500 * gb, NamePrefix: "LTO"})
	checkConservation(t, p, files)
}

func TestPackNeverOverfills(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	var files []*scan.File
	for i := range 3000 {
		files = append(files, mkfile(fmt.Sprintf("/storage/x/f%04d", i), rng.Int63n(60*gb)+1))
	}
	items := Group(files, 200*gb, Layout{})
	p := pack(t, items, PackOptions{Capacity: 2500 * gb, Headroom: 25 * gb, MetadataReserve: mb, NamePrefix: "LTO"})
	checkConservation(t, p, files)
	want := 2500*gb - 25*gb - mb
	for _, v := range p.Volumes {
		if v.Capacity != want {
			t.Errorf("volume %s: usable capacity %d, want %d", v.ID, v.Capacity, want)
		}
		if v.Reserved != 25*gb+mb {
			t.Errorf("volume %s: reserved %d, want headroom plus metadata", v.ID, v.Reserved)
		}
	}
}

// a file split to fill a volume exactly left no room for its index, and the write failed on it
func TestPackLeavesRoomForTheVolumesOwnIndex(t *testing.T) {
	files := []*scan.File{mkfile("/storage/huge.img", 6*tb)}
	p := pack(t, Group(files, 200*gb, Layout{}), PackOptions{
		Capacity: 2500 * gb, NamePrefix: "LTO", MetadataReserve: mb,
		AllowSplit: true, SplitMin: 100 * gb,
	})
	checkConservation(t, p, files)

	for _, v := range p.Volumes {
		if v.Reserved < mb {
			t.Errorf("volume %s reserved %d, less than a volume needs for its own index", v.ID, v.Reserved)
		}
		if v.Capacity+v.Reserved > 2500*gb {
			t.Errorf("volume %s claims more than the cartridge holds", v.ID)
		}
	}
}

func TestFillEfficiency(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	var files []*scan.File
	var total int64

	for i := range 6000 {
		var size int64
		switch r := rng.Float64(); {
		case r < 0.05:
			size = 20*gb + rng.Int63n(25*gb) // disc images
		case r < 0.35:
			size = 800*mb + rng.Int63n(6*gb) // movies, concerts
		case r < 0.70:
			size = 150*mb + rng.Int63n(900*mb) // episodes
		default:
			size = 1 + rng.Int63n(40*mb) // art, subtitles, documents
		}
		files = append(files, mkfile(fmt.Sprintf("/storage/lib%02d/sub%02d/f%05d", i%17, i%7, i), size))
		total += size
	}

	const capacity = 2500 * gb
	items := Group(files, 200*gb, Layout{})
	p := pack(t, items, PackOptions{Capacity: capacity, NamePrefix: "LTO"})
	checkConservation(t, p, files)

	naiveVolumes, _ := fillInOrder(files, capacity)

	stranded, closedCap := strandedOnClosed(p)
	wastePct := 100 * float64(stranded) / float64(closedCap)
	floor := (total + capacity - 1) / capacity

	t.Logf("payload %s across %d files", FormatBytes(total), len(files))
	t.Logf("theoretical floor: %d volumes", floor)
	t.Logf("FFD:               %d volumes, %s stranded on closed volumes (%.3f%%)",
		len(p.Volumes), FormatBytes(stranded), wastePct)
	t.Logf("fill-in-order:     %d volumes", naiveVolumes)

	if wastePct > 1.0 {
		t.Errorf("stranded space %.3f%% exceeds 1%%", wastePct)
	}
	if int64(len(p.Volumes)) > floor+1 {
		t.Errorf("FFD used %d volumes, floor is %d", len(p.Volumes), floor)
	}
	if naiveVolumes < len(p.Volumes) {
		t.Errorf("fill-in-order beat FFD (%d vs %d); the packer is not doing its job", naiveVolumes, len(p.Volumes))
	}
}

// strandedOnClosed skips the last volume, which holds whatever is left over.
func strandedOnClosed(p *Plan) (stranded, capacity int64) {
	if len(p.Volumes) < 2 {
		return 0, 0
	}
	for _, v := range p.Volumes[:len(p.Volumes)-1] {
		stranded += v.Free()
		capacity += v.Capacity
	}
	return stranded, capacity
}

// fillInOrder is the baseline: path order, a new volume whenever a file does not fit.
func fillInOrder(files []*scan.File, capacity int64) (volumes int, stranded int64) {
	ordered := append([]*scan.File(nil), files...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Path < ordered[j].Path })
	volumes, free := 1, capacity
	for _, f := range ordered {
		if free < f.Size {
			stranded += free
			volumes++
			free = capacity
		}
		free -= f.Size
	}
	return volumes, stranded
}

// large files only, nothing to top a volume off with; also isolates what -max-group costs
func TestFillEfficiencyNoSmallTail(t *testing.T) {
	rng := rand.New(rand.NewSource(99))
	var files []*scan.File
	var total int64
	for i := range 700 {
		size := 20*gb + rng.Int63n(25*gb) // 20-45 GB, nothing smaller
		files = append(files, mkfile(fmt.Sprintf("/storage/ISOs/disc%04d.iso", i), size))
		total += size
	}

	const capacity = 2500 * gb
	opts := PackOptions{Capacity: capacity, NamePrefix: "LTO"}
	floor := (total + capacity - 1) / capacity

	perFile := pack(t, Group(files, 0, Layout{}), opts)
	grouped := pack(t, Group(files, 200*gb, Layout{}), opts)
	checkConservation(t, perFile, files)
	checkConservation(t, grouped, files)

	fileStranded, fileCap := strandedOnClosed(perFile)
	groupStranded, groupCap := strandedOnClosed(grouped)
	naiveVolumes, naiveStranded := fillInOrder(files, capacity)

	t.Logf("payload %s across %d files, all 20-45 GB", FormatBytes(total), len(files))
	t.Logf("theoretical floor:      %d volumes", floor)
	t.Logf("FFD, per file:          %d volumes, %s stranded (%.3f%%)",
		len(perFile.Volumes), FormatBytes(fileStranded), 100*float64(fileStranded)/float64(fileCap))
	t.Logf("FFD, 200 GB groups:     %d volumes, %s stranded (%.3f%%)",
		len(grouped.Volumes), FormatBytes(groupStranded), 100*float64(groupStranded)/float64(groupCap))
	t.Logf("fill-in-order per file: %d volumes, %s stranded (%.3f%%)",
		naiveVolumes, FormatBytes(naiveStranded), 100*float64(naiveStranded)/float64(int64(naiveVolumes-1)*capacity))

	if int64(len(perFile.Volumes)) > floor {
		t.Errorf("per-file FFD needed %d volumes, floor is %d", len(perFile.Volumes), floor)
	}
	if fileStranded > naiveStranded {
		t.Errorf("per-file FFD stranded %s, worse than fill-in-order's %s",
			FormatBytes(fileStranded), FormatBytes(naiveStranded))
	}
	if groupStranded <= fileStranded {
		t.Log("note: grouping cost nothing on this distribution")
	}
}

func TestSplitDissolvesLastVolume(t *testing.T) {
	// Two volumes' worth plus a single 400 GB file that fits nowhere whole.
	var files []*scan.File
	for i := range 4 {
		files = append(files, mkfile(fmt.Sprintf("/storage/big/f%d", i), 1100*gb))
	}
	files = append(files, mkfile("/storage/big/tail", 400*gb))

	items := Group(files, 200*gb, Layout{})
	opts := PackOptions{Capacity: 2500 * gb, NamePrefix: "LTO"}

	whole := pack(t, items, opts)
	checkConservation(t, whole, files)

	opts.AllowSplit = true
	opts.SplitMin = 100 * gb
	split := pack(t, items, opts)
	checkConservation(t, split, files)

	t.Logf("without splitting: %d volumes; with splitting: %d volumes (saved %d)",
		len(whole.Volumes), len(split.Volumes), split.SavedBySplit)

	if len(split.Volumes) >= len(whole.Volumes) {
		t.Errorf("splitting saved nothing: %d vs %d volumes", len(split.Volumes), len(whole.Volumes))
	}
	if split.SavedBySplit != len(whole.Volumes)-len(split.Volumes) {
		t.Errorf("SavedBySplit=%d disagrees with the volume counts", split.SavedBySplit)
	}
}

// twoPartFull is two volumes with 19 MB left on each, and the files on them.
func twoPartFull(lay Layout) ([]Item, []*scan.File) {
	a, b := mkfile("/storage/a.bin", 80*mb), mkfile("/storage/b.bin", 80*mb)
	return []Item{
		lay.makeItem(a.Path, []*scan.File{a}, false),
		lay.makeItem(b.Path, []*scan.File{b}, false),
	}, []*scan.File{a, b}
}

var drainOpts = PackOptions{
	Capacity: 100 * mb, MetadataReserve: mb, NamePrefix: "V",
	AllowSplit: true, SplitMin: mb,
}

// a drained container was re-bundled one member to a tar, overfilling the volume they landed on
func TestDrainMovesContainersWhole(t *testing.T) {
	lay := Layout{Generation: 1, TarBelow: 1 << 20}
	items, files := twoPartFull(lay)
	group := []*scan.File{mkfile("/storage/g/big1", 9*mb), mkfile("/storage/g/big2", 9*mb)}
	for i := range 1000 {
		group = append(group, mkfile(fmt.Sprintf("/storage/g/s%04d", i), 1000))
	}
	g := lay.makeItem("/storage/g/", group, true)
	items, files = append(items, g), append(files, group...)

	p := pack(t, items, drainOpts)
	checkConservation(t, p, files)
	if len(p.Volumes) != 2 || p.SavedBySplit != 1 {
		t.Fatalf("the group's %s fits in the 38 MB the first two volumes leave: got %d volumes",
			FormatBytes(g.Size), len(p.Volumes))
	}

	p.Finalize(new(scan.Delta))
	if missed := p.Unplaced(files); len(missed) != 0 {
		t.Errorf("%d files left out", len(missed))
	}
	members, containers := 0, map[string]bool{}
	for _, v := range p.Volumes {
		for _, e := range v.Entries {
			if e.Container != "" {
				containers[e.Container] = true
			}
			if e.Container == g.Containers[0].Name {
				members++
			}
		}
	}
	if len(containers) != 1 {
		t.Errorf("one container went in and %d came out", len(containers))
	}
	if members != 1000 {
		t.Errorf("%s carries %d members, want 1000", g.Containers[0].Name, members)
	}
}

func TestDrainKeepsAVolumeItCannotEmpty(t *testing.T) {
	lay := Layout{Generation: 1, TarBelow: 1 << 20}
	var twenty []*scan.File
	for i := range 20 {
		twenty = append(twenty, mkfile(fmt.Sprintf("/storage/g/f%02d", i), 999_000))
	}
	for _, tc := range []struct {
		name     string
		last     Item
		splitMin int64
	}{
		// 20 MB in one tar, against two 19 MB holes. Only a file is ever cut.
		{"a container larger than any hole", lay.makeItem("/storage/g/", twenty, true), mb},
		{"a file that fits only in holes below -split-min",
			lay.makeItem("/storage/c.bin", []*scan.File{mkfile("/storage/c.bin", 30*mb)}, false), 20 * mb},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items, files := twoPartFull(lay)
			items, files = append(items, tc.last), append(files, tc.last.Files...)
			opts := drainOpts
			opts.SplitMin = tc.splitMin

			p := pack(t, items, opts)
			checkConservation(t, p, files)
			if len(p.Volumes) != 3 || p.SavedBySplit != 0 {
				t.Errorf("got %d volumes, %d saved; the last should have stayed",
					len(p.Volumes), p.SavedBySplit)
			}
		})
	}
}

func TestFileLargerThanOneVolume(t *testing.T) {
	files := []*scan.File{mkfile("/storage/huge.img", 6*tb)}
	items := Group(files, 200*gb, Layout{})

	if _, err := Pack(items, PackOptions{Capacity: 2500 * gb, NamePrefix: "LTO"}); err == nil {
		t.Error("expected a refusal when a file exceeds one volume and splitting is off")
	}

	spread := pack(t, items, PackOptions{
		Capacity: 2500 * gb, NamePrefix: "LTO", AllowSplit: true, SplitMin: 100 * gb,
	})
	checkConservation(t, spread, files)
	if len(spread.Volumes) != 3 {
		t.Errorf("6 TB across 2.5 TB volumes should need 3 cartridges, got %d", len(spread.Volumes))
	}
}

func TestPackIsDeterministic(t *testing.T) {
	rng := rand.New(rand.NewSource(11))
	var files []*scan.File
	for i := range 500 {
		files = append(files, mkfile(fmt.Sprintf("/storage/d%02d/f%03d", i%9, i), rng.Int63n(80*gb)+1))
	}
	opts := PackOptions{Capacity: 2500 * gb, NamePrefix: "LTO", AllowSplit: true, SplitMin: 50 * gb}

	first := pack(t, Group(files, 200*gb, Layout{}), opts)
	second := pack(t, Group(files, 200*gb, Layout{}), opts)

	if len(first.Volumes) != len(second.Volumes) {
		t.Fatalf("volume count differs between runs: %d vs %d", len(first.Volumes), len(second.Volumes))
	}
	for i := range first.Volumes {
		if first.Volumes[i].Used != second.Volumes[i].Used {
			t.Errorf("volume %d differs between runs: %d vs %d", i, first.Volumes[i].Used, second.Volumes[i].Used)
		}
	}
}

// a split began on the last volume, so a sliver below -split-min took a fragment
func TestASplitFileStartsOnTheFirstVolumeWithRoom(t *testing.T) {
	opts := PackOptions{Capacity: 100 * mb, MetadataReserve: mb, NamePrefix: "V", AllowSplit: true, SplitMin: 50 * mb}
	// a.img leaves 1 MB on its second volume, below -split-min.
	files := []*scan.File{mkfile("/storage/a.img", 197*mb), mkfile("/storage/b.img", 150*mb)}
	p := pack(t, Group(files, 1, Layout{}), opts)
	checkConservation(t, p, files)
	for _, v := range p.Volumes {
		for _, s := range v.Splits {
			if s.Path == "/storage/b.img" && s.OfParts != 2 {
				t.Errorf("b.img was cut into %d parts; two holes of at least -split-min hold it", s.OfParts)
			}
		}
	}
}

// an empty hole passed for one worth cutting, and drain never returned
func TestDrainEndsWithAZeroSplitMin(t *testing.T) {
	// a full first volume, then two 19 MB holes that hold /d between them
	files := []*scan.File{mkfile("/a", 99*mb), mkfile("/b", 80*mb), mkfile("/c", 80*mb), mkfile("/d", 30*mb)}
	done := make(chan *Plan)
	go func() {
		p, _ := Pack(Group(files, 1, Layout{}), PackOptions{
			Capacity: 100 * mb, MetadataReserve: mb, NamePrefix: "V", AllowSplit: true,
		})
		done <- p
	}()
	select {
	case p := <-done:
		checkConservation(t, p, files)
	case <-time.After(10 * time.Second):
		t.Fatal("Pack did not return with a zero -split-min")
	}
}

func TestBuildEntriesCoversItemsAndSplits(t *testing.T) {
	item := Layout{}.makeItem("/storage/Show/", []*scan.File{
		{Path: "/storage/Show/b.mkv", Size: 2 * gb, ModTime: 10},
		{Path: "/storage/Show/a.mkv", Size: 1 * gb, ModTime: 20},
	}, true)
	v := &Volume{
		ID:       "LTO001",
		Capacity: 2500 * gb,
		Items:    []Item{item},
		Splits: []Entry{
			{Path: "/storage/big.iso", FileSize: 300 * gb, Offset: 200 * gb, Size: 100 * gb, Part: 3, OfParts: 3},
			{Path: "/storage/big.iso", FileSize: 300 * gb, Size: 100 * gb, Part: 1, OfParts: 3},
		},
	}
	v.buildEntries()

	if len(v.Entries) != 4 {
		t.Fatalf("expected 4 entries, got %d", len(v.Entries))
	}
	for i := 1; i < len(v.Entries); i++ {
		if v.Entries[i-1].Path > v.Entries[i].Path {
			t.Errorf("entries are not path-ordered: %q before %q", v.Entries[i-1].Path, v.Entries[i].Path)
		}
	}
	if got := v.Entries[0]; got.Path != "/storage/Show/a.mkv" || got.Split() {
		t.Errorf("first entry = %+v, want the whole file /storage/Show/a.mkv", got)
	}
	if a, b := v.Entries[2], v.Entries[3]; a.Path != b.Path || a.Offset > b.Offset {
		t.Errorf("one file's fragments are out of offset order: %+v then %+v", a, b)
	}
}

func TestPlanCarriesSourcePaths(t *testing.T) {
	base := t.TempDir()
	live := filepath.Join(base, "storage")
	snap := filepath.Join(base, "storage/.zfs/snapshot/auto-1")
	if err := os.MkdirAll(filepath.Join(snap, "Movie"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snap, "Movie/film.mkv"), make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}

	files, _, err := scan.Walk([]scan.Root{{Scan: snap, As: live}}, scan.NewExcluder(nil), func(string, error) {})
	if err != nil {
		t.Fatal(err)
	}
	d := scan.Diff(files, catalog.New(), scan.Options{}, func(string, error) {})
	p := pack(t, Group(d.ToWrite(), 200*gb, Layout{}), PackOptions{Capacity: 10 * mb, NamePrefix: "LTO"})
	p.Finalize(d)

	if len(p.Volumes) != 1 || len(p.Volumes[0].Entries) != 1 {
		t.Fatalf("expected one entry on one volume, got %d volumes", len(p.Volumes))
	}
	e := p.Volumes[0].Entries[0]
	if !strings.HasPrefix(e.Path, live+"/") {
		t.Errorf("entry path %q should be the canonical identity", e.Path)
	}
	if !strings.HasPrefix(e.Source, snap+"/") {
		t.Errorf("entry source %q should point into the snapshot", e.Source)
	}
}

// with only the count in the plan, write could not record what had gone
func TestPlanCarriesTheDeletedPathsNotJustTheCount(t *testing.T) {
	cat := catalog.New(
		&catalog.Record{Path: "/storage/gone-a", Size: 10, Volume: "V001", Gen: 1},
		&catalog.Record{Path: "/storage/gone-b", Size: 20, Volume: "V001", Gen: 1},
		&catalog.Record{Path: "/storage/stays", Size: 30, Volume: "V001", Gen: 1},
	)
	d := scan.Diff([]*scan.File{{Path: "/storage/stays", Size: 30}}, cat, scan.Options{}, func(string, error) {})
	p := &Plan{Generation: 2}
	p.Finalize(d)

	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	var back Plan
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if len(back.Deleted) != 2 || !strings.Contains(strings.Join(back.Deleted, " "), "gone-a") || !strings.Contains(strings.Join(back.Deleted, " "), "gone-b") {
		t.Errorf("Deleted = %v after the plan file, want both deleted paths", back.Deleted)
	}
}

// a plan that left files out exited 0, and write finished the cycle without them
func TestUnplacedNamesWhatTheVolumesDoNotCarry(t *testing.T) {
	lto := PackOptions{Capacity: 2500 * gb, NamePrefix: "LTO"}
	fits := []*scan.File{mkfile("/storage/d/a", 1*tb), mkfile("/storage/d/b", 1*tb), mkfile("/storage/e/empty", 0)}
	p := pack(t, Group(fits, 200*gb, Layout{}), lto)
	p.Finalize(new(scan.Delta))
	if got := p.Unplaced(fits); len(got) != 0 {
		t.Errorf("a plan that holds everything reports %v", got)
	}
	dropped := mkfile("/storage/d/dropped", 1)
	if got := p.Unplaced(append(fits, dropped)); len(got) != 1 || got[0] != dropped {
		t.Errorf("a file no volume carries was not reported: %v", got)
	}

	// splitting is for single files, so a group as large as the volume is refused
	group := []*scan.File{mkfile("/storage/d/a", 2*tb), mkfile("/storage/d/b", 1*tb)}
	split := lto
	split.AllowSplit, split.SplitMin = true, 100*gb
	if _, err := Pack(Group(group, 4*tb, Layout{}), split); err == nil {
		t.Error("a group larger than a volume was packed")
	}
	full := lto
	full.Headroom = full.Capacity
	if _, err := Pack(Group(fits, 200*gb, Layout{}), full); err == nil {
		t.Error("headroom that leaves no usable space was packed")
	}
}
