package archive

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kura/internal/plan"
)

// TestRestoreNeverWritesOutsideTheDestination: a record whose path starts with
// ../ was written above -into.
func TestRestoreNeverWritesOutsideTheDestination(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: 1 << 16})
	f.write(map[string]int{"big.bin": 1 << 20, "small.txt": 900})
	p := f.plan()
	f.writeAll(p)

	big, ok := f.cat.Lookup(filepath.Join(f.src, "big.bin"))
	if !ok {
		t.Fatal("big.bin was not recorded")
	}
	small, ok := f.cat.Lookup(filepath.Join(f.src, "small.txt"))
	if !ok {
		t.Fatal("small.txt was not recorded")
	}
	// honest bytes under escaping paths: an object of its own and a container member
	escapedObject := *big
	escapedObject.Path = "/../../escaped-object.bin"
	escapedMember := *small
	escapedMember.Path = "/../../escaped-member.txt"
	f.cat.Add(&escapedObject, &escapedMember)

	base := t.TempDir()
	dest := filepath.Join(base, "deep", "inner")
	res := f.restoreVolume(p.Volumes[0].ID, p.Generation, dest)

	err := filepath.WalkDir(base, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if !strings.HasPrefix(path, dest+string(filepath.Separator)) {
			t.Errorf("restore wrote %s outside the destination", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	refused := map[string]bool{}
	for _, fnd := range res.Failed {
		refused[fnd.Path] = true
	}
	for _, evil := range []string{escapedObject.Path, escapedMember.Path} {
		if !refused[evil] {
			t.Errorf("%s was not reported as refused; a restore that cannot produce a record must say so", evil)
		}
	}
	for _, rel := range []string{"big.bin", "small.txt"} {
		if _, err := os.Stat(filepath.Join(dest, strings.TrimPrefix(f.src, "/"), rel)); err != nil {
			t.Errorf("%s was not restored: %v", rel, err)
		}
	}
}

func filesUnder(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			out = append(out, p)
		}
		return nil
	})
	return out
}

// TestRestoreDoesNotFollowASymlinkOutOfTheDestination: a symlinked directory in
// -into took every file under it elsewhere, and the restore called them produced.
func TestRestoreDoesNotFollowASymlinkOutOfTheDestination(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: 1 << 16})
	f.write(map[string]int{"big.bin": 1 << 20, "small.txt": 900})
	p := f.plan()
	f.writeAll(p)

	base := t.TempDir()
	dest, outside := filepath.Join(base, "dest"), filepath.Join(base, "outside")
	for _, d := range []string{dest, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	first := strings.SplitN(strings.TrimPrefix(f.src, "/"), "/", 2)[0]
	if err := os.Symlink(outside, filepath.Join(dest, first)); err != nil {
		t.Fatal(err)
	}
	res := f.restoreVolume(p.Volumes[0].ID, p.Generation, dest)
	if got := filesUnder(t, outside); len(got) > 0 {
		t.Errorf("restore wrote %v outside -into", got)
	}
	if res.OK() {
		t.Error("files that could not be written inside -into were reported restored")
	}
}

// TestRestoreDoesNotWriteThroughAPlantedPartial: a symlink planted as a split
// file's partial had a file elsewhere overwritten with fragment data.
func TestRestoreDoesNotWriteThroughAPlantedPartial(t *testing.T) {
	f, p, _ := splitFixture(t)
	f.writeAll(p)

	base := t.TempDir()
	dest, victim := filepath.Join(base, "dest"), filepath.Join(base, "victim.txt")
	if err := os.WriteFile(victim, []byte("precious"), 0o644); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dest, strings.TrimPrefix(f.src, "/"), "huge.bin")
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, plan.FitName(target, PartialSuffix)); err != nil {
		t.Fatal(err)
	}
	f.restoreVolume(p.Volumes[0].ID, p.Generation, dest)
	if b, _ := os.ReadFile(victim); string(b) != "precious" {
		t.Errorf("a file outside -into was written through a planted %s: now %d bytes", PartialSuffix, len(b))
	}
}
