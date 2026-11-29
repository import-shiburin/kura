package archive

import (
	"archive/tar"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kura/internal/catalog"
	"kura/internal/plan"
	"kura/internal/scan"
	"kura/internal/volume"
)

type fixture struct {
	t     *testing.T
	src   string
	shelf string
	cat   *catalog.Catalog
	lay   plan.Layout
	cap   int64
	group int64 // -max-group; zero keeps the whole tree in one item
}

func newFixture(t *testing.T, capacity int64, lay plan.Layout) *fixture {
	t.Helper()
	base := t.TempDir()
	f := &fixture{
		t:     t,
		src:   filepath.Join(base, "src"),
		shelf: filepath.Join(base, "shelf"),
		cat:   catalog.New(),
		lay:   lay,
		cap:   capacity,
	}
	f.cat.Header.Archive = "test-archive"
	if err := os.MkdirAll(f.src, 0o755); err != nil {
		t.Fatal(err)
	}
	return f
}

// write derives each file's bytes from its name's length: same-length names get
// the same content.
func (f *fixture) write(spec map[string]int) {
	f.t.Helper()
	for rel, size := range spec {
		p := filepath.Join(f.src, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			f.t.Fatal(err)
		}
		buf := make([]byte, size)
		for i := range buf {
			buf[i] = byte((i*31 + len(rel)*7) % 251)
		}
		if err := os.WriteFile(p, buf, 0o644); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f *fixture) plan(opts ...func(*plan.PackOptions)) *plan.Plan {
	f.t.Helper()
	files, _, err := scan.Walk([]scan.Root{{Scan: f.src}}, scan.NewExcluder(nil), func(string, error) {})
	if err != nil {
		f.t.Fatal(err)
	}
	d := scan.Diff(files, f.cat, scan.Options{}, func(string, error) {})

	gen := f.cat.MaxGen() + 1
	lay := f.lay
	lay.Generation = gen
	po := plan.PackOptions{
		Capacity: f.cap, NamePrefix: "V", MetadataReserve: 64 << 10, // headers and catalog copies, at test scale
	}
	for _, o := range opts {
		o(&po)
	}
	items := plan.Group(d.ToWrite(), cmp.Or(f.group, 1<<40), lay)
	p, err := plan.Pack(items, po)
	if err != nil {
		f.t.Fatal(err)
	}
	p.Generation = gen
	p.Finalize(d)
	return p
}

// mount loads a shelf slot: where a cartridge is kept, never its identity.
func (f *fixture) mount(slot string) (volume.Volume, func()) {
	f.t.Helper()
	vol, err := volume.Open(filepath.Join(f.shelf, slot), f.cap)
	if err != nil {
		f.t.Fatal(err)
	}
	return vol, func() { vol.Close() }
}

func (f *fixture) writeVolume(pv *plan.Volume, opt Options) *Result {
	f.t.Helper()
	vol, done := f.mount(pv.ID)
	defer done()
	opt.Archive = f.cat.Header.Archive
	res, err := Write(context.Background(), vol, pv, f.cat, opt)
	if err != nil {
		f.t.Fatalf("writing %s: %v", pv.ID, err)
	}
	return res
}

func (f *fixture) verifyVolume(id string, mark bool) *VerifyResult {
	f.t.Helper()
	vol, done := f.mount(id)
	defer done()
	res, err := Verify(context.Background(), vol, f.cat, mark)
	if err != nil {
		f.t.Fatalf("verifying %s: %v", id, err)
	}
	return res
}

func (f *fixture) restoreVolume(id string, gen int, dest string) *RestoreResult {
	f.t.Helper()
	vol, done := f.mount(id)
	defer done()
	res, err := Restore(context.Background(), vol, f.cat, gen, dest, true)
	if err != nil {
		f.t.Fatalf("restoring %s: %v", id, err)
	}
	return res
}

func (f *fixture) writeAll(p *plan.Plan) []*Result {
	f.t.Helper()
	var out []*Result
	for _, pv := range p.Volumes {
		out = append(out, f.writeVolume(pv, Options{Generation: p.Generation}))
	}
	return out
}

func (f *fixture) restoreAll(p *plan.Plan, gen int) (dest string, results []*RestoreResult) {
	f.t.Helper()
	dest = filepath.Join(f.t.TempDir(), "restore")
	for _, pv := range p.Volumes {
		results = append(results, f.restoreVolume(pv.ID, gen, dest))
	}
	return dest, results
}

func compareTrees(t *testing.T, src, restored string) {
	t.Helper()
	want := map[string][]byte{}
	err := filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		want[rel] = b
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	root := filepath.Join(restored, strings.TrimPrefix(src, "/")) // paths are stored absolute
	got := map[string][]byte{}
	err = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		got[rel] = b
		return nil
	})
	if err != nil {
		t.Fatalf("walking the restored tree: %v", err)
	}

	for rel, w := range want {
		g, ok := got[rel]
		if !ok {
			t.Errorf("%s was not restored", rel)
			continue
		}
		if !bytes.Equal(w, g) {
			t.Errorf("%s restored with different bytes (%d vs %d)", rel, len(w), len(g))
		}
	}
	for rel := range got {
		if _, ok := want[rel]; !ok {
			t.Errorf("%s appeared in the restore but is not in the source", rel)
		}
	}
}

func TestRoundTrip(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: 1 << 16, MaxContainer: 1 << 20})
	f.write(map[string]int{
		"Movie/film1.mkv":   1 << 20,
		"Movie/film2.mkv":   (1 << 20) + 7,
		"Docs/notes.md":     4096,
		"Docs/empty.md":     0,
		"Docs/deep/a/b/c.t": 900,
		"photos/01/x.jpg":   20000,
		"photos/02/y.jpg":   31337,
	})

	p := f.plan()
	results := f.writeAll(p)

	var objects, containers int
	for _, r := range results {
		objects += r.Objects
		containers += r.Containers
		if len(r.Problems) != 0 {
			t.Errorf("%s reported problems: %v", r.Volume, r.Problems)
		}
	}
	if containers == 0 {
		t.Error("nothing was containerised; the small-file path was not exercised")
	}
	if objects == 0 {
		t.Error("nothing was written as its own object; the large-file path was not exercised")
	}

	dest, restores := f.restoreAll(p, 1)
	for _, r := range restores {
		if !r.OK() {
			t.Errorf("%s: %d failed, %d lost", r.Volume, len(r.Failed), len(r.Lost))
		}
	}
	compareTrees(t, f.src, dest)
}

func TestVerifyIsCleanOnAFreshWrite(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: 1 << 16})
	f.write(map[string]int{"a/big.bin": 1 << 20, "a/small.txt": 500, "b/small.txt": 700})
	p := f.plan()
	f.writeAll(p)

	for _, pv := range p.Volumes {
		res := f.verifyVolume(pv.ID, true)
		if res.Failed() {
			t.Errorf("%s: %d findings on a fresh write: %v", pv.ID, len(res.Findings), res.Findings)
		}
		if len(res.Unclaimed) != 0 {
			t.Errorf("%s: objects nothing accounts for: %v", pv.ID, res.Unclaimed)
		}
		if res.Checked == 0 {
			t.Errorf("%s: verified nothing at all", pv.ID)
		}
	}
}

func TestVerifyCatchesAFlippedByteInsideAContainer(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: 1 << 16})
	spec := map[string]int{}
	for i := range 20 {
		spec[fmt.Sprintf("docs/f%02d.txt", i)] = 2000 + i
	}
	f.write(spec)
	p := f.plan()
	f.writeAll(p)

	victim := corruptOneMember(t, f, p.Volumes[0].ID)

	res := f.verifyVolume(p.Volumes[0].ID, true)
	if len(res.Findings) != 1 {
		t.Fatalf("expected exactly one damaged file, got %d: %v", len(res.Findings), res.Findings)
	}
	if res.Findings[0].Path != victim {
		t.Errorf("blamed %s, the damaged member is %s", res.Findings[0].Path, victim)
	}
	if want := len(spec) + CatalogCopies; res.Checked != want { // every member, the damaged one too, and each catalog copy
		t.Errorf("%d objects were checked, want %d; the rest of the container should still read", res.Checked, want)
	}

	rec, ok := f.cat.Lookup(victim)
	if !ok || !rec.IsLost() {
		t.Errorf("%s was not marked lost", victim)
	}
	if rec.Lost.Reason != catalog.LostMedia {
		t.Errorf("loss reason is %q, want media", rec.Lost.Reason)
	}
}

// corruptOneMember returns the path of the file whose bytes it damaged.
func corruptOneMember(t *testing.T, f *fixture, volumeID string) string {
	t.Helper()
	var container string
	for _, rec := range f.cat.OnVolume(volumeID) {
		if rec.Inside() {
			container = rec.Container
			break
		}
	}
	if container == "" {
		t.Fatal("nothing was containerised")
	}

	path := filepath.Join(f.shelf, volumeID, filepath.FromSlash(container))
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var victim *catalog.Record
	for _, rec := range f.cat.OnVolume(volumeID) {
		if rec.Container == container && rec.Size > 0 {
			victim = rec
			break
		}
	}
	if victim == nil {
		t.Fatal("no non-empty member to damage")
	}
	idx := bytes.Index(b, []byte(victim.Object))
	if idx < 0 {
		t.Fatalf("member %s not found in the container", victim.Object)
	}
	payload := (idx/512 + 1) * 512 // the block after its header, so the tar stays readable
	if payload >= len(b) {
		t.Fatal("could not locate the member payload")
	}
	flipByte(t, path, payload)
	return victim.Path
}

func TestVerifyCatchesADamagedObject(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: -1}) // no containers at all
	f.write(map[string]int{"a.bin": 4096, "b.bin": 4096})
	p := f.plan()
	f.writeAll(p)

	rec, ok := f.cat.Lookup(filepath.Join(f.src, "a.bin"))
	if !ok {
		t.Fatal("a.bin was not recorded")
	}
	flipByte(t, filepath.Join(f.shelf, rec.Volume, filepath.FromSlash(rec.Object)), 100)

	res := f.verifyVolume(rec.Volume, true)
	if len(res.Findings) != 1 || res.Findings[0].Path != rec.Path {
		t.Errorf("expected a.bin to be the only finding, got %v", res.Findings)
	}
	if !rec.IsLost() {
		t.Error("the damaged record was not marked lost")
	}
}

// TestRestoreRefusesToLookComplete is DESIGN §8.1d.
func TestRestoreRefusesToLookComplete(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: -1})
	f.write(map[string]int{"keep.bin": 2048, "gone.bin": 2048})
	p := f.plan()
	f.writeAll(p)

	rec, ok := f.cat.Lookup(filepath.Join(f.src, "gone.bin"))
	if !ok {
		t.Fatal("gone.bin was not recorded")
	}
	rec.MarkLost(catalog.Lost{Gen: 1, Reason: catalog.LostMedia, Detail: "unreadable"})

	dest, results := f.restoreAll(p, 1)
	var lost int
	for _, r := range results {
		lost += len(r.Lost)
		if r.OK() && len(r.Lost) > 0 {
			t.Error("a restore with a known hole reported itself as OK")
		}
	}
	if lost != 1 {
		t.Errorf("expected the lost file to be named once, got %d", lost)
	}
	if _, err := os.Stat(filepath.Join(dest, strings.TrimPrefix(f.src, "/"), "keep.bin")); err != nil {
		t.Errorf("the undamaged file should still be restored: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dest, strings.TrimPrefix(f.src, "/"), "gone.bin")); !os.IsNotExist(err) {
		t.Error("a file recorded as lost must not appear in the restore")
	}
}

func TestRestoreDetectsCorruptionOnTheWayOut(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: -1})
	f.write(map[string]int{"a.bin": 4096})
	p := f.plan()
	f.writeAll(p)

	rec, _ := f.cat.Lookup(filepath.Join(f.src, "a.bin"))
	flipByte(t, filepath.Join(f.shelf, rec.Volume, filepath.FromSlash(rec.Object)), 10)

	dest, results := f.restoreAll(p, 1)
	if len(results[0].Failed) != 1 {
		t.Fatalf("expected the corrupted file to fail, got %d failures", len(results[0].Failed))
	}
	if _, err := os.Stat(filepath.Join(dest, strings.TrimPrefix(f.src, "/"), "a.bin")); !os.IsNotExist(err) {
		t.Error("a file that failed its digest must not be left behind under its real name")
	}
}

func TestResumeAfterAnInterruptedWrite(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: 1 << 16})
	f.write(map[string]int{
		"big.bin":   1 << 20,
		"docs/a.md": 900,
		"docs/b.md": 950,
	})
	p := f.plan()
	pv := p.Volumes[0]
	placeWithoutCatalog(t, f, pv, 1)

	res := f.writeVolume(pv, Options{Generation: 1})
	if res.Resumed == 0 {
		t.Error("nothing was recognised as already written")
	}
	if res.Objects != 0 || res.Containers != 0 {
		t.Errorf("a full resume should write nothing new, wrote %d objects and %d containers",
			res.Objects, res.Containers)
	}
	if len(res.Records) != 3 {
		t.Fatalf("expected all 3 files described after the resume, got %d", len(res.Records))
	}
	for _, rec := range res.Records {
		if rec.FullHash == "" {
			t.Errorf("%s came back from a resume with no digest", rec.Path)
		}
	}

	dest, _ := f.restoreAll(p, 1)
	compareTrees(t, f.src, dest)
}

// TestForeignVolumeIsRefused is DESIGN §11's Foreign row.
func TestForeignVolumeIsRefused(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{})
	f.write(map[string]int{"a.bin": 1024})
	p := f.plan()

	vol, done := f.mount(p.Volumes[0].ID)
	if _, err := Reconcile(context.Background(), vol, "somebody-elses-archive", p.Volumes[0].ID, 1); err != nil {
		t.Fatal(err)
	}
	done()

	vol, done = f.mount(p.Volumes[0].ID)
	_, err := Write(context.Background(), vol, p.Volumes[0], f.cat, Options{
		Archive: "test-archive", Generation: 1,
	})
	done()
	if !errors.Is(err, ErrForeign) {
		t.Errorf("expected a foreign volume to be refused, got %v", err)
	}
	if err != nil && !strings.Contains(err.Error(), "somebody-elses-archive") {
		t.Errorf("the error should name the archive the volume belongs to: %v", err)
	}
}

// TestBlankVolumeIsStamped is DESIGN §11's Blank row.
func TestBlankVolumeIsStamped(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{})
	f.write(map[string]int{"a.bin": 1024})
	p := f.plan()
	f.writeAll(p)

	vol, done := f.mount(p.Volumes[0].ID)
	defer done()

	h, err := readHeader(context.Background(), vol)
	if err != nil {
		t.Fatal(err)
	}
	if h.Magic != headerMagic || h.Archive != "test-archive" || h.Volume != p.Volumes[0].ID {
		t.Errorf("volume header does not identify the volume: %+v", h)
	}

	ah, err := readArchiveHeader(context.Background(), vol)
	if err != nil {
		t.Fatal(err)
	}
	if ah.Magic != archiveMagic || ah.Archive != "test-archive" {
		t.Errorf("archive header does not identify the archive: %+v", ah)
	}
}

// TestVolumeCarriesItsOwnCatalog is DESIGN §8.1a.
func TestVolumeCarriesItsOwnCatalog(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: 1 << 16})
	f.write(map[string]int{"a.bin": 1024, "b.txt": 40})
	p := f.plan()
	f.writeAll(p)

	copies := f.readableCopies(p.Volumes[0].ID)
	if len(copies) != CatalogCopies {
		t.Errorf("expected %d readable catalog copies, found %d", CatalogCopies, len(copies))
	}
	for name, got := range copies {
		if len(got.Records) != len(f.cat.Records) {
			t.Errorf("%s holds %d records, the archive has %d", name, len(got.Records), len(f.cat.Records))
		}
	}
}

func TestVolumeFullStopsRatherThanScattering(t *testing.T) {
	f := newFixture(t, 1<<20, plan.Layout{TarBelow: -1})
	f.write(map[string]int{"a.bin": 400 << 10, "b.bin": 400 << 10})
	p := f.plan()

	vol, err := volume.Open(filepath.Join(f.shelf, p.Volumes[0].ID), 300<<10) // smaller than the plan assumed
	if err != nil {
		t.Fatal(err)
	}
	defer vol.Close()

	_, err = Write(context.Background(), vol, p.Volumes[0], f.cat, Options{
		Archive: "test-archive", Generation: 1,
	})
	if !errors.Is(err, volume.ErrVolumeFull) {
		t.Errorf("expected the write to stop with a full volume, got %v", err)
	}
}

func TestChangedSourceIsReportedNotRecorded(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: -1})
	f.write(map[string]int{"steady.bin": 2048, "moving.bin": 2048})
	p := f.plan()

	f.write(map[string]int{"moving.bin": 9000})

	res := f.writeVolume(p.Volumes[0], Options{Generation: 1})
	if len(res.Problems) != 1 || filepath.Base(res.Problems[0].Path) != "moving.bin" {
		t.Fatalf("expected moving.bin to be reported, got %v", res.Problems)
	}
	for _, rec := range res.Records {
		if filepath.Base(rec.Path) == "moving.bin" {
			t.Error("a file that could not be stored must not be recorded as stored")
		}
	}
	if _, ok := f.cat.Lookup(filepath.Join(f.src, "moving.bin")); ok {
		t.Error("the catalog claims a file that was never written")
	}
}

// TestAMemberThatFailsPartWayCostsOnlyItself: a member that failed mid-copy into
// its container aborted the whole volume.
func TestAMemberThatFailsPartWayCostsOnlyItself(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: 1 << 20, MaxContainer: 1 << 30})
	f.write(map[string]int{"box/a.txt": 1000, "box/b.txt": 1000, "box/c.txt": 1000, "box/d.txt": 1000})
	p := f.plan()
	pv := p.Volumes[0]
	if err := os.Remove(filepath.Join(f.src, "box/d.txt")); err != nil {
		t.Fatal(err)
	}

	// a directory opens and stats like the planned file, then fails on its first read
	broken := filepath.Join(t.TempDir(), "was-a-file")
	if err := os.MkdirAll(filepath.Join(broken, "inside"), 0o755); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(broken)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() == 0 {
		t.Fatal("this filesystem sizes a directory at 0, so it cannot stand in for a file that fails part way")
	}
	for i, e := range pv.Entries {
		if filepath.Base(e.Path) == "b.txt" {
			pv.Entries[i].Source, pv.Entries[i].Size = broken, fi.Size()
		}
	}

	res := f.writeVolume(pv, Options{Generation: p.Generation})
	if len(res.Problems) != 2 || filepath.Base(res.Problems[0].Path) != "b.txt" || filepath.Base(res.Problems[1].Path) != "d.txt" {
		t.Fatalf("expected b.txt and d.txt to be reported, got %v", res.Problems)
	}
	if res.Containers != 1 || len(res.Records) != 2 {
		t.Fatalf("the container should hold the other two: %d containers, %d records", res.Containers, len(res.Records))
	}
	for _, name := range []string{"box/b.txt", "box/d.txt"} {
		if _, ok := f.cat.Lookup(filepath.Join(f.src, name)); ok {
			t.Errorf("the catalog claims %s, which failed", name)
		}
	}
	if v := f.verifyVolume(pv.ID, false); v.Failed() {
		t.Errorf("the container does not read back: %v %v", v.Findings, v.Metadata)
	}
}

// TestALongDirectoryNameStillFitsAsAContainer: a 249-byte directory name made a
// 261-byte container name, refused part way through the volume and on every rerun.
func TestALongDirectoryNameStillFitsAsAContainer(t *testing.T) {
	f := newFixture(t, 8<<20, plan.Layout{TarBelow: 1 << 20, MaxContainer: 1 << 30})
	f.group = 1 << 20
	long := strings.Repeat("d", 249)
	f.write(map[string]int{long + "/a.txt": 1000, long + "/b.txt": 1000, "other/big.bin": 2 << 20})
	p := f.plan()
	f.writeAll(p)
	dest, _ := f.restoreAll(p, p.Generation)
	compareTrees(t, f.src, dest)
}

func TestSplitFileSpansVolumes(t *testing.T) {
	f, p, path := splitFixture(t)
	f.writeAll(p)

	rec, ok := f.cat.Lookup(path)
	if !ok {
		t.Fatal("huge.bin was not recorded")
	}
	if len(rec.Parts) != len(p.Volumes) {
		t.Fatalf("expected %d parts, got %d", len(p.Volumes), len(rec.Parts))
	}
	var covered int64
	for _, part := range rec.Parts {
		if part.Hash == "" {
			t.Errorf("fragment on %s has no digest, so that volume cannot be verified alone", part.Volume)
		}
		covered += part.Length
	}
	if covered != rec.Size {
		t.Errorf("fragments cover %d bytes, the file is %d", covered, rec.Size)
	}

	for _, pv := range p.Volumes {
		if res := f.verifyVolume(pv.ID, false); res.Failed() {
			t.Errorf("%s: %v", pv.ID, res.Findings)
		}
	}

	dest, results := f.restoreAll(p, 1)
	for _, r := range results[:len(results)-1] {
		if len(r.Incomplete) != 1 {
			t.Errorf("%s should have reported the file as incomplete, got %v", r.Volume, r.Incomplete)
		}
	}
	compareTrees(t, f.src, dest)
}

// TestALongFileNameStillFitsAsAFragment: ".partNNN" took a split file's name
// over 247 bytes past the filesystem's limit.
func TestALongFileNameStillFitsAsAFragment(t *testing.T) {
	f := newFixture(t, 1<<20, plan.Layout{TarBelow: -1})
	f.write(map[string]int{strings.Repeat("h", 250): (2 << 20) + 12345})
	p := f.plan(func(o *plan.PackOptions) {
		o.AllowSplit = true
		o.SplitMin = 1
	})
	f.writeAll(p)
	dest, _ := f.restoreAll(p, p.Generation)
	compareTrees(t, f.src, dest)
}

func TestObjectNamesStayInsideTheVolume(t *testing.T) {
	cases := []string{
		"/storage/a", "storage/../../etc/passwd", "/../../etc/passwd", "//storage//a",
	}
	for _, in := range cases {
		for _, got := range []string{dataObjectName(in), plan.StoredName(in), fragmentObjectName(in, 1)} {
			if strings.HasPrefix(got, "/") {
				t.Errorf("%q produced the absolute name %q", in, got)
			}
			if got == ".." || strings.HasPrefix(got, "../") {
				t.Errorf("%q produced %q, which climbs out of the volume", in, got)
			}
		}
	}
}

// TestReconcileFinishesAnInterruptedStamp: a run that died between the two
// stamps left a cartridge no later run could finish.
func TestReconcileFinishesAnInterruptedStamp(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{})
	ctx := context.Background()

	vol, done := f.mount("LTO001")
	if err := putJSON(ctx, vol, archiveObject, &archiveHeader{
		Magic: archiveMagic, Format: headerFormat, Archive: "test-archive",
	}); err != nil {
		t.Fatal(err)
	}
	done()

	vol, done = f.mount("LTO001")
	defer done()
	h, err := Reconcile(ctx, vol, "test-archive", "LTO001", 1)
	if err != nil {
		t.Fatalf("a half-stamped volume of our own archive was refused: %v", err)
	}
	if h.Volume != "LTO001" || h.Archive != "test-archive" {
		t.Errorf("the volume header does not identify the volume: %+v", h)
	}
}

func TestHeadersThatDisagreeAreRefused(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{})
	ctx := context.Background()

	vol, done := f.mount("LTO001")
	if err := putJSON(ctx, vol, archiveObject, &archiveHeader{
		Magic: archiveMagic, Format: headerFormat, Archive: "test-archive",
	}); err != nil {
		t.Fatal(err)
	}
	if err := putJSON(ctx, vol, headerObject, &volumeHeader{
		Magic: headerMagic, Format: headerFormat, Archive: "a-different-archive", Volume: "LTO001",
	}); err != nil {
		t.Fatal(err)
	}
	done()

	vol, done = f.mount("LTO001")
	defer done()
	_, err := Reconcile(ctx, vol, "test-archive", "LTO001", 1)
	if err == nil {
		t.Fatal("a volume whose two headers name different archives was accepted")
	}
	if !strings.Contains(err.Error(), "disagrees") {
		t.Errorf("the error should say the volume's own metadata disagrees: %v", err)
	}
	if errors.Is(err, ErrForeign) {
		t.Error("a self-contradictory volume is corrupt, not foreign")
	}
}

// TestVolumeIdentityFollowsTheMediumNotTheMountPoint: the volume ID was the mount
// directory's name, so a cartridge mounted elsewhere became another volume.
func TestVolumeIdentityFollowsTheMediumNotTheMountPoint(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{})
	f.write(map[string]int{"a.bin": 4096})
	p := f.plan()
	ctx := context.Background()

	vol, done := f.mount("drive")
	res, err := Write(ctx, vol, p.Volumes[0], f.cat, Options{
		Archive: f.cat.Header.Archive, Generation: p.Generation,
	})
	done()
	if err != nil {
		t.Fatal(err)
	}
	if res.Volume != p.Volumes[0].ID {
		t.Fatalf("the write recorded volume %q, want %q; identity came from the mount point",
			res.Volume, p.Volumes[0].ID)
	}
	for _, rec := range res.Records {
		if rec.Volume != p.Volumes[0].ID {
			t.Fatalf("%s was recorded on volume %q, want %q", rec.Path, rec.Volume, p.Volumes[0].ID)
		}
	}

	if err := os.Rename(filepath.Join(f.shelf, "drive"), filepath.Join(f.shelf, "some-other-drive")); err != nil {
		t.Fatal(err)
	}

	vol, done = f.mount("some-other-drive")
	defer done()
	got, err := VolumeIDOn(ctx, vol)
	if err != nil {
		t.Fatal(err)
	}
	if got != p.Volumes[0].ID {
		t.Errorf("after remounting elsewhere the volume identified as %q, want %q", got, p.Volumes[0].ID)
	}

	vres, err := Verify(ctx, vol, f.cat, false)
	if err != nil {
		t.Fatal(err)
	}
	if vres.Failed() || vres.Checked == 0 {
		t.Errorf("verify after remounting checked %d objects, findings %v", vres.Checked, vres.Findings)
	}
}

// TestTheWrongCartridgeInTheDriveIsRefused: the check compared the medium's
// header with the mount point's name, so it always agreed with itself.
func TestTheWrongCartridgeInTheDriveIsRefused(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{})
	ctx := context.Background()

	vol, done := f.mount("drive")
	if _, err := Reconcile(ctx, vol, "test-archive", "LTO001", 1); err != nil {
		t.Fatal(err)
	}
	done()

	vol, done = f.mount("drive")
	defer done()
	_, err := Write(ctx, vol, &plan.Volume{ID: "LTO002"}, f.cat, Options{
		Archive: "test-archive", Generation: 1,
	})
	if err == nil {
		t.Fatal("writing LTO002 onto the cartridge holding LTO001 was accepted")
	}
	for _, want := range []string{"LTO001", "LTO002"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error does not name %s: %v", want, err)
		}
	}
	if errors.Is(err, ErrForeign) {
		t.Error("the right archive's wrong cartridge is not a foreign volume")
	}
	if strings.Contains(err.Error(), "-volume") {
		t.Errorf("the advice names a volume to write that the plan may not hold: %v", err)
	}
}

// TestReconcileStampsNothingOnACartridgeAnotherArchiveStarted: our archive header
// was stamped beside another archive's volume header, branding the cartridge for both.
func TestReconcileStampsNothingOnACartridgeAnotherArchiveStarted(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{})
	ctx := context.Background()
	vol, done := f.mount("drive")
	defer done()
	theirs := &volumeHeader{Magic: headerMagic, Format: headerFormat, Archive: "their-archive", Volume: "LTO001"}
	if err := putJSON(ctx, vol, headerObject, theirs); err != nil {
		t.Fatal(err)
	}

	if _, err := Reconcile(ctx, vol, "test-archive", "LTO001", 1); !errors.Is(err, ErrForeign) {
		t.Errorf("another archive's cartridge was not refused as foreign: %v", err)
	}
	if _, err := readArchiveHeader(ctx, vol); !errors.Is(err, errBlank) {
		t.Errorf("our archive header was stamped on their cartridge: %v", err)
	}
}

func TestMalformedHeadersAreRefused(t *testing.T) {
	ctx := context.Background()
	future := headerFormat + 1

	cases := []struct {
		name   string
		object string
		header any
		want   string
	}{
		{"an archive header with the wrong magic", archiveObject,
			&archiveHeader{Magic: "something-else", Format: headerFormat, Archive: "test-archive"},
			"not a kura archive"},
		{"an archive header from a newer kura", archiveObject,
			&archiveHeader{Magic: archiveMagic, Format: future, Archive: "test-archive"},
			"newer kura"},
		{"an archive header naming no archive", archiveObject,
			&archiveHeader{Magic: archiveMagic, Format: headerFormat},
			"names no archive"},
		{"a volume header with the wrong magic", headerObject,
			&volumeHeader{Magic: "something-else", Format: headerFormat, Archive: "test-archive", Volume: "LTO001"},
			"not a kura volume"},
		{"a volume header from a newer kura", headerObject,
			&volumeHeader{Magic: headerMagic, Format: future, Archive: "test-archive", Volume: "LTO001"},
			"newer kura"},
		{"a volume header naming no archive", headerObject,
			&volumeHeader{Magic: headerMagic, Format: headerFormat, Volume: "LTO001"},
			"names no archive"},
		{"a volume header naming no volume", headerObject,
			&volumeHeader{Magic: headerMagic, Format: headerFormat, Archive: "test-archive"},
			"names no volume"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, 4<<20, plan.Layout{})
			vol, done := f.mount("drive")
			if tc.object == headerObject { // a sound archive header, or Reconcile never reaches this one
				if err := putJSON(ctx, vol, archiveObject, &archiveHeader{
					Magic: archiveMagic, Format: headerFormat, Archive: "test-archive",
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err := putJSON(ctx, vol, tc.object, tc.header); err != nil {
				t.Fatal(err)
			}
			done()

			vol, done = f.mount("drive")
			defer done()
			_, err := Reconcile(ctx, vol, "test-archive", "LTO001", 1)
			if err == nil {
				t.Fatal("Reconcile accepted it")
			}
			if errors.Is(err, errBlank) {
				t.Error("a header that is present but malformed is corrupt, not blank")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not mention %q", err, tc.want)
			}
		})
	}
}

func TestAnEncryptedArchiveIsRefusedForNow(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{})
	ctx := context.Background()

	vol, done := f.mount("drive")
	if err := putJSON(ctx, vol, archiveObject, &archiveHeader{
		Magic: archiveMagic, Format: headerFormat, Archive: "test-archive",
		Encrypted: true,
	}); err != nil {
		t.Fatal(err)
	}
	done()

	vol, done = f.mount("drive")
	defer done()
	_, err := Reconcile(ctx, vol, "test-archive", "LTO001", 1)
	if err == nil || !strings.Contains(err.Error(), "encrypt") {
		t.Fatalf("an encrypted archive should be refused plainly, got %v", err)
	}
}

// TestAVolumeAheadOfTheCatalogStopsRatherThanGuessing is DESIGN §11's Volume
// ahead row, which stops until adopting is built.
func TestAVolumeAheadOfTheCatalogStopsRatherThanGuessing(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{})
	f.write(map[string]int{"a.bin": 2048})
	p := f.plan()
	ctx := context.Background()

	vol, done := f.mount("drive")
	if _, err := Write(ctx, vol, p.Volumes[0], f.cat, Options{
		Archive: f.cat.Header.Archive, Generation: 3, // ahead of the run below, at 1
	}); err != nil {
		t.Fatal(err)
	}
	done()

	vol, done = f.mount("drive")
	defer done()
	_, err := Reconcile(ctx, vol, f.cat.Header.Archive, p.Volumes[0].ID, 1)
	if err == nil {
		t.Fatal("a volume ahead of the catalog was accepted for writing")
	}
	if !strings.Contains(err.Error(), "ahead of the catalog") {
		t.Errorf("the error should say the volume is ahead: %v", err)
	}
}

func TestReadingABlankVolumeSaysItIsBlank(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{})
	ctx := context.Background()
	vol, done := f.mount("drive")
	defer done()

	if _, err := Verify(ctx, vol, f.cat, false); !errors.Is(err, errBlank) {
		t.Errorf("Verify on a blank volume: %v, want errBlank", err)
	}
	if _, err := Restore(ctx, vol, f.cat, 1, t.TempDir(), false); !errors.Is(err, errBlank) {
		t.Errorf("Restore on a blank volume: %v, want errBlank", err)
	}
}

func TestReconcileRefusesAnEmptyVolumeID(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{})
	vol, done := f.mount("slot-1")
	defer done()

	if _, err := Reconcile(context.Background(), vol, "test-archive", "", 1); err == nil {
		t.Fatal("Reconcile accepted an empty volume ID")
	}
}

// TestTheArchiveHeaderIsIdenticalOnEveryVolume is DESIGN §3.1.
func TestTheArchiveHeaderIsIdenticalOnEveryVolume(t *testing.T) {
	f, p, _ := splitFixture(t)
	f.writeAll(p)

	var first []byte
	for _, pv := range p.Volumes {
		vol, done := f.mount(pv.ID)
		rc, err := vol.Get(context.Background(), archiveObject)
		if err != nil {
			t.Fatalf("%s carries no archive header: %v", pv.ID, err)
		}
		b, err := io.ReadAll(rc)
		rc.Close()
		done()
		if err != nil {
			t.Fatal(err)
		}
		if first == nil {
			first = b
		} else if !bytes.Equal(first, b) {
			t.Errorf("%s carries a different archive header:\n%s\nvs\n%s", pv.ID, first, b)
		}
	}
}

// TestASecondGenerationOnTheSameVolumeGetsItsOwnCatalog: a later generation found
// the number-named copies taken and skipped them, so the volume indexed its first cycle only.
func TestASecondGenerationOnTheSameVolumeGetsItsOwnCatalog(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: -1})
	f.write(map[string]int{"first.bin": 2048})
	g1 := f.plan()
	f.writeAll(g1)

	f.write(map[string]int{"second.bin": 4096})
	g2 := f.plan()
	if g2.Generation != 2 {
		t.Fatalf("second plan is generation %d, want 2", g2.Generation)
	}
	if g2.Volumes[0].ID != g1.Volumes[0].ID {
		t.Fatalf("this test needs both generations on one cartridge, got %s then %s",
			g1.Volumes[0].ID, g2.Volumes[0].ID)
	}
	f.writeAll(g2)

	copies := f.readableCopies(g1.Volumes[0].ID)
	byGen := map[int]int{}
	for name := range copies {
		byGen[generationOf(name)]++
	}
	for _, gen := range []int{1, 2} {
		if byGen[gen] != CatalogCopies {
			t.Errorf("generation %d has %d readable catalog copies on the volume, want %d", gen, byGen[gen], CatalogCopies)
		}
	}
	newest, older := copies[catalogObjectName(2, 0)], copies[catalogObjectName(1, 0)]
	if newest == nil || older == nil {
		t.Fatal("the first copy of each generation does not read back")
	}

	for _, want := range []string{"first.bin", "second.bin"} {
		if _, ok := newest.Lookup(filepath.Join(f.src, want)); !ok {
			t.Errorf("the generation-2 catalog on the volume does not know about %s", want)
		}
	}
	if newest.Header.Generation != 2 {
		t.Errorf("the on-volume catalog says generation %d, want 2", newest.Header.Generation)
	}
	if _, ok := older.Lookup(filepath.Join(f.src, "second.bin")); ok {
		t.Error("the generation-1 catalog was rewritten; it should still describe generation 1 only")
	}
}

func TestNewestGenerationComesFromTheListing(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: -1})

	vol, done := f.mount("V001")
	got, err := newestGeneration(context.Background(), vol)
	if err != nil {
		t.Fatal(err)
	}
	if got != 0 {
		t.Errorf("a blank volume reports generation %d, want 0", got)
	}
	done()

	// names of different lengths: the second of two alike would be a copy of the first, not new
	f.write(map[string]int{"alpha.bin": 2048})
	f.writeAll(f.plan())
	f.write(map[string]int{"beta-two.bin": 4096})
	f.writeAll(f.plan())

	vol, done = f.mount("V001")
	defer done()
	got, err = newestGeneration(context.Background(), vol)
	if err != nil {
		t.Fatal(err)
	}
	if got != 2 {
		t.Errorf("newestGeneration = %d after two cycles, want 2", got)
	}
}

func TestGenerationOfParsesOnlyItsOwnNamespace(t *testing.T) {
	for name, want := range map[string]int{
		"generations/g0001/catalog.000.jsonl.gz": 1,
		"generations/g0042/catalog.001.jsonl.gz": 42,
		"generations/g0000/catalog.000.jsonl.gz": 0,
		"generations/nope/catalog.000.jsonl.gz":  0,
		"generations/gxx/catalog.000.jsonl.gz":   0,
		"generations/g0001":                      0,
		"containers/g0001/x.part001.tar":         0,
		"data/storage/film.mkv":                  0,
		"kura.volume.json":                       0,
	} {
		if got := generationOf(name); got != want {
			t.Errorf("generationOf(%q) = %d, want %d", name, got, want)
		}
	}
}

type syncOrder struct {
	volume.Volume
	ops []string
}

func (v *syncOrder) Put(ctx context.Context, name string, size int64, r io.Reader) error {
	v.ops = append(v.ops, name)
	return v.Volume.Put(ctx, name, size, r)
}

func (v *syncOrder) Sync(ctx context.Context) error {
	v.ops = append(v.ops, "sync")
	return v.Volume.Sync(ctx)
}

// TestAStampIsDurableBeforeAnythingDependsOnIt: the headers waited for the volume's
// final flush, so a power cut could zero kura.volume.json under a cartridge of objects.
func TestAStampIsDurableBeforeAnythingDependsOnIt(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: -1})
	f.write(map[string]int{"a.bin": 8192, "b.bin": 100})
	p := f.plan()
	vol, done := f.mount(p.Volumes[0].ID)
	defer done()
	rec := &syncOrder{Volume: vol}
	if _, err := Write(context.Background(), rec, p.Volumes[0], f.cat, Options{Archive: f.cat.Header.Archive, Generation: p.Generation}); err != nil {
		t.Fatal(err)
	}
	for i, op := range rec.ops {
		if (op == archiveObject || op == headerObject) && (i+1 == len(rec.ops) || rec.ops[i+1] != "sync") {
			t.Errorf("%s was not flushed before the next step: %v", op, rec.ops)
		}
	}
}

type failingPuts struct {
	volume.Volume
	fails func(name string) bool
	err   error
}

func (v failingPuts) Put(ctx context.Context, name string, size int64, r io.Reader) error {
	if v.fails(name) {
		return v.err
	}
	return v.Volume.Put(ctx, name, size, r)
}

// TestAContainerTheMediumRefusesCostsOnlyItsMembers: a container the medium
// would not take failed the whole volume, on every rerun.
func TestAContainerTheMediumRefusesCostsOnlyItsMembers(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		failsVol bool
	}{
		{"a name the medium will not take", errors.New("mkdirat containers/g0001: not a directory"), false},
		{"a full medium", fmt.Errorf("%w: no room", volume.ErrVolumeFull), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, 4<<20, plan.Layout{TarBelow: 1 << 16})
			f.write(map[string]int{"docs/a.md": 2000, "docs/b.md": 3000, "big.bin": 1 << 17})
			p := f.plan()
			pv := p.Volumes[0]
			vol, done := f.mount(pv.ID)
			defer done()
			isContainer := func(name string) bool { return strings.HasPrefix(name, containerPrefix) }
			res, err := Write(context.Background(), failingPuts{vol, isContainer, tc.err}, pv, f.cat,
				Options{Archive: f.cat.Header.Archive, Generation: p.Generation})
			switch {
			case tc.failsVol:
				if !errors.Is(err, volume.ErrVolumeFull) {
					t.Errorf("a full medium did not end the volume: %v", err)
				}
				return
			case err != nil:
				t.Fatalf("one container failed the volume: %v", err)
			}
			for _, m := range []string{"docs/a.md", "docs/b.md"} {
				if !reportedAsProblem(res, filepath.Join(f.src, m)) {
					t.Errorf("%s, in the refused container, was not reported", m)
				}
			}
			if recordFor(res, filepath.Join(f.src, "big.bin")) == nil {
				t.Error("big.bin, outside the container, was not recorded")
			}
		})
	}
}

// repeatMember rewrites rec's container with its member twice, one copy damaged.
func repeatMember(t *testing.T, f *fixture, slot string, rec *catalog.Record, damagedFirst bool) {
	t.Helper()
	path := filepath.Join(f.shelf, slot, filepath.FromSlash(rec.ReadFrom()))
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(bytes.NewReader(b))
	var out bytes.Buffer
	tw := tar.NewWriter(&out)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		copies := [][]byte{data}
		if hdr.Name == rec.Object {
			bad := append([]byte(nil), data...)
			bad[0] ^= 0xFF
			copies = [][]byte{data, bad}
			if damagedFirst {
				copies = [][]byte{bad, data}
			}
		}
		for _, c := range copies {
			if err := tw.WriteHeader(hdr); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write(c); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, out.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestVerifyAndRestoreAgreeOnARepeatedMember: verify judged the last copy of a
// repeated member and restore produced the first.
func TestVerifyAndRestoreAgreeOnARepeatedMember(t *testing.T) {
	for _, damagedFirst := range []bool{false, true} {
		f := newFixture(t, 4<<20, plan.Layout{TarBelow: 1 << 16})
		f.write(map[string]int{"a.txt": 900, "b.txt": 800})
		p := f.plan()
		f.writeAll(p)
		id := p.Volumes[0].ID
		rec, _ := f.cat.Lookup(filepath.Join(f.src, "a.txt"))
		repeatMember(t, f, id, rec, damagedFirst)

		vres := f.verifyVolume(id, false)
		rres := f.restoreVolume(id, p.Generation, t.TempDir())
		verifyFails, restoreFails := false, false
		for _, x := range vres.Findings {
			verifyFails = verifyFails || x.Path == rec.Path
		}
		for _, x := range rres.Failed {
			restoreFails = restoreFails || x.Path == rec.Path
		}
		if verifyFails != restoreFails || verifyFails != damagedFirst {
			t.Errorf("damaged copy first %v: verify failed %v, restore failed %v", damagedFirst, verifyFails, restoreFails)
		}
	}
}

// TestARestoreDoesNotReportAnotherCartridgesLossAsItsOwn: restoring a volume that
// produced everything it holds listed another volume's loss and exited 1.
func TestARestoreDoesNotReportAnotherCartridgesLossAsItsOwn(t *testing.T) {
	f := newFixture(t, 1<<20, plan.Layout{TarBelow: -1})
	f.write(map[string]int{"a.bin": 600 << 10, "b.bin": 600 << 10})
	p := planTwoVolumes(t, f, 700<<10)
	f.writeAll(p)
	v0, v1 := p.Volumes[0].ID, p.Volumes[1].ID
	f.cat.OnVolume(v1)[0].MarkLost(catalog.Lost{Gen: 1, Reason: catalog.LostMedia, Detail: "test"})

	res := f.restoreVolume(v0, p.Generation, t.TempDir())
	if !res.OK() || len(res.Lost) > 0 {
		t.Errorf("restoring %s reported %v lost (OK %v); that loss is on %s", v0, res.Lost, res.OK(), v1)
	}
}

// TestAContainerNeverOutgrowsItsPlannedSize: the plan left out the extended header
// of every nanosecond mtime and non-ASCII name, a kilobyte a member.
func TestAContainerNeverOutgrowsItsPlannedSize(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: 1 << 16})
	spec := make(map[string]int)
	for i := range 50 {
		spec[fmt.Sprintf("d/a%02d", i)] = 100
		spec[fmt.Sprintf("d/音%02d", i)] = 100
	}
	f.write(spec)
	mtime := time.Date(2025, 3, 14, 15, 9, 26, 535897932, time.UTC)
	for rel := range spec {
		if err := os.Chtimes(filepath.Join(f.src, rel), mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	p := f.plan()
	planned := make(map[string]int64)
	for _, v := range p.Volumes {
		for _, it := range v.Items {
			for _, c := range it.Containers {
				planned[c.Name] = c.Size
			}
		}
	}
	if len(planned) == 0 {
		t.Fatal("setup: nothing went into a container")
	}
	f.writeVolume(p.Volumes[0], Options{
		Generation: p.Generation,
		OnObject: func(name string, size int64) {
			if want, ok := planned[name]; ok && size > want {
				t.Errorf("%s is %d bytes on the volume, the plan packed it at %d", name, size, want)
			}
		},
	})
}

// TestTwoNamesForOneMemberAreBothRestored: a tar member cannot be read twice, so
// a copy's second name has to come from the first.
func TestTwoNamesForOneMemberAreBothRestored(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: 1 << 16})
	f.write(map[string]int{"docs/a.txt": 900})
	f.writeAll(f.plan())
	f.write(map[string]int{"docs/b.txt": 900}) // a name of the same length gets the same bytes
	p2 := f.plan()
	if len(p2.Reused) != 1 {
		t.Fatalf("setup: the copy was not matched, %d reused", len(p2.Reused))
	}
	f.cat.AddNew(p2.Reused...)

	dest := t.TempDir()
	res := f.restoreVolume("V001", p2.Generation, dest)
	if res.Restored != 2 || len(res.Failed) != 0 {
		t.Fatalf("restored %d with failures %v, want both names", res.Restored, res.Failed)
	}
	compareTrees(t, f.src, dest)
}

func TestAContainerThatDoesNotReadCostsOnlyItsMembers(t *testing.T) {
	for _, tc := range []struct {
		name   string
		damage func(t *testing.T, path string)
		want   string
	}{
		{"garbage where the first header was", func(t *testing.T, path string) {
			fh, err := os.OpenFile(path, os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer fh.Close()
			if _, err := fh.Write(bytes.Repeat([]byte{0xFF}, 512)); err != nil {
				t.Fatal(err)
			}
		}, "invalid tar header"},
		{"zero-filled", zeroFill, "container does not hold member"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, 4<<20, plan.Layout{TarBelow: 1 << 16})
			f.write(map[string]int{"docs/a.md": 900, "docs/b.md": 950, "big.bin": 1 << 17})
			p := f.plan()
			f.writeAll(p)
			member, _ := f.cat.Lookup(filepath.Join(f.src, "docs/a.md"))
			tc.damage(t, filepath.Join(f.shelf, member.Volume, filepath.FromSlash(member.Container)))

			_, results := f.restoreAll(p, p.Generation)
			res := results[0]
			if res.Restored != 1 || len(res.Failed) != 2 {
				t.Fatalf("restored %d with failures %v; want big.bin alone restored and both members failed", res.Restored, res.Failed)
			}
			for _, fail := range res.Failed {
				if !strings.Contains(fail.Err.Error(), tc.want) {
					t.Errorf("%s failed with %v, want %q", fail.Path, fail.Err, tc.want)
				}
			}
		})
	}
}

func TestATruncatedObjectFailsOnlyItsFileOnRestore(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: -1})
	f.write(map[string]int{"a.bin": 8192, "b.bin": 4096})
	p := f.plan()
	f.writeAll(p)
	rec, _ := f.cat.Lookup(filepath.Join(f.src, "a.bin"))
	if err := os.Truncate(filepath.Join(f.shelf, rec.Volume, filepath.FromSlash(rec.Object)), 100); err != nil {
		t.Fatal(err)
	}

	dest, results := f.restoreAll(p, p.Generation)
	res := results[0]
	if res.Restored != 1 || len(res.Failed) != 1 || !strings.Contains(res.Failed[0].Err.Error(), "read 100 bytes, the catalog says 8192") {
		t.Fatalf("restored %d with failures %v", res.Restored, res.Failed)
	}
	if _, err := os.Stat(filepath.Join(dest, strings.TrimPrefix(f.src, "/"), "a.bin")); !os.IsNotExist(err) {
		t.Errorf("a short a.bin was left under its real name: %v", err)
	}
}

// TestAContainerWhoseEveryMemberFailsIsNotPlaced: an empty container is an object
// no record names, on media that never gives the space back.
func TestAContainerWhoseEveryMemberFailsIsNotPlaced(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: 1 << 20, MaxContainer: 1 << 30})
	f.write(map[string]int{"box/a.txt": 1000, "box/b.txt": 1000, "big.bin": 2 << 20})
	p := f.plan()
	pv := p.Volumes[0]
	for _, name := range []string{"box/a.txt", "box/b.txt"} {
		if err := os.Remove(filepath.Join(f.src, name)); err != nil {
			t.Fatal(err)
		}
	}

	res := f.writeVolume(pv, Options{Generation: p.Generation})
	if res.Containers != 0 || len(res.Problems) != 2 || len(res.Records) != 1 {
		t.Fatalf("%d containers, problems %v, %d records; want both members reported and only big.bin recorded",
			res.Containers, res.Problems, len(res.Records))
	}
	vol, done := f.mount(pv.ID)
	defer done()
	objs, err := vol.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range objs {
		if strings.HasPrefix(o.Name, containerPrefix) {
			t.Errorf("%s was placed with no member in it", o.Name)
		}
	}
}
