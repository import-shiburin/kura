package archive

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kura/internal/catalog"
	"kura/internal/plan"
	"kura/internal/volume"
)

// twoArchives writes a cartridge for each of two archives under one volume ID, as
// any two archives on a host get (DESIGN §8.1).
func twoArchives(t *testing.T) (ours, theirs *fixture, id string) {
	t.Helper()
	ours = newFixture(t, 4<<20, plan.Layout{TarBelow: -1})
	ours.write(map[string]int{"a.bin": 4096})
	pa := ours.plan()
	ours.writeAll(pa)

	theirs = newFixture(t, 4<<20, plan.Layout{TarBelow: -1})
	theirs.cat.Header.Archive = "somebody-elses-archive"
	theirs.write(map[string]int{"b.bin": 4096})
	pb := theirs.plan()
	theirs.writeAll(pb)

	if pa.Volumes[0].ID != pb.Volumes[0].ID {
		t.Fatalf("this test needs both archives to name their first cartridge alike, got %s and %s",
			pa.Volumes[0].ID, pb.Volumes[0].ID)
	}
	return ours, theirs, pa.Volumes[0].ID
}

// TestVerifyRefusesACartridgeFromAnotherArchive: verify read only kura.volume.json,
// took another archive's cartridge for ours and marked our records lost.
func TestVerifyRefusesACartridgeFromAnotherArchive(t *testing.T) {
	ours, theirs, id := twoArchives(t)

	vol, done := theirs.mount(id)
	res, err := Verify(context.Background(), vol, ours.cat, true)
	done()
	if err == nil {
		t.Fatalf("verify accepted another archive's cartridge as %s and reported %d findings against our records", res.Volume, len(res.Findings))
	}
	if !errors.Is(err, ErrForeign) {
		t.Errorf("the refusal should say the cartridge is foreign: %v", err)
	}
	for _, rec := range ours.cat.Records {
		if rec.IsLost() {
			t.Errorf("%s was marked lost by a scrub of a cartridge that never held it", rec.Path)
		}
	}
}

func TestRestoreRefusesACartridgeFromAnotherArchive(t *testing.T) {
	ours, theirs, id := twoArchives(t)
	dest := t.TempDir()

	vol, done := theirs.mount(id)
	_, err := Restore(context.Background(), vol, ours.cat, 1, dest, true)
	done()
	if err == nil {
		t.Fatal("restore accepted another archive's cartridge")
	}
	if !errors.Is(err, ErrForeign) {
		t.Errorf("the refusal should say the cartridge is foreign: %v", err)
	}
}

// TestVerifyDoesNotStampAVolumeItCouldNotCheck: a catalog with no records for the
// volume checked nothing, reported Clean and stamped LastVerified.
func TestVerifyDoesNotStampAVolumeItCouldNotCheck(t *testing.T) {
	ours := newFixture(t, 4<<20, plan.Layout{TarBelow: -1})
	ours.write(map[string]int{"a.bin": 4096})
	p := ours.plan()
	ours.writeAll(p)
	id := p.Volumes[0].ID

	stale := catalog.New()
	stale.Header.Archive = ours.cat.Header.Archive

	vol, done := ours.mount(id)
	res, err := Verify(context.Background(), vol, stale, true)
	done()
	if err == nil && !res.Failed() {
		t.Errorf("a volume the catalog holds no records for was reported clean after checking %d objects", res.Checked)
	}
	for _, v := range stale.Header.Volumes {
		if v.ID == id && v.LastVerified != "" {
			t.Errorf("LastVerified was stamped on a volume nothing was checked on")
		}
	}
}

// TestVerifyMarksOnlyTheDamagedVersion: markLost marked every version of the path
// on the volume, though loss is per version (DESIGN §5.1).
func TestVerifyMarksOnlyTheDamagedVersion(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: 1 << 16})
	f.write(map[string]int{"grow.bin": 900, "other.txt": 800})
	f.writeAll(f.plan())

	f.write(map[string]int{"grow.bin": 1 << 20}) // past the threshold: an object of its own
	f.writeAll(f.plan())

	path := filepath.Join(f.src, "grow.bin")
	versions := f.cat.Versions(path)
	if len(versions) != 2 {
		t.Fatalf("expected two versions of grow.bin, got %d", len(versions))
	}
	v1, v2 := versions[0], versions[1]
	if v1.Volume != v2.Volume {
		t.Fatalf("this test needs both versions on one cartridge, got %s and %s", v1.Volume, v2.Volume)
	}
	if !v1.Inside() || v2.Inside() {
		t.Fatalf("expected the first version in a container and the second as an object, got container=%q/%q", v1.Container, v2.Container)
	}

	flipByte(t, objectPath(f, v2.Volume, v2), 100)

	res := f.verifyVolume(v2.Volume, true)
	if len(res.Findings) != 1 {
		t.Fatalf("expected one finding, got %v", res.Findings)
	}
	if !v2.IsLost() {
		t.Error("the damaged version was not marked lost")
	}
	if v1.IsLost() {
		t.Error("the generation-1 version is intact inside its container and was marked lost with the generation-2 object: " +
			"loss is per version, and a restore of generation 1 now refuses a file it could produce")
	}
}

// TestADamagedArchiveHeaderDoesNotLockOutAnIntactCartridge: an unreadable
// kura.archive.json was fatal, so the cartridge could be neither scrubbed nor restored.
func TestADamagedArchiveHeaderDoesNotLockOutAnIntactCartridge(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: -1})
	f.write(map[string]int{"a.bin": 4096, "b.bin": 8192})
	p := f.plan()
	f.writeAll(p)
	pv := p.Volumes[0]
	zeroFill(t, filepath.Join(f.shelf, pv.ID, archiveObject))

	dest, restores := f.restoreAll(p, p.Generation)
	if !restores[0].OK() {
		t.Errorf("the restore did not produce what the volume holds: %v", restores[0].Failed)
	}
	if len(restores[0].Metadata) != 1 {
		t.Errorf("the damaged archive header should be reported, got %v", restores[0].Metadata)
	}
	compareTrees(t, f.src, dest)

	res := f.verifyVolume(pv.ID, true)
	if len(res.Metadata) != 1 || len(res.Findings) != 0 {
		t.Errorf("want the archive header as the one finding, got metadata %v and files %v", res.Metadata, res.Findings)
	}
}

// TestVerifyChecksAnInServiceVolumeThatRecordedNothing: verify refused a volume
// none of whose files were recorded, so it stayed overdue for ever.
func TestVerifyChecksAnInServiceVolumeThatRecordedNothing(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: -1})
	f.write(map[string]int{"a.bin": 4096})
	p := f.plan()
	f.write(map[string]int{"a.bin": 5000}) // grows between plan and write, so nothing is recorded
	if res := f.writeAll(p); len(res[0].Records) != 0 {
		t.Fatalf("setup: %d records, want none", len(res[0].Records))
	}
	id := p.Volumes[0].ID
	res := f.verifyVolume(id, true)
	if res.Failed() || f.cat.Header.Volume(id).LastVerified == "" {
		t.Errorf("want a clean, stamped pass; failed %v", res.Failed())
	}
}

// TestRestoreRefusesAVolumeTheCatalogNeverWrote: a catalog that knew nothing of a
// cartridge restored none of its files and exited 0.
func TestRestoreRefusesAVolumeTheCatalogNeverWrote(t *testing.T) {
	f := newFixture(t, 1<<20, plan.Layout{TarBelow: -1})
	f.write(map[string]int{"a.bin": 600 << 10, "b.bin": 600 << 10})
	p := planTwoVolumes(t, f, 700<<10)
	f.writeAll(p)
	v0, v1 := p.Volumes[0].ID, p.Volumes[1].ID

	stale := catalog.New()
	stale.Header.Archive = f.cat.Header.Archive
	for _, r := range f.cat.OnVolume(v0) {
		c := *r
		stale.Add(&c)
	}
	stale.Header.Volumes = []catalog.VolumeInfo{*f.cat.Header.Volume(v0)}

	vol, done := f.mount(v1)
	defer done()
	if _, err := Restore(context.Background(), vol, stale, p.Generation, t.TempDir(), true); err == nil {
		t.Errorf("restore accepted %s, which this catalog never wrote", v1)
	}
}

// TestVerifyRefusesAHeaderNamingNoArchive: a volume header naming no archive, alone
// on the cartridge, was taken for ours, and verify marked our records lost.
func TestVerifyRefusesAHeaderNamingNoArchive(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: -1})
	f.write(map[string]int{"a.bin": 4096})
	p := f.plan()
	f.writeAll(p)

	other := filepath.Join(f.shelf, "other")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	header := `{"magic":"kura-volume","format":1,"volume":"` + p.Volumes[0].ID + `"}`
	if err := os.WriteFile(filepath.Join(other, headerObject), []byte(header), 0o644); err != nil {
		t.Fatal(err)
	}
	vol, done := f.mount("other")
	defer done()
	if _, err := Verify(context.Background(), vol, f.cat, true); err == nil {
		t.Error("a cartridge whose headers name no archive was taken for ours")
	}
	for _, r := range f.cat.Records {
		if r.IsLost() {
			t.Errorf("%s was marked lost against a cartridge that is not ours", r.Path)
		}
	}
}

// TestAMediaMarkerComesOffWhenTheObjectReadsClean: nothing took a marker off, so a
// record a second drive read back intact stayed lost (DESIGN §5.1).
func TestAMediaMarkerComesOffWhenTheObjectReadsClean(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: -1})
	f.write(map[string]int{"a.bin": 64 << 10})
	p := f.plan()
	f.writeAll(p)
	id := p.Volumes[0].ID
	rec, _ := f.cat.Lookup(filepath.Join(f.src, "a.bin"))
	path := filepath.Join(f.shelf, id, filepath.FromSlash(rec.ReadFrom()))

	flipByte(t, path, 10)
	f.verifyVolume(id, true)
	if !rec.IsLost() {
		t.Fatal("setup: the damaged object was not marked lost")
	}
	flipByte(t, path, 10) // back to the bytes written
	res := f.verifyVolume(id, true)
	if rec.IsLost() || len(res.Recovered) != 1 {
		t.Errorf("a clean read left the marker on: lost %v, recovered %v", rec.IsLost(), res.Recovered)
	}
}

type getCounter struct {
	volume.Volume
	gets map[string]int
}

func (c *getCounter) Get(ctx context.Context, name string) (io.ReadCloser, error) {
	c.gets[name]++
	return c.Volume.Get(ctx, name)
}

// TestASharedObjectIsReadOnce: each record of a copied or moved file read the
// object it shares again, in every scrub and every restore.
func TestASharedObjectIsReadOnce(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: -1})
	f.write(map[string]int{"a.bin": 64 << 10})
	f.writeAll(f.plan())
	f.write(map[string]int{"b.bin": 64 << 10}) // a name of the same length gets the same bytes
	p2 := f.plan()
	if len(p2.Reused) != 1 {
		t.Fatalf("setup: the copy was not matched, %d reused", len(p2.Reused))
	}
	f.cat.AddNew(p2.Reused...)
	id := f.cat.OnVolume("V001")[0].Volume

	for _, op := range []struct {
		name string
		run  func(volume.Volume) error
	}{
		{"verify", func(v volume.Volume) error { _, err := Verify(context.Background(), v, f.cat, false); return err }},
		{"restore", func(v volume.Volume) error {
			_, err := Restore(context.Background(), v, f.cat, p2.Generation, t.TempDir(), true)
			return err
		}},
	} {
		vol, done := f.mount(id)
		counted := &getCounter{Volume: vol, gets: map[string]int{}}
		if err := op.run(counted); err != nil {
			t.Fatal(err)
		}
		done()
		for name, n := range counted.gets {
			if strings.HasPrefix(name, dataPrefix) && n > 1 {
				t.Errorf("%s read %s %d times", op.name, name, n)
			}
		}
	}
}

func TestACatalogThatLostItsIDTakesTheMediumsWord(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: -1})
	f.write(map[string]int{"a.bin": 4096})
	p := f.plan()
	f.writeAll(p)
	pv := p.Volumes[0]
	f.cat.Header.Archive = ""

	vol, done := f.mount(pv.ID)
	defer done()
	h, damaged, err := identify(context.Background(), vol, f.cat)
	if err != nil || damaged != nil || h.Volume != pv.ID {
		t.Errorf("got header %+v, damage %v, error %v", h, damaged, err)
	}
}

func TestAVolumeHeaderWithoutAnArchiveHeaderIsStillOurs(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: -1})
	f.write(map[string]int{"a.bin": 4096})
	p := f.plan()
	f.writeAll(p)
	pv := p.Volumes[0]
	if err := os.Remove(filepath.Join(f.shelf, pv.ID, archiveObject)); err != nil {
		t.Fatal(err)
	}

	vol, done := f.mount(pv.ID)
	defer done()
	if _, damaged, err := identify(context.Background(), vol, f.cat); err != nil || damaged != nil {
		t.Errorf("got damage %v, error %v", damaged, err)
	}
}

func TestAnArchiveHeaderNamingAnotherArchiveIsForeign(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: -1})
	f.write(map[string]int{"a.bin": 4096})
	p := f.plan()
	f.writeAll(p)
	pv := p.Volumes[0]
	path := filepath.Join(f.shelf, pv.ID, archiveObject)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var ah map[string]any
	if err := json.Unmarshal(raw, &ah); err != nil {
		t.Fatal(err)
	}
	ah["archive"] = "another-archive"
	if raw, err = json.Marshal(ah); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}

	vol, done := f.mount(pv.ID)
	defer done()
	if _, _, err := identify(context.Background(), vol, f.cat); !errors.Is(err, ErrForeign) {
		t.Errorf("a cartridge whose archive header names another archive gave %v", err)
	}
}

func TestASplitFileKeepsItsMarkerWhenOneFragmentReadsClean(t *testing.T) {
	f, p, path := splitFixture(t)
	f.writeAll(p)
	rec, ok := f.cat.Lookup(path)
	if !ok || len(rec.Parts) < 2 {
		t.Fatal("setup: huge.bin was not recorded as a split file")
	}
	rec.MarkLost(catalog.Lost{Gen: p.Generation, Reason: catalog.LostMedia, Detail: "a later fragment did not read back"})

	res := f.verifyVolume(p.Volumes[0].ID, true)
	if rec, _ := f.cat.Lookup(path); !rec.IsLost() || len(res.Recovered) != 0 {
		t.Errorf("one clean fragment cleared the split file's marker: lost=%v, recovered %v", rec.IsLost(), res.Recovered)
	}
}

// TestACatalogWithoutAnIDStillHoldsACartridgeToItsInventory: an empty catalog
// verified a cartridge it never wrote and added it to the inventory.
func TestACatalogWithoutAnIDStillHoldsACartridgeToItsInventory(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: -1})
	f.write(map[string]int{"a.bin": 4096})
	p := f.plan()
	f.writeAll(p)
	empty := catalog.New()

	vol, done := f.mount(p.Volumes[0].ID)
	defer done()
	if _, err := Verify(context.Background(), vol, empty, true); err == nil {
		t.Error("a catalog that wrote nothing verified a cartridge")
	}
	if len(empty.Header.Volumes) != 0 {
		t.Errorf("the refused verify added %+v to the inventory", empty.Header.Volumes)
	}
}
