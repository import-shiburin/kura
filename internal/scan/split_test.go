package scan

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"kura/internal/catalog"
)

// splitRecord digests three fragments the way the writer does.
func splitRecord(t *testing.T, path string, f *File) *catalog.Record {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	third := int64(len(b)) / 3
	rec := &catalog.Record{
		Path: path, Size: f.Size, ModTime: f.ModTime, CTime: f.CTime, Inode: f.Ino, Gen: 1,
	}
	for i, off := range []int64{0, third, 2 * third} {
		end := int64(len(b))
		if i < 2 {
			end = off + third
		}
		sum := sha256.Sum256(b[off:end])
		n := strconv.Itoa(i + 1)
		rec.Parts = append(rec.Parts, catalog.Part{
			Volume: "LTO00" + n, Object: "data/x.part00" + n,
			Offset: off, Length: end - off, Hash: hex.EncodeToString(sum[:]),
		})
	}
	return rec
}

func writeSplitSource(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "film.mkv")
	payload := make([]byte, 3*4096)
	for i := range payload {
		payload[i] = byte(i % 241)
	}
	if err := os.WriteFile(path, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// a record missing a refused fragment still matched on stat data, so the file was never fully stored again
func TestASplitFileMissingAFragmentIsWrittenAgain(t *testing.T) {
	path := writeSplitSource(t)
	f := statOf(t, path)
	rec := splitRecord(t, path, f)
	rec.Parts = append(rec.Parts[:1], rec.Parts[2:]...) // the middle fragment was refused

	d := Diff([]*File{f}, catalog.New(rec), Options{}, noErr)

	if len(d.Modified) != 1 {
		t.Fatalf("a split file whose record covers %d of %d bytes was settled as unchanged; it is never rewritten",
			rec.Parts[0].Length+rec.Parts[1].Length, rec.Size)
	}
	if d.Incomplete != 1 {
		t.Errorf("the rewrite is not attributed to the missing fragment: Incomplete = %d", d.Incomplete)
	}
}

// a split file has no whole-file digest, and calling it unverifiable rewrote it after every chmod -R
func TestAChmodOnASplitFileIsNotARewrite(t *testing.T) {
	path := writeSplitSource(t)
	before := statOf(t, path)
	rec := splitRecord(t, path, before)

	time.Sleep(10 * time.Millisecond)
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	after := statOf(t, path)
	if after.CTime == before.CTime {
		t.Skip("chmod did not advance ctime here")
	}

	d := Diff([]*File{after}, catalog.New(rec), Options{}, noErr)

	if d.Suspect != 1 {
		t.Fatalf("the chmod should have made the file suspect, got %d", d.Suspect)
	}
	if len(d.Modified) != 0 {
		t.Errorf("a chmod rewrote a split file in full: %d modified, %d unverifiable", len(d.Modified), d.Unverifiable)
	}
	if len(d.Refreshed) != 1 {
		t.Errorf("the split record should take the new stat data, got %d refreshed", len(d.Refreshed))
	}
}

func TestASplitFileEditedBehindItsMtimeIsCaughtByItsFragments(t *testing.T) {
	path := writeSplitSource(t)
	before := statOf(t, path)
	rec := splitRecord(t, path, before)

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	b[len(b)/2] ^= 0xFF // inside the middle fragment
	time.Sleep(10 * time.Millisecond)
	rewriteKeepingMtime(t, path, b)
	after := statOf(t, path)
	if after.CTime == before.CTime {
		t.Skip("filesystem did not advance ctime; nothing to detect here")
	}

	d := Diff([]*File{after}, catalog.New(rec), Options{}, noErr)

	if d.CaughtByCTime != 1 || len(d.Modified) != 1 {
		t.Errorf("an edit inside a fragment behind a restored mtime was missed: caught %d, modified %d",
			d.CaughtByCTime, len(d.Modified))
	}
}
