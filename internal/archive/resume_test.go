package archive

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kura/internal/catalog"
	"kura/internal/plan"
	"kura/internal/scan"
)

// rewriteInPlace keeps the length; keepMtime leaves ctime the only trace (DESIGN §6).
func rewriteInPlace(t *testing.T, path string, keepMtime bool) {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := range b {
		b[i] = ^b[i]
	}
	if err := os.WriteFile(path, b, st.Mode().Perm()); err != nil {
		t.Fatal(err)
	}
	mtime := st.ModTime()
	if !keepMtime {
		mtime = mtime.Add(2 * time.Second)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

// zeroFill is what a power cut can leave: an object at full size whose bytes
// never reached the medium.
func zeroFill(t *testing.T, path string) {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, st.Size()), 0o644); err != nil {
		t.Fatal(err)
	}
}

func flipByte(t *testing.T, path string, at int) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	b[at] ^= 0xFF
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func fileDigest(t *testing.T, path string) string {
	t.Helper()
	d, err := scan.FullHash(path)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func objectPath(f *fixture, slot string, rec *catalog.Record) string {
	return filepath.Join(f.shelf, slot, filepath.FromSlash(rec.ReadFrom()))
}

// placeWithoutCatalog stands in for a run killed before its catalog was saved.
func placeWithoutCatalog(t *testing.T, f *fixture, pv *plan.Volume, gen int) *Result {
	t.Helper()
	killed := *f
	killed.cat = catalog.New()
	killed.cat.Header.Archive = f.cat.Header.Archive
	return killed.writeVolume(pv, Options{Generation: gen})
}

func recordFor(res *Result, path string) *catalog.Record {
	for _, r := range res.Records {
		if r.Path == path {
			return r
		}
	}
	return nil
}

func reportedAsProblem(res *Result, path string) bool {
	for _, p := range res.Problems {
		if p.Path == path {
			return true
		}
	}
	return false
}

// TestResumeDoesNotAdoptASourceEditedSinceThePlan: a crash resume recorded the
// old bytes' digest under the edited file's stat data, so the edit was never backed up.
func TestResumeDoesNotAdoptASourceEditedSinceThePlan(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: 1 << 16})
	f.write(map[string]int{"big.bin": 1 << 20, "docs/a.md": 900, "docs/b.md": 950})
	p := f.plan()
	pv := p.Volumes[0]
	placeWithoutCatalog(t, f, pv, p.Generation)

	// an object of its own and a container member
	edited := []string{filepath.Join(f.src, "big.bin"), filepath.Join(f.src, "docs/a.md")}
	for _, path := range edited {
		rewriteInPlace(t, path, false)
	}

	res := f.writeVolume(pv, Options{Generation: p.Generation})
	for _, path := range edited {
		rec := recordFor(res, path)
		switch {
		case rec == nil && !reportedAsProblem(res, path):
			t.Errorf("%s was neither recorded nor reported", path)
		case rec != nil && rec.FullHash != fileDigest(t, path):
			t.Errorf("%s was recorded with the digest of the object already on the medium rather than of the file it claims to describe; "+
				"the next cycle will call it unchanged and the edit is never backed up", path)
		}
	}
}

// TestResumeDoesNotAdoptAnObjectThatDidNotSurviveTheCrash: a crash resume
// recorded the digest of a zero-filled object, so verify could never disagree.
func TestResumeDoesNotAdoptAnObjectThatDidNotSurviveTheCrash(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: 1 << 16})
	f.write(map[string]int{"big.bin": 1 << 20, "docs/a.md": 900, "docs/b.md": 950})
	p := f.plan()
	pv := p.Volumes[0]
	placed := placeWithoutCatalog(t, f, pv, p.Generation)

	var damaged []string
	for _, rec := range placed.Records {
		damaged = append(damaged, rec.Path)
		zeroFill(t, objectPath(f, pv.ID, rec))
	}

	res := f.writeVolume(pv, Options{Generation: p.Generation})
	for _, path := range damaged {
		rec := recordFor(res, path)
		switch {
		case rec == nil && !reportedAsProblem(res, path):
			t.Errorf("%s was neither recorded nor reported", path)
		case rec != nil && rec.FullHash != fileDigest(t, path):
			t.Errorf("%s was recorded from a zero-filled object: verify will check the object against a digest of the damage and call it clean", path)
		}
	}

	dest, _ := f.restoreAll(p, p.Generation)
	root := filepath.Join(dest, strings.TrimPrefix(f.src, "/"))
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		got, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		want, err := os.ReadFile(filepath.Join(f.src, rel))
		if err != nil {
			return err
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s was restored with bytes that are not the source's", rel)
		}
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

// TestARerunOfAFinishedVolumeCountsItOnce: a rerun counted every object the
// generation had committed again, so the inventory claimed twice what the cartridge holds.
func TestARerunOfAFinishedVolumeCountsItOnce(t *testing.T) {
	f := newFixture(t, 8<<20, plan.Layout{TarBelow: 1 << 16})
	f.write(map[string]int{"a.bin": 300 << 10, "b.bin": 300 << 10, "docs/x.md": 900, "docs/y.md": 900})
	p := f.plan()
	f.writeAll(p)
	pv := p.Volumes[0]
	first := *f.cat.Header.Volume(pv.ID)

	f.writeVolume(pv, Options{Generation: p.Generation})
	if got := *f.cat.Header.Volume(pv.ID); got.Objects != first.Objects || got.Bytes != first.Bytes {
		t.Errorf("after the rerun the inventory says %d objects / %d B; the write left %d / %d",
			got.Objects, got.Bytes, first.Objects, first.Bytes)
	}
}

// TestATruncatedObjectFromACrashIsOneFilesProblem: one object shorter than the
// plan failed every crash resume of its volume, so the cartridge could never be finished.
func TestATruncatedObjectFromACrashIsOneFilesProblem(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: -1})
	f.write(map[string]int{"a.bin": 8192, "b.bin": 4096})
	p := f.plan()
	pv := p.Volumes[0]
	placed := placeWithoutCatalog(t, f, pv, p.Generation)
	a, b := filepath.Join(f.src, "a.bin"), filepath.Join(f.src, "b.bin")
	if err := os.Truncate(objectPath(f, pv.ID, recordFor(placed, a)), 0); err != nil {
		t.Fatal(err)
	}

	res := f.writeVolume(pv, Options{Generation: p.Generation})
	if !reportedAsProblem(res, a) || recordFor(res, a) != nil {
		t.Error("a.bin should be reported and left unrecorded")
	}
	if recordFor(res, b) == nil {
		t.Error("b.bin, intact on the medium, was not recorded")
	}
}

// TestATornContainerFromACrashCostsOnlyItsMembers: a container cut short by a
// crash failed every resume with "unexpected EOF".
func TestATornContainerFromACrashCostsOnlyItsMembers(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: 1 << 16})
	f.write(map[string]int{"docs/a.md": 20000, "docs/b.md": 30000, "big.bin": 1 << 17})
	p := f.plan()
	pv := p.Volumes[0]
	placed := placeWithoutCatalog(t, f, pv, p.Generation)
	var container string
	for _, r := range placed.Records {
		if r.Inside() {
			container = objectPath(f, pv.ID, r)
		}
	}
	st, err := os.Stat(container)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(container, st.Size()/2); err != nil {
		t.Fatal(err)
	}

	res := f.writeVolume(pv, Options{Generation: p.Generation})
	for _, m := range []string{"docs/a.md", "docs/b.md"} {
		if path := filepath.Join(f.src, m); !reportedAsProblem(res, path) || recordFor(res, path) != nil {
			t.Errorf("%s, inside the torn container, should be reported and left unrecorded", m)
		}
	}
	if recordFor(res, filepath.Join(f.src, "big.bin")) == nil {
		t.Error("big.bin, outside the container, was not recorded")
	}
}

// TestARerunOfAWrittenVolumeRecordsEachFileOnce: a rerun recorded every file again,
// so one damaged object came back as two findings and two lost records.
func TestARerunOfAWrittenVolumeRecordsEachFileOnce(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a file whatever its mode")
	}
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: -1})
	f.write(map[string]int{"ok.bin": 4096, "locked.bin": 8192})
	p := f.plan()
	pv := p.Volumes[0]
	locked, ok := filepath.Join(f.src, "locked.bin"), filepath.Join(f.src, "ok.bin")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	f.writeAll(p)
	if err := os.Chmod(locked, 0o644); err != nil {
		t.Fatal(err)
	}
	f.writeAll(p)

	n := 0
	for _, v := range f.cat.Versions(ok) {
		if v.Gen == p.Generation {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("ok.bin has %d records at generation %d", n, p.Generation)
	}

	rec, _ := f.cat.Lookup(ok)
	flipByte(t, objectPath(f, pv.ID, rec), 1)
	res := f.verifyVolume(pv.ID, true)
	findings, lost := 0, 0
	for _, x := range res.Findings {
		if x.Path == ok {
			findings++
		}
	}
	for _, r := range f.cat.OnVolume(pv.ID) {
		if r.IsLost() {
			lost++
		}
	}
	if findings != 1 || lost != 1 {
		t.Errorf("one damaged object gave %d findings and %d lost records", findings, lost)
	}
}

// TestATornContainerIsCountedOnceAcrossReruns: a zero-filled container no record
// claims was counted again by every rerun, 2, 3 and 4 objects for a cartridge holding 2.
func TestATornContainerIsCountedOnceAcrossReruns(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: 1 << 16})
	f.write(map[string]int{"docs/a.md": 20000, "docs/b.md": 30000, "big.bin": 1 << 17})
	p := f.plan()
	pv := p.Volumes[0]
	placed := placeWithoutCatalog(t, f, pv, p.Generation)
	member := recordFor(placed, filepath.Join(f.src, "docs/a.md"))
	zeroFill(t, filepath.Join(f.shelf, pv.ID, filepath.FromSlash(member.Container)))

	vol, done := f.mount(pv.ID)
	objs, err := vol.List(context.Background())
	done()
	if err != nil {
		t.Fatal(err)
	}
	var want catalog.VolumeInfo
	for _, o := range objs {
		if strings.HasPrefix(o.Name, dataPrefix) || strings.HasPrefix(o.Name, containerPrefix) {
			want.Objects++
			want.Bytes += o.Size
		}
	}
	for run := 1; run <= 3; run++ {
		f.writeVolume(pv, Options{Generation: p.Generation})
		if got := f.cat.Header.Volume(pv.ID); got.Objects != want.Objects || got.Bytes != want.Bytes {
			t.Errorf("after run %d the inventory says %d objects / %d B; the cartridge holds %d / %d",
				run, got.Objects, got.Bytes, want.Objects, want.Bytes)
		}
	}
}
