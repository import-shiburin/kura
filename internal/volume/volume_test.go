package volume

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func mount(t *testing.T, capacity int64) *Dir {
	t.Helper()
	d, err := Open(filepath.Join(t.TempDir(), "LTO001"), capacity)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

func reopen(t *testing.T, d *Dir) *Dir {
	t.Helper()
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	d, err := Open(d.dir, d.capacity)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

func put(t *testing.T, v Volume, name, content string) {
	t.Helper()
	if err := v.Put(context.Background(), name, int64(len(content)), strings.NewReader(content)); err != nil {
		t.Fatalf("Put(%q): %v", name, err)
	}
}

func get(t *testing.T, v Volume, name string) string {
	t.Helper()
	rc, err := v.Get(context.Background(), name)
	if err != nil {
		t.Fatalf("Get(%q): %v", name, err)
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func list(t *testing.T, v Volume) []Object {
	t.Helper()
	objs, err := v.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return objs
}

func TestRoundTrip(t *testing.T) {
	v := mount(t, 1<<20)
	put(t, v, "hello.txt", "hello world")
	put(t, v, "nested/deep/file.bin", "payload")

	if got := get(t, v, "hello.txt"); got != "hello world" {
		t.Errorf("got %q", got)
	}
	if got := get(t, v, "nested/deep/file.bin"); got != "payload" {
		t.Errorf("got %q", got)
	}
	objs := list(t, v)
	if len(objs) != 2 || objs[0].Name != "hello.txt" || objs[1].Name != "nested/deep/file.bin" || objs[0].Size != 11 {
		t.Errorf("List = %+v", objs)
	}
}

func TestVolumeFull(t *testing.T) {
	v := mount(t, 100)
	put(t, v, "a", strings.Repeat("x", 60))

	err := v.Put(context.Background(), "b", 60, strings.NewReader(strings.Repeat("y", 60)))
	if !errors.Is(err, ErrVolumeFull) {
		t.Fatalf("expected ErrVolumeFull, got %v", err)
	}
	if objs := list(t, v); len(objs) != 1 {
		t.Errorf("a refused write left %+v", objs)
	}
	put(t, v, "c", strings.Repeat("z", 40))
}

// TestPutIsAtomic: a write interrupted partway must not leave a truncated
// object that a later run trusts.
func TestPutIsAtomic(t *testing.T) {
	v := mount(t, 1<<20)
	failing := io.MultiReader(strings.NewReader("first half"), badReader{errors.New("cable yanked")})
	if err := v.Put(context.Background(), "interrupted.bin", 100, failing); err == nil {
		t.Fatal("expected the interrupted write to fail")
	}
	if objs := list(t, v); len(objs) != 0 {
		t.Errorf("volume should be empty, holds %+v", objs)
	}
	put(t, v, "full", strings.Repeat("x", 1<<20)) // the space was not charged
}

func TestShortAndLongReaders(t *testing.T) {
	v := mount(t, 1<<20)
	if err := v.Put(context.Background(), "short", 100, strings.NewReader("only ten!!")); err == nil {
		t.Error("a reader shorter than the declared size must fail")
	}
	if err := v.Put(context.Background(), "long", 4, strings.NewReader("much longer than four")); err == nil {
		t.Error("a reader longer than the declared size must fail")
	}
	if objs := list(t, v); len(objs) != 0 {
		t.Errorf("neither should have been stored, got %+v", objs)
	}
}

func TestOverwriteRefused(t *testing.T) {
	v := mount(t, 1<<20)
	put(t, v, "once.txt", "original")
	if err := v.Put(context.Background(), "once.txt", 3, strings.NewReader("new")); err == nil {
		t.Fatal("expected the second write to be refused")
	}
	if got := get(t, v, "once.txt"); got != "original" {
		t.Errorf("original content was disturbed: %q", got)
	}
}

func TestNamesCannotEscape(t *testing.T) {
	v := mount(t, 1<<20)
	for _, name := range []string{
		"../outside.txt",
		"nested/../../outside.txt",
		"/absolute.txt",
		"",
		".",
		"..",
		tmpDir,
		tmpDir + "/sneaky",
	} {
		if err := v.Put(context.Background(), name, 1, strings.NewReader("x")); err == nil {
			t.Errorf("Put(%q) should have been refused", name)
		}
		if _, err := v.Get(context.Background(), name); err == nil {
			t.Errorf("Get(%q) should have been refused", name)
		}
	}
}

// TestASymlinkOnTheMediumDoesNotLeadOffIt: Put followed a link where a
// directory belongs and wrote outside the volume; Get read through one.
func TestASymlinkOnTheMediumDoesNotLeadOffIt(t *testing.T) {
	v := mount(t, 1<<20)
	ctx := context.Background()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("not the volume's"), 0o644); err != nil {
		t.Fatal(err)
	}
	relative, err := filepath.Rel(v.dir, outside)
	if err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{"data": outside, "containers": relative} {
		if err := os.Symlink(target, filepath.Join(v.dir, link)); err != nil {
			t.Fatal(err)
		}
		if err := v.Put(ctx, link+"/planted.bin", 1, strings.NewReader("x")); err == nil {
			t.Errorf("Put through %s -> %s succeeded", link, target)
		}
		if _, err := os.Lstat(filepath.Join(outside, "planted.bin")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("Put through %s -> %s left something outside the volume (%v)", link, target, err)
		}
		if rc, err := v.Get(ctx, link+"/secret"); err == nil {
			rc.Close()
			t.Errorf("Get through %s -> %s read from outside the volume", link, target)
		}
	}
	if err := v.Sync(ctx); err != nil {
		t.Errorf("a link on the medium made the volume unsyncable: %v", err)
	}
}

// TestReopenPreservesAccounting: a volume written across two sessions must not
// forget how full it is.
func TestReopenPreservesAccounting(t *testing.T) {
	v := mount(t, 1000)
	put(t, v, "first", strings.Repeat("a", 600))
	v = reopen(t, v)
	if err := v.Put(context.Background(), "second", 500, strings.NewReader(strings.Repeat("b", 500))); !errors.Is(err, ErrVolumeFull) {
		t.Errorf("expected the reopened volume to know it is nearly full, got %v", err)
	}
}

func TestTempDirIsInvisible(t *testing.T) {
	v := mount(t, 1<<20)
	put(t, v, "real.txt", "content")
	stray := filepath.Join(v.dir, tmpDir, "put-leftover")
	if err := os.WriteFile(stray, bytes.Repeat([]byte("x"), 500), 0o644); err != nil {
		t.Fatal(err)
	}
	if objs := list(t, v); len(objs) != 1 || objs[0].Name != "real.txt" {
		t.Errorf("temp files leaked into List: %+v", objs)
	}
	if err := v.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stray); !errors.Is(err, os.ErrNotExist) {
		t.Error("partial writes should not survive an unmount")
	}
}

// TestOnlyTheVolumesOwnTempDirIsHidden: skipped by base name, a source
// directory named like the temp directory went uncounted against capacity and
// unflushed by Sync.
func TestOnlyTheVolumesOwnTempDirIsHidden(t *testing.T) {
	v := mount(t, 1000)
	name := "data/src/" + tmpDir + "/kept"
	put(t, v, name, strings.Repeat("a", 600))
	v = reopen(t, v)
	if objs := list(t, v); len(objs) != 1 || objs[0].Name != name {
		t.Errorf("List = %+v; want only %s", objs, name)
	}
	if err := v.Put(context.Background(), "more", 401, strings.NewReader(strings.Repeat("b", 401))); !errors.Is(err, ErrVolumeFull) {
		t.Errorf("the 600 bytes under %s went uncounted: %v", name, err)
	}
}

func TestSyncMakesObjectsReadable(t *testing.T) {
	v := mount(t, 1<<20)
	put(t, v, "a/b/c.bin", "durable")
	put(t, v, "top.bin", "also durable")
	if err := v.Sync(context.Background()); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if got := get(t, v, "a/b/c.bin"); got != "durable" {
		t.Errorf("got %q", got)
	}
	if err := mount(t, 1<<20).Sync(context.Background()); err != nil {
		t.Errorf("Sync on an empty volume: %v", err)
	}
}

type badReader struct{ err error }

func (b badReader) Read([]byte) (int, error) { return 0, b.err }

// TestOpeningAVolumeWritesNothing: Open made the temp directory and Close
// removed it, so verify and restore failed on a cartridge mounted read-only.
func TestOpeningAVolumeWritesNothing(t *testing.T) {
	v := mount(t, 1<<20)
	put(t, v, "a.bin", "payload")
	v = reopen(t, v)
	if got := get(t, v, "a.bin"); got != "payload" {
		t.Errorf("read back %q", got)
	}
	if _, err := os.Stat(filepath.Join(v.dir, tmpDir)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a volume opened only to be read now has %s: %v", tmpDir, err)
	}
	if err := v.Close(); err != nil {
		t.Errorf("closing a volume nothing was written to: %v", err)
	}
}

// TestDebrisFromAKilledPutIsSwept: a killed Put's partial sat in the temp
// directory, uncounted, and a 1000-byte volume ended up holding 1750.
func TestDebrisFromAKilledPutIsSwept(t *testing.T) {
	v := mount(t, 1000)
	put(t, v, "a.bin", strings.Repeat("a", 100))
	if err := os.WriteFile(filepath.Join(v.dir, tmpDir, "put-killed"), bytes.Repeat([]byte("x"), 800), 0o600); err != nil {
		t.Fatal(err)
	}
	killed, err := Open(v.dir, 1000) // no Close: nothing tidied up
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { killed.Close() })
	put(t, killed, "b.bin", strings.Repeat("b", 850))

	var held int64
	filepath.WalkDir(v.dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if fi, err := d.Info(); err == nil {
				held += fi.Size()
			}
		}
		return nil
	})
	if held > 1000 {
		t.Errorf("a 1000-byte volume holds %d bytes", held)
	}
}
