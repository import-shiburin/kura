package archive

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"kura/internal/catalog"
	"kura/internal/plan"
	"kura/internal/scan"
	"kura/internal/volume"
)

func splitFixture(t *testing.T) (*fixture, *plan.Plan, string) {
	t.Helper()
	f := newFixture(t, 1<<20, plan.Layout{TarBelow: -1})
	f.write(map[string]int{"huge.bin": (2 << 20) + 12345})
	p := f.plan(func(o *plan.PackOptions) {
		o.AllowSplit = true
		o.SplitMin = 1
	})
	if len(p.Volumes) < 3 {
		t.Fatalf("expected the file to span at least 3 volumes, got %d", len(p.Volumes))
	}
	return f, p, filepath.Join(f.src, "huge.bin")
}

// TestASplitFileIsNotAssembledFromTwoVersions: a file rewritten between its
// cartridges restored OK as a splice of two versions, every per-part digest agreeing.
func TestASplitFileIsNotAssembledFromTwoVersions(t *testing.T) {
	f, p, path := splitFixture(t)
	ctx := context.Background()
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	f.writeVolume(p.Volumes[0], Options{Generation: p.Generation})

	rewriteInPlace(t, path, true)
	current, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	for _, pv := range p.Volumes[1:] {
		vol, done := f.mount(pv.ID)
		_, err := Write(ctx, vol, pv, f.cat, Options{Archive: f.cat.Header.Archive, Generation: p.Generation})
		done()
		if err != nil {
			t.Logf("%s refused: %v", pv.ID, err) // one right answer; the restore below settles the other
		}
	}

	dest, results := f.restoreAll(p, p.Generation)
	restored := filepath.Join(dest, strings.TrimPrefix(f.src, "/"), "huge.bin")
	got, err := os.ReadFile(restored)
	if err != nil {
		for _, r := range results { // not produced is fine, as long as some mount said so
			if !r.OK() || len(r.Incomplete) > 0 {
				return
			}
		}
		t.Fatalf("huge.bin was not restored and no volume reported it")
	}
	if !bytes.Equal(got, original) && !bytes.Equal(got, current) {
		t.Fatalf("huge.bin was restored as a file that is neither the version planned nor the version on disk: fragments of two versions were stitched together and every per-part digest agreed")
	}
}

// TestASplitRecordCarriesWhatChangeDetectionNeeds: a fragment's record had no
// ctime, inode or mode, so the largest files fell back to mtime alone.
func TestASplitRecordCarriesWhatChangeDetectionNeeds(t *testing.T) {
	f, p, path := splitFixture(t)
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	f.writeAll(p)

	rec, ok := f.cat.Lookup(path)
	if !ok {
		t.Fatal("huge.bin was not recorded")
	}
	if rec.CTime == 0 {
		t.Error("the split record has no ctime, so a rewrite behind a restored mtime can never make it suspect")
	}
	if rec.Inode == 0 {
		t.Error("the split record has no inode")
	}
	if rec.Mode == 0 {
		t.Error("the split record has no mode, so a restore cannot reproduce the file's permissions")
	}
}

// TestASplitFileRewrittenBehindItsMtimeIsCaught: a split file edited in place with
// its mtime put back was settled as unchanged, and the edit never backed up.
func TestASplitFileRewrittenBehindItsMtimeIsCaught(t *testing.T) {
	f, p, path := splitFixture(t)
	f.writeAll(p)

	rewriteInPlace(t, path, true)

	files, _, err := scan.Walk([]scan.Root{{Scan: f.src}}, scan.NewExcluder(nil), func(string, error) {})
	if err != nil {
		t.Fatal(err)
	}
	d := scan.Diff(files, f.cat, scan.Options{}, func(string, error) {})
	if d.UnchangedFiles != 0 || len(d.Modified) != 1 {
		t.Errorf("a split file rewritten behind a restored mtime was settled as unchanged (unchanged=%d modified=%d): "+
			"its record carries no ctime, so the check DESIGN §6 exists for never runs", d.UnchangedFiles, len(d.Modified))
	}
}

// TestAFragmentThatCannotBePlacedCostsOnlyItsFile: any error placing a fragment
// failed the volume, leaving everything already placed unindexed.
func TestAFragmentThatCannotBePlacedCostsOnlyItsFile(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		failsVol bool
	}{
		{"a source that changed under the read", errors.New("volume: declared 983040 bytes, reader yielded 4096"), false},
		{"a full medium", fmt.Errorf("%w: no room", volume.ErrVolumeFull), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, p, path := splitFixture(t)
			pv := p.Volumes[0]
			vol, done := f.mount(pv.ID)
			defer done()
			isFragment := func(name string) bool { return strings.Contains(name, ".part") }
			res, err := Write(context.Background(), failingPuts{vol, isFragment, tc.err}, pv, f.cat,
				Options{Archive: f.cat.Header.Archive, Generation: p.Generation})
			switch {
			case tc.failsVol && !errors.Is(err, volume.ErrVolumeFull):
				t.Errorf("a full medium did not end the volume: %v", err)
			case !tc.failsVol && err != nil:
				t.Errorf("one file's fragment failed the volume: %v", err)
			case !tc.failsVol && !reportedAsProblem(res, path):
				t.Error("the fragment's failure was not reported")
			}
		})
	}
}

// TestARerunOfOneVolumeLeavesACompletedSplitFileAlone: a rerun of one volume
// opened a fresh partial beside the finished file and called the file incomplete.
func TestARerunOfOneVolumeLeavesACompletedSplitFileAlone(t *testing.T) {
	f, p, _ := splitFixture(t)
	f.writeAll(p)
	dest, _ := f.restoreAll(p, p.Generation)

	res := f.restoreVolume(p.Volumes[0].ID, p.Generation, dest)
	target := filepath.Join(dest, strings.TrimPrefix(f.src, "/"), "huge.bin")
	if _, err := os.Stat(plan.FitName(target, PartialSuffix)); err == nil {
		t.Errorf("the rerun made a %s beside the finished file", PartialSuffix)
	}
	if len(res.Incomplete) > 0 {
		t.Errorf("the rerun called the finished file incomplete: %v", res.Incomplete)
	}
	compareTrees(t, f.src, dest)
}

func TestACrashResumedFragmentIsRecordedWhenItMatchesTheSource(t *testing.T) {
	f, p, path := splitFixture(t)
	pv := p.Volumes[0]
	placed := recordFor(placeWithoutCatalog(t, f, pv, p.Generation), path)

	res := f.writeVolume(pv, Options{Generation: p.Generation})
	rec := recordFor(res, path)
	if rec == nil || len(rec.Parts) != 1 || rec.Parts[0].Hash != placed.Parts[0].Hash {
		t.Fatalf("the surviving fragment was not recorded with its digest: %+v, problems %v", rec, res.Problems)
	}
	if res.Resumed != 1 {
		t.Errorf("resumed %d objects, want the one fragment", res.Resumed)
	}
}

func TestACrashResumedFragmentThatDoesNotMatchIsLeftToTheNextCycle(t *testing.T) {
	f, p, path := splitFixture(t)
	pv := p.Volumes[0]
	placed := recordFor(placeWithoutCatalog(t, f, pv, p.Generation), path)
	zeroFill(t, filepath.Join(f.shelf, pv.ID, filepath.FromSlash(placed.Parts[0].Object)))

	res := f.writeVolume(pv, Options{Generation: p.Generation})
	if recordFor(res, path) != nil || !reportedAsProblem(res, path) {
		t.Fatalf("a zero-filled fragment was not reported and left out: problems %v", res.Problems)
	}
	next := f.plan(func(o *plan.PackOptions) {
		o.AllowSplit = true
		o.SplitMin = 1
	})
	for _, v := range next.Volumes {
		for _, e := range v.Entries {
			if e.Path == path {
				return
			}
		}
	}
	t.Error("the next plan does not write the file whose fragment was refused")
}

func TestAFragmentWhoseFileChangedSizeSincePlanningIsReported(t *testing.T) {
	f, p, path := splitFixture(t)
	fh, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fh.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	fh.Close()

	pv := p.Volumes[0]
	res := f.writeVolume(pv, Options{Generation: p.Generation})
	if recordFor(res, path) != nil || len(res.Problems) != 1 || !strings.Contains(res.Problems[0].Err.Error(), "changed since planning") {
		t.Fatalf("a fragment of a file that grew was not refused as changed: problems %v", res.Problems)
	}
}

// TestEveryFragmentIsHeldToTheFirstOnesVersion leaves ctime to
// TestASplitFileIsNotAssembledFromTwoVersions.
func TestEveryFragmentIsHeldToTheFirstOnesVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "huge.bin")
	if err := os.WriteFile(path, make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	st := info.Sys().(*syscall.Stat_t)
	for _, tc := range []struct {
		name string
		edit func(*catalog.Record)
		info os.FileInfo
		want string
	}{
		{"the same file", func(*catalog.Record) {}, info, ""},
		{"another size", func(r *catalog.Record) { r.Size++ }, info, "(size was"},
		{"another mtime", func(r *catalog.Record) { r.ModTime-- }, info, "(mtime was"},
		{"another inode", func(r *catalog.Record) { r.Inode++ }, info, "(inode was"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := &catalog.Record{Path: path, Size: info.Size(), ModTime: info.ModTime().Unix(),
				CTime: st.Ctim.Nano(), Inode: st.Ino, Parts: []catalog.Part{{Volume: "V001"}}}
			tc.edit(first)
			w := &writer{cat: catalog.New(), opt: Options{Generation: 1}, res: &Result{Records: []*catalog.Record{first}}}
			err := w.sameVersion(plan.Entry{Path: path}, tc.info)
			switch {
			case tc.want == "" && err != nil:
				t.Errorf("refused: %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Errorf("got %v, want a refusal naming %q", err, tc.want)
			}
		})
	}
}

func TestAnEarlierGenerationsFragmentOnTheCartridgeStopsTheVolume(t *testing.T) {
	f, p, path := splitFixture(t)
	f.writeAll(p)
	rewriteInPlace(t, path, false)
	next := f.plan(func(o *plan.PackOptions) {
		o.AllowSplit = true
		o.SplitMin = 1
	}) // the fixture passes no Taken, so this reuses V001
	pv := next.Volumes[0]
	if pv.ID != p.Volumes[0].ID {
		t.Fatalf("setup: generation %d starts on %s, not on %s", next.Generation, pv.ID, p.Volumes[0].ID)
	}

	ctx := context.Background()
	vol, done := f.mount(pv.ID)
	defer done()
	before, err := vol.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Write(ctx, vol, pv, f.cat, Options{Archive: f.cat.Header.Archive, Generation: next.Generation}); err == nil {
		t.Fatal("a cartridge holding the earlier generation's pieces of the file was accepted for the new version")
	}
	after, err := vol.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Errorf("the refused volume went from %d objects to %d", len(before), len(after))
	}
}
