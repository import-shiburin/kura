package archive

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"kura/internal/plan"
)

// TestAModifiedPathNeverResumesFromAnOlderVersion: a file modified since the
// generation that wrote its object to this volume ID took the resume path, and
// generation 2 recorded generation 1's bytes.
func TestAModifiedPathNeverResumesFromAnOlderVersion(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: -1})
	f.write(map[string]int{"big.bin": 1 << 20, "other.bin": 4096})
	g1 := f.plan()
	ctx := context.Background()

	vol, done := f.mount("drive")
	if _, err := Write(ctx, vol, g1.Volumes[0], f.cat, Options{
		Archive: f.cat.Header.Archive, Generation: g1.Generation,
	}); err != nil {
		t.Fatal(err)
	}
	done()

	path := filepath.Join(f.src, "big.bin")
	rewriteInPlace(t, path, false)
	g2 := f.plan()
	if g2.Volumes[0].ID != g1.Volumes[0].ID {
		t.Fatalf("this test needs generation 2 to reuse generation 1's volume ID, got %s then %s",
			g1.Volumes[0].ID, g2.Volumes[0].ID)
	}
	if len(g2.Volumes[0].Entries) != 1 || g2.Volumes[0].Entries[0].Path != path {
		t.Fatalf("generation 2 should write exactly the modified file, got %+v", g2.Volumes[0].Entries)
	}

	vol, done = f.mount("drive")
	_, err := Write(ctx, vol, g2.Volumes[0], f.cat, Options{
		Archive: f.cat.Header.Archive, Generation: g2.Generation,
	})
	done()
	if err != nil {
		return // refusing the cartridge is one right answer
	}
	rec, ok := f.cat.Lookup(path)
	if !ok || rec.Gen != g2.Generation {
		t.Fatalf("big.bin is not recorded at generation %d", g2.Generation)
	}
	if want := fileDigest(t, path); rec.FullHash != want {
		t.Errorf("generation %d records big.bin with the digest of generation 1's bytes: the object under its name was resumed instead of written, and the edit is never backed up",
			g2.Generation)
	}
}

// TestABlankCartridgeIsNotStampedWithAnIDTheCatalogAlreadyLists: a blank took an
// ID already in service, and verify of either cartridge marked the other's files lost.
func TestABlankCartridgeIsNotStampedWithAnIDTheCatalogAlreadyLists(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: -1})
	f.write(map[string]int{"one.bin": 4096})
	g1 := f.plan()
	f.writeAll(g1)

	f.write(map[string]int{"two-more.bin": 8192})
	g2 := f.plan()
	id := g2.Volumes[0].ID
	if id != g1.Volumes[0].ID {
		t.Fatalf("this test needs generation 2 to reuse generation 1's volume ID, got %s then %s", g1.Volumes[0].ID, id)
	}
	listed := false
	for _, v := range f.cat.Header.Volumes {
		listed = listed || v.ID == id
	}
	if !listed {
		t.Fatalf("the catalog should already list %s as written", id)
	}

	vol, done := f.mount("a-blank-cartridge")
	defer done()
	_, err := Write(context.Background(), vol, g2.Volumes[0], f.cat, Options{
		Archive: f.cat.Header.Archive, Generation: g2.Generation,
	})
	if err == nil {
		t.Fatalf("a blank cartridge was stamped as %s while the catalog already lists %s as written; two cartridges now answer to one ID", id, id)
	}
}

// TestAnEarlierGenerationsNameStopsTheVolumeBeforeAnythingLands: the refusal came
// part way through the entries, leaving the objects placed ahead of it unindexed.
func TestAnEarlierGenerationsNameStopsTheVolumeBeforeAnythingLands(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: -1})
	f.write(map[string]int{"m-big.bin": 1 << 20})
	g1 := f.plan()
	ctx := context.Background()
	vol, done := f.mount("drive")
	if _, err := Write(ctx, vol, g1.Volumes[0], f.cat, Options{Archive: f.cat.Header.Archive, Generation: g1.Generation}); err != nil {
		t.Fatal(err)
	}
	done()

	rewriteInPlace(t, filepath.Join(f.src, "m-big.bin"), false)
	f.write(map[string]int{"a-new.bin": 4096})
	g2 := f.plan()
	if g2.Volumes[0].ID != g1.Volumes[0].ID {
		t.Fatalf("generation 2 was planned onto %s, not %s", g2.Volumes[0].ID, g1.Volumes[0].ID)
	}
	vol, done = f.mount("drive")
	_, err := Write(ctx, vol, g2.Volumes[0], f.cat, Options{Archive: f.cat.Header.Archive, Generation: g2.Generation})
	objs, lerr := vol.List(ctx)
	done()
	if err == nil {
		t.Fatal("a cartridge holding generation 1's m-big.bin took generation 2's")
	}
	if lerr != nil {
		t.Fatal(lerr)
	}
	for _, o := range objs {
		if strings.Contains(o.Name, "a-new.bin") {
			t.Errorf("%s was placed before the refusal, and nothing indexes it", o.Name)
		}
	}
}
