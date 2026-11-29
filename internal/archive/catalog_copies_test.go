package archive

import (
	"bytes"
	"compress/gzip"
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"kura/internal/catalog"
	"kura/internal/plan"
)

// readableCopies loads the slot's catalog copies off the shelf, where Dir keeps
// an object at its name, and keeps those that read back as this archive's.
func (f *fixture) readableCopies(slot string) map[string]*catalog.Catalog {
	f.t.Helper()
	vol, done := f.mount(slot)
	defer done()
	objs, err := vol.List(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	out := make(map[string]*catalog.Catalog)
	for _, o := range objs {
		if !isGenerationObject(o.Name) {
			continue
		}
		c, err := catalog.Load(filepath.Join(f.shelf, slot, filepath.FromSlash(o.Name)))
		if err == nil && c.Header.Archive == f.cat.Header.Archive {
			out[o.Name] = c
		}
	}
	return out
}

// TestResumeLeavesEnoughReadableCatalogCopies: a resume skipped a zero-filled
// catalog copy because its name was taken, and the volume's own index stayed garbage.
func TestResumeLeavesEnoughReadableCatalogCopies(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: -1})
	f.write(map[string]int{"a.bin": 4096, "b.bin": 8192})
	p := f.plan()
	pv := p.Volumes[0]
	placeWithoutCatalog(t, f, pv, p.Generation)

	zeroFill(t, filepath.Join(f.shelf, pv.ID, filepath.FromSlash(catalogObjectName(p.Generation, 0))))

	f.writeVolume(pv, Options{Generation: p.Generation})
	if copies := f.readableCopies(pv.ID); len(copies) < CatalogCopies {
		t.Errorf("after a resume over a copy that did not survive, the volume holds %d readable catalog copies, want at least %d: the damaged one was trusted by name",
			len(copies), CatalogCopies)
	}
}

// TestARerunAfterProblemsRefreshesTheMediumIndex: a rerun skipped the catalog
// copies by name, so the medium's index never listed the file it then wrote.
func TestARerunAfterProblemsRefreshesTheMediumIndex(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything; the permission failure this test needs cannot be produced")
	}
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: -1})
	f.write(map[string]int{"ok.bin": 4096, "locked.bin": 8192})
	p := f.plan()
	pv := p.Volumes[0]

	locked := filepath.Join(f.src, "locked.bin")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	res := f.writeVolume(pv, Options{Generation: p.Generation})
	if len(res.Problems) != 1 {
		t.Fatalf("expected locked.bin to be reported, got %v", res.Problems)
	}

	if err := os.Chmod(locked, 0o644); err != nil {
		t.Fatal(err)
	}
	res = f.writeVolume(pv, Options{Generation: p.Generation})
	if recordFor(res, locked) == nil {
		t.Fatal("the rerun did not write locked.bin")
	}

	copies := f.readableCopies(pv.ID)
	if len(copies) == 0 {
		t.Fatal("the volume carries no readable catalog copy")
	}
	names := slices.Sorted(maps.Keys(copies))
	newest := names[len(names)-1] // the highest-numbered copy is the one a recovery reads
	if _, ok := copies[newest].Lookup(locked); !ok {
		t.Errorf("the newest catalog copy on the volume (%s) does not list locked.bin, which the volume holds: the copies were skipped by name", newest)
	}
}

// TestACopySupersededByAResumeDoesNotFailVerify: verify judged the copies a
// resume superseded, so a cartridge recovered that way failed every scrub.
func TestACopySupersededByAResumeDoesNotFailVerify(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: -1})
	f.write(map[string]int{"a.bin": 4096, "b.bin": 8192})
	p := f.plan()
	pv := p.Volumes[0]
	placeWithoutCatalog(t, f, pv, p.Generation)
	for n := range CatalogCopies {
		zeroFill(t, filepath.Join(f.shelf, pv.ID, filepath.FromSlash(catalogObjectName(p.Generation, n))))
	}

	f.writeVolume(pv, Options{Generation: p.Generation})
	res := f.verifyVolume(pv.ID, true)
	if res.Failed() {
		t.Errorf("a volume recovered from a crash fails verify over the copies its resume superseded: %v %v",
			res.Findings, res.Metadata)
	}
	if len(res.Superseded) != CatalogCopies {
		t.Errorf("the superseded copies should be listed, got %v", res.Superseded)
	}
	if f.cat.Header.Volume(pv.ID).LastVerified == "" {
		t.Error("a clean scrub of the recovered volume did not stamp LastVerified")
	}
}

// TestADamagedCurrentCopyIsReportedAndMarksNothingLost: verify skipped the
// catalog copies, so the volume's own index was never read back.
func TestADamagedCurrentCopyIsReportedAndMarksNothingLost(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: -1})
	f.write(map[string]int{"a.bin": 4096})
	p := f.plan()
	f.writeAll(p)
	pv := p.Volumes[0]
	zeroFill(t, filepath.Join(f.shelf, pv.ID, filepath.FromSlash(catalogObjectName(p.Generation, CatalogCopies-1))))

	res := f.verifyVolume(pv.ID, true)
	if len(res.Metadata) != 1 || !res.Failed() {
		t.Errorf("one damaged copy of the current index should be one metadata finding, got %v (failed=%v)",
			res.Metadata, res.Failed())
	}
	if len(res.Findings) != 0 {
		t.Errorf("damage to the index was reported as damage to files: %v", res.Findings)
	}
	for _, rec := range f.cat.Records {
		if rec.IsLost() {
			t.Errorf("%s was marked lost over a damaged catalog copy", rec.Path)
		}
	}
}

// TestTheVolumesOwnCatalogNamesTheCycleThatWroteIt: the timeline was recorded
// after Write returned, so no copy on the medium named the generation it belonged to.
func TestTheVolumesOwnCatalogNamesTheCycleThatWroteIt(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: -1})
	f.write(map[string]int{"a.bin": 8192})
	p := f.plan()
	pv := p.Volumes[0]
	f.writeVolume(pv, Options{Generation: p.Generation, Plan: "plan-1"})

	cat, err := catalog.Load(filepath.Join(f.shelf, pv.ID, filepath.FromSlash(catalogObjectName(p.Generation, 0))))
	if err != nil {
		t.Fatal(err)
	}
	tl := cat.Header.Timeline
	if len(tl) != 1 || tl[0].Gen != p.Generation || tl[0].Plan != "plan-1" || len(tl[0].Volumes) != 1 || tl[0].Volumes[0] != pv.ID {
		t.Errorf("the medium's own catalog has timeline %+v, want generation %d by plan-1 on %s", tl, p.Generation, pv.ID)
	}
}

func TestEveryWayACatalogCopyCanBeDamagedIsReported(t *testing.T) {
	gz := func(s string) []byte {
		var b bytes.Buffer
		w := gzip.NewWriter(&b)
		w.Write([]byte(s))
		w.Close()
		return b.Bytes()
	}
	header := `{"archive":"ours","generation":1}` + "\n"
	full := gz(header + strings.Repeat(`{"path":"/srv/a.bin","size":1}`+"\n", 50000)) // past the scanner's first fill, so a header-only read misses the cut
	for _, tc := range []struct {
		name string
		copy []byte // nil for no object at all
		want string // "" for a copy that reads back
	}{
		{"a copy that reads back", full, ""},
		{"a blank line before the header", gz("\n" + header), ""},
		{"no copy under the name", nil, "no such file or directory"},
		{"a header that is not JSON", gz("not json\n"), "no readable header"},
		{"a header naming another archive", gz(`{"archive":"theirs"}` + "\n"), "names archive theirs"},
		{"a stream cut short", full[:len(full)/2], "reading the volume's own index"},
		{"nothing in it", gz(""), "is empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newFixture(t, 1<<20, plan.Layout{})
			vol, done := f.mount("V001")
			defer done()
			name := catalogObjectName(1, 0)
			if tc.copy != nil {
				if err := vol.Put(ctx, name, int64(len(tc.copy)), bytes.NewReader(tc.copy)); err != nil {
					t.Fatal(err)
				}
			}
			r := &VerifyResult{}
			r.checkCatalogCopy(ctx, vol, name, "ours")
			switch {
			case tc.want == "" && (len(r.Metadata) != 0 || r.Checked != 1):
				t.Errorf("a sound copy was not counted clean: %v", r.Metadata)
			case tc.want != "" && (len(r.Metadata) != 1 || !strings.Contains(r.Metadata[0].Err.Error(), tc.want)):
				t.Errorf("got %v, want one finding naming %q", r.Metadata, tc.want)
			}
		})
	}
}

func TestCatalogCopiesStopWhereTheirNamesRunOut(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: -1})
	f.write(map[string]int{"a.bin": 4096})
	p := f.plan()
	pv := p.Volumes[0]
	for range maxCatalogCopies / catalogCopyBlock {
		f.writeVolume(pv, Options{Generation: p.Generation})
	}

	vol, done := f.mount(pv.ID)
	defer done()
	if _, err := Write(context.Background(), vol, pv, f.cat, Options{Archive: f.cat.Header.Archive, Generation: p.Generation}); err == nil || !strings.Contains(err.Error(), "as many as the name can number") {
		t.Errorf("one write past the last block got %v", err)
	}
}
