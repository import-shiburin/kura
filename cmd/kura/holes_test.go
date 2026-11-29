package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"kura/internal/archive"
	"kura/internal/catalog"
	"kura/internal/plan"
	"kura/internal/volume"
	"kura/internal/workdir"
)

// runPlan and runWrite exit on a refusal, so a cycle drives only the success path.
type cycle struct {
	t     *testing.T
	root  string
	shelf string
	slots int
}

func newCycle(t *testing.T) *cycle {
	t.Helper()
	base := t.TempDir()
	t.Setenv(workdir.RootEnv, filepath.Join(base, "home"))
	c := &cycle{t: t, root: filepath.Join(base, "src"), shelf: filepath.Join(base, "shelf")}
	for _, d := range []string{c.root, c.shelf} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

func writeTree(t *testing.T, root string, spec map[string]int) {
	t.Helper()
	for rel, size := range spec {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, size)
		for i := range buf {
			buf[i] = byte((i*7 + len(rel)) % 251)
		}
		if err := os.WriteFile(p, buf, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func moveFile(t *testing.T, from, to string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(from, to); err != nil {
		t.Fatal(err)
	}
}

func (c *cycle) workdir() workdir.Dir {
	c.t.Helper()
	d, err := workdir.Resolve("", "")
	if err != nil {
		c.t.Fatal(err)
	}
	return d
}

func (c *cycle) plan() *plan.Plan {
	c.t.Helper()
	runPlan(planFlags([]string{"-root", c.root, "-capacity", "50MB", "-headroom", "0", "-quiet"}))
	p, err := loadPlan(c.workdir().Plan())
	if err != nil {
		c.t.Fatal(err)
	}
	return p
}

func (c *cycle) writeAll(p *plan.Plan) {
	c.t.Helper()
	if len(p.Volumes) == 0 { // nothing to place, still a generation to record
		runWrite(writeFlags([]string{"-mount", c.shelf, "-allow-any-dir", "-quiet"}))
		return
	}
	for range p.Volumes {
		c.slots++
		slot := filepath.Join(c.shelf, "slot"+strconv.Itoa(c.slots))
		if err := os.MkdirAll(slot, 0o755); err != nil {
			c.t.Fatal(err)
		}
		runWrite(writeFlags([]string{"-mount", slot, "-allow-any-dir", "-quiet"}))
	}
}

func entries(p *plan.Plan) int {
	n := 0
	for _, v := range p.Volumes {
		n += len(v.Entries)
	}
	return n
}

func (c *cycle) catalog() *catalog.Catalog {
	c.t.Helper()
	cat, err := catalog.Load(c.workdir().Catalog())
	if err != nil {
		c.t.Fatal(err)
	}
	return cat
}

// TestARenamedFileStaysInTheArchive: a move tombstoned the old path and never
// recorded the new one.
func TestARenamedFileStaysInTheArchive(t *testing.T) {
	c := newCycle(t)
	writeTree(t, c.root, map[string]int{"Movie/film.mkv": 3 << 20, "Docs/notes.md": 900})
	c.writeAll(c.plan())

	old := filepath.Join(c.root, "Movie/film.mkv")
	renamed := filepath.Join(c.root, "Film/film.mkv")
	moveFile(t, old, renamed)

	p := c.plan()
	if len(p.Reused) != 1 || entries(p) != 0 {
		t.Fatalf("this test needs the scan to match the moved file against its existing copy, got reused=%d to write=%d",
			len(p.Reused), entries(p))
	}
	c.writeAll(p)

	cat := c.catalog()
	rec, ok := cat.Lookup(renamed)
	if !ok {
		t.Fatalf("after a cycle that reported the move as \"already written\", %s is in no generation at all", renamed)
	}
	if rec.Volume == "" || rec.Gen != p.Generation {
		t.Errorf("the moved file's record should be a generation-%d pointer at the bytes already on media, got volume %q gen %d",
			p.Generation, rec.Volume, rec.Gen)
	}
	if _, ok := cat.Lookup(old); ok {
		t.Errorf("the vacated path %s is still live", old)
	}

	next := c.plan()
	if len(next.Reused) != 0 || entries(next) != 0 {
		t.Errorf("the cycle after the move still sees the file as reused=%d to write=%d; it was never recorded",
			len(next.Reused), entries(next))
	}
}

// TestARefreshedRecordSettlesOnStatDataNextCycle: after a chmod -R every file
// was re-read in full on every cycle.
func TestARefreshedRecordSettlesOnStatDataNextCycle(t *testing.T) {
	c := newCycle(t)
	writeTree(t, c.root, map[string]int{"a.bin": 2 << 20, "b.bin": 3 << 20})
	c.writeAll(c.plan())

	if err := os.Chmod(filepath.Join(c.root, "a.bin"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := c.plan()
	if len(p.Refreshed) != 1 || entries(p) != 0 {
		t.Fatalf("this test needs the file read and found identical, got refreshed=%d to write=%d",
			len(p.Refreshed), entries(p))
	}
	c.writeAll(p)

	next := c.plan()
	if len(next.Refreshed) != 0 {
		t.Errorf("a file verified identical last cycle was read again (%d refreshed); the new ctime never reached the catalog",
			len(next.Refreshed))
	}
}

// TestPlanNeverReusesAVolumeIDTheArchiveHasWritten: the second generation
// named its first volume LTO001 again, so two cartridges answered to one ID.
func TestPlanNeverReusesAVolumeIDTheArchiveHasWritten(t *testing.T) {
	c := newCycle(t)
	writeTree(t, c.root, map[string]int{"a/one.bin": 3 << 20})
	c.writeAll(c.plan())

	writeTree(t, c.root, map[string]int{"b/two.bin": 4 << 20})
	p := c.plan()
	if len(p.Volumes) == 0 {
		t.Fatal("generation 2 has nothing to write; the test needs a volume")
	}

	written := map[string]bool{}
	for _, v := range c.catalog().Header.Volumes {
		written[v.ID] = true
	}
	for _, pv := range p.Volumes {
		if written[pv.ID] {
			t.Errorf("generation %d plans to write %s, which the catalog already lists as written: two cartridges would answer to one ID",
				p.Generation, pv.ID)
		}
	}
}

// TestFirstWriteRefusesAForeignCartridge: a catalog that had lost its ID let a
// write put this archive's files on another archive's cartridge.
func TestFirstWriteRefusesAForeignCartridge(t *testing.T) {
	ctx := context.Background()
	drive := filepath.Join(t.TempDir(), "drive")
	vol, err := volume.Open(drive, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer vol.Close()

	if _, err := archive.Reconcile(ctx, vol, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "LTO001", 1); err != nil {
		t.Fatal(err)
	}

	cat := catalog.New()
	p := &plan.Plan{Archive: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", ID: "plan-a"}
	catalogPath := filepath.Join(t.TempDir(), "catalog.jsonl.gz")

	if err := ensureArchiveID(cat, p, catalogPath); err != nil {
		t.Fatal(err)
	}
	if cat.Header.Archive != p.Archive {
		t.Fatalf("the catalog took %q, not the plan's archive", cat.Header.Archive)
	}
	pv := &plan.Volume{ID: "LTO001"}
	if _, err := archive.Write(ctx, vol, pv, cat, archive.Options{Archive: cat.Header.Archive, Generation: 1, Plan: p.ID}); !errors.Is(err, archive.ErrForeign) {
		t.Fatalf("a cartridge belonging to archive bbbb was written by archive aaaa: %v", err)
	}
}

// TestAMoveOntoBytesLostSincePlanningIsRecordedLost: a move matched to bytes a
// scrub then found damaged was recorded as protected.
func TestAMoveOntoBytesLostSincePlanningIsRecordedLost(t *testing.T) {
	c := newCycle(t)
	writeTree(t, c.root, map[string]int{"Movie/film.mkv": 3 << 20})
	c.writeAll(c.plan())

	old := filepath.Join(c.root, "Movie/film.mkv")
	renamed := filepath.Join(c.root, "Film/film.mkv")
	moveFile(t, old, renamed)
	p := c.plan()
	if len(p.Reused) != 1 {
		t.Fatalf("this test needs the move to be matched against the existing copy, got reused=%d", len(p.Reused))
	}

	cat := c.catalog()
	rec, ok := cat.Lookup(old)
	if !ok {
		t.Fatal("the original is not in the catalog")
	}
	rec.MarkLost(catalog.Lost{Gen: 1, Reason: catalog.LostMedia, Detail: "digest mismatch"})
	if err := catalog.Write(c.workdir().Catalog(), cat.Header, cat.Records); err != nil {
		t.Fatal(err)
	}

	c.writeAll(p)

	got, ok := c.catalog().Lookup(renamed)
	if !ok {
		t.Fatalf("%s is in no generation", renamed)
	}
	if !got.IsLost() {
		t.Errorf("%s was recorded as protected by bytes a scrub had already found unreadable", renamed)
	}
	next := c.plan()
	if entries(next) != 1 {
		t.Errorf("the next plan should write the moved file again, got %d entries", entries(next))
	}
}

// TestADeletionOnlyGenerationIsDated: a cycle that wrote no volume got no
// timeline entry.
func TestADeletionOnlyGenerationIsDated(t *testing.T) {
	c := newCycle(t)
	writeTree(t, c.root, map[string]int{"a.bin": 4096, "b.bin": 4096})
	c.writeAll(c.plan())
	if err := os.Remove(filepath.Join(c.root, "b.bin")); err != nil {
		t.Fatal(err)
	}
	p := c.plan()
	if len(p.Volumes) != 0 {
		t.Fatalf("a cycle that only deleted planned %d volumes", len(p.Volumes))
	}
	c.writeAll(p)

	for _, g := range c.catalog().Header.Timeline {
		if g.Gen == p.Generation {
			if g.Written == "" || g.Plan != p.ID || len(g.Volumes) != 0 {
				t.Errorf("generation %d in the timeline: %+v", p.Generation, g)
			}
			return
		}
	}
	t.Errorf("generation %d is not in the timeline", p.Generation)
}
