package catalog

import (
	"compress/gzip"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAddOrdersVersionsRegardlessOfArrival(t *testing.T) {
	c := New()
	c.Add(&Record{Path: "/storage/x", Size: 30, Gen: 3})
	c.Add(&Record{Path: "/storage/x", Size: 10, Gen: 1})
	c.Add(&Record{Path: "/storage/x", Size: 20, Gen: 2})

	got, ok := c.Lookup("/storage/x")
	if !ok || got.Size != 30 {
		t.Errorf("Lookup should return the generation-3 version, got %+v", got)
	}
	for i, want := range []int64{10, 20, 30} {
		if v := c.Versions("/storage/x"); v[i].Size != want {
			t.Errorf("Versions[%d] = %d bytes, want %d", i, v[i].Size, want)
		}
	}
	if r := findPath(c.At(2), "/storage/x"); r == nil || r.Size != 20 {
		t.Errorf("At(2) should give the generation-2 version, got %+v", r)
	}
}

func findPath(recs []*Record, path string) *Record {
	for _, r := range recs {
		if r.Path == path {
			return r
		}
	}
	return nil
}

func history() *Catalog {
	return New(
		&Record{Path: "/storage/a", Size: 10, Volume: "LTO001", Gen: 1, DeletedGen: 3},
		&Record{Path: "/storage/b", Size: 20, Volume: "LTO001", Gen: 1},
		&Record{Path: "/storage/b", Size: 25, Volume: "LTO002", Gen: 2},
		&Record{Path: "/storage/c", Size: 30, Volume: "LTO001", Gen: 1, DeletedGen: 2},
		&Record{Path: "/storage/d", Size: 40, Volume: "LTO003", Gen: 3},
	)
}

func TestAtReconstructsPastGenerations(t *testing.T) {
	cat := history()

	cases := []struct {
		gen   int
		paths []string
		bytes int64
	}{
		{1, []string{"/storage/a", "/storage/b", "/storage/c"}, 60},
		{2, []string{"/storage/a", "/storage/b"}, 35},
		{3, []string{"/storage/b", "/storage/d"}, 65},
	}

	for _, c := range cases {
		state := cat.At(c.gen)
		var got []string
		var total int64
		for _, r := range state {
			got = append(got, r.Path)
			total += r.Size
		}
		if strings.Join(got, ",") != strings.Join(c.paths, ",") {
			t.Errorf("At(%d) = %v, want %v", c.gen, got, c.paths)
		}
		if total != c.bytes {
			t.Errorf("At(%d) totals %d bytes, want %d", c.gen, total, c.bytes)
		}
	}
}

func TestAtPicksTheVersionOfTheDay(t *testing.T) {
	cat := history()

	older := findPath(cat.At(1), "/storage/b")
	newer := findPath(cat.At(3), "/storage/b")
	if older == nil || newer == nil {
		t.Fatal("/storage/b should exist at both generations")
	}
	if older.Size != 20 || older.Volume != "LTO001" {
		t.Errorf("gen 1 should give the 20-byte version on LTO001, got %d on %s", older.Size, older.Volume)
	}
	if newer.Size != 25 || newer.Volume != "LTO002" {
		t.Errorf("gen 3 should give the 25-byte version on LTO002, got %d on %s", newer.Size, newer.Volume)
	}
}

func TestLookupReturnsOnlyLiveVersions(t *testing.T) {
	cat := history()

	if _, ok := cat.Lookup("/storage/a"); ok {
		t.Error("a deleted path must not look up as live")
	}
	b, ok := cat.Lookup("/storage/b")
	if !ok {
		t.Fatal("/storage/b is still live and should look up")
	}
	if b.Size != 25 {
		t.Errorf("Lookup should return the newest version, got size %d", b.Size)
	}
	if got := len(cat.Versions("/storage/b")); got != 2 {
		t.Errorf("Versions should expose both versions, got %d", got)
	}
	if got := len(cat.LiveRecords()); got != 2 {
		t.Errorf("expected 2 live records (b and d), got %d", got)
	}
}

// TestDeletionAfterRewriteStaysDeleted: a path written, rewritten, then deleted
// came back live from its untombstoned first version.
func TestDeletionAfterRewriteStaysDeleted(t *testing.T) {
	cat := New(
		&Record{Path: "/storage/x", Size: 10, Volume: "LTO001", Gen: 1},
		&Record{Path: "/storage/x", Size: 15, Volume: "LTO002", Gen: 3, DeletedGen: 4},
	)

	if _, ok := cat.Lookup("/storage/x"); ok {
		t.Error("the path was deleted at generation 4 and must not look up as live")
	}
	if got := len(cat.LiveRecords()); got != 0 {
		t.Errorf("expected no live records, got %d", got)
	}

	for _, g := range []int{1, 2, 3} {
		if findPath(cat.At(g), "/storage/x") == nil {
			t.Errorf("At(%d): the path existed then and should be restorable", g)
		}
	}
	for _, g := range []int{4, 5} {
		if r := findPath(cat.At(g), "/storage/x"); r != nil {
			t.Errorf("At(%d): the path was gone, but got size %d from %s", g, r.Size, r.Volume)
		}
	}
	if r := findPath(cat.At(2), "/storage/x"); r == nil || r.Size != 10 || r.Volume != "LTO001" {
		t.Errorf("At(2) should give the 10-byte version on LTO001, got %+v", r)
	}
	if r := findPath(cat.At(3), "/storage/x"); r == nil || r.Size != 15 || r.Volume != "LTO002" {
		t.Errorf("At(3) should give the 15-byte version on LTO002, got %+v", r)
	}
}

func TestLostVersionIsFlaggedNotOmitted(t *testing.T) {
	cat := history()
	b := findPath(cat.At(1), "/storage/b")
	b.MarkLost(Lost{Gen: 9, Reason: LostMedia, Detail: "LTO001 unreadable during verify"})

	got := findPath(cat.At(1), "/storage/b")
	if got == nil {
		t.Fatal("a lost version must still be returned by At, flagged")
	}
	if !got.IsLost() {
		t.Error("the returned record should carry its loss marker")
	}
	if got.Size != 20 || got.Volume != "LTO001" {
		t.Errorf("a lost record must keep its size and volume, got %d on %s", got.Size, got.Volume)
	}

	newest, _ := cat.Lookup("/storage/b")
	newest.MarkLost(Lost{Gen: 9, Reason: LostMedia, Detail: "LTO002 unreadable during verify"})
	live := findPath(cat.LiveRecords(), "/storage/b")
	if live == nil || !live.IsLost() {
		t.Error("a lost version must still appear in LiveRecords, or Diff can never re-protect it")
	}
}

func TestLossIsPerVersionNotPerPath(t *testing.T) {
	cat := history()
	for _, r := range cat.OnVolume("LTO001") {
		r.MarkLost(Lost{Gen: 9, Reason: LostMedia, Detail: "LTO001 unreadable"})
	}

	if r := findPath(cat.At(1), "/storage/b"); r == nil || !r.IsLost() {
		t.Error("/storage/b at generation 1 was on the damaged volume and should be lost")
	}
	if r := findPath(cat.At(3), "/storage/b"); r == nil || r.IsLost() {
		t.Error("/storage/b was rewritten to LTO002 at generation 2 and is fine from there on")
	}
	if r := findPath(cat.At(3), "/storage/d"); r == nil || r.IsLost() {
		t.Error("/storage/d is on LTO003 and is unaffected")
	}
}

func TestOnVolumeCoversSupersededAndTombstonedVersions(t *testing.T) {
	cat := history()

	got := cat.OnVolume("LTO001")
	var paths []string
	for _, r := range got {
		paths = append(paths, r.Path)
	}
	want := "/storage/a,/storage/b,/storage/c"
	if strings.Join(paths, ",") != want {
		t.Errorf("OnVolume(LTO001) = %v, want %s", paths, want)
	}
}

func TestOnVolumeFindsSplitFiles(t *testing.T) {
	cat := New(&Record{Path: "/storage/split.iso", Size: 900, Gen: 1, Parts: []Part{
		{Volume: "LTO001", Offset: 0, Length: 400},
		{Volume: "LTO002", Offset: 400, Length: 500},
	}})

	for _, vol := range []string{"LTO001", "LTO002"} {
		if got := cat.OnVolume(vol); len(got) != 1 {
			t.Errorf("a split file depends on %s and should be found there, got %d records", vol, len(got))
		}
	}
	if got := cat.OnVolume("LTO003"); len(got) != 0 {
		t.Errorf("LTO003 holds none of it, got %d records", len(got))
	}
}

func TestOnVolumeIgnoresUnwrittenRecords(t *testing.T) {
	cat := New(
		&Record{Path: "/storage/pending", Size: 10, Gen: 1},
		&Record{Path: "/storage/written", Size: 10, Volume: "LTO001", Gen: 1},
	)
	if got := cat.OnVolume(""); len(got) != 0 {
		t.Errorf("an empty volume name should match nothing, got %d records", len(got))
	}
}

func TestMarkLostKeepsTheFirstFinding(t *testing.T) {
	r := &Record{Path: "/storage/a", Gen: 1}
	r.MarkLost(Lost{Gen: 9, Reason: LostMedia, Detail: "first failure"})
	r.MarkLost(Lost{Gen: 11, Reason: LostMedia, Detail: "seen again"})
	if r.Lost.Gen != 9 || r.Lost.Detail != "first failure" {
		t.Errorf("a repeat finding overwrote the original discovery: %+v", r.Lost)
	}
}

func TestRoundTrip(t *testing.T) {
	recs := []*Record{
		{Path: "/storage/b.mkv", Size: 200, ModTime: 2, Hash: "bb", HashKind: HashKindSample, Volume: "LTO002", Gen: 3},
		{Path: "/storage/a.mkv", Size: 100, ModTime: 1, Hash: "aa", HashKind: HashKindSample, Volume: "LTO001", Gen: 3,
			Object: "9f86d081884c7d65"},
		{Path: "/storage/gone.mkv", Size: 50, Volume: "LTO001", Gen: 1,
			Lost: &Lost{Gen: 4, Reason: LostMedia, Detail: "LTO001 unreadable during verify 2026-09-03"}},
		{Path: "/storage/split.iso", Size: 900, Gen: 3, Parts: []Part{
			{Volume: "LTO001", Offset: 0, Length: 400},
			{Volume: "LTO002", Offset: 400, Length: 500},
		}},
	}

	for _, name := range []string{"catalog.jsonl", "catalog.jsonl.gz"} {
		path := filepath.Join(t.TempDir(), name)
		if err := Write(path, Header{Generation: 3}, recs); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got, err := Load(path)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got.Header.Generation != 3 || got.Header.Format != Format {
			t.Errorf("%s: header = %+v", name, got.Header)
		}
		if len(got.Records) != len(recs) {
			t.Fatalf("%s: wrote %d records, read %d", name, len(recs), len(got.Records))
		}
		if got.Records[0].Path != "/storage/a.mkv" {
			t.Errorf("%s: records are not path-sorted, first is %s", name, got.Records[0].Path)
		}
		split, ok := got.Lookup("/storage/split.iso")
		if !ok || len(split.Parts) != 2 || split.Parts[1].Offset != 400 || split.Parts[1].Volume != "LTO002" {
			t.Errorf("%s: split record did not survive: %+v", name, split)
		}
		moved, ok := got.Lookup("/storage/a.mkv")
		if !ok || moved.Object != "9f86d081884c7d65" {
			t.Errorf("%s: the object name did not survive: %+v", name, moved)
		}
		lost, ok := got.Lookup("/storage/gone.mkv")
		if !ok || !lost.IsLost() || lost.Lost.Reason != LostMedia || lost.Lost.Gen != 4 {
			t.Errorf("%s: the loss marker did not survive: %+v", name, lost)
		}
	}
}

func TestRecordJSONStaysMinimal(t *testing.T) {
	b, err := json.Marshal(&Record{Path: "/storage/a", Size: 10, ModTime: 1, Volume: "LTO001", Gen: 1})
	if err != nil {
		t.Fatal(err)
	}
	for _, absent := range []string{"lost", "object", "parts", "deleted_gen"} {
		if strings.Contains(string(b), `"`+absent+`"`) {
			t.Errorf("an ordinary record should not carry %q: %s", absent, b)
		}
	}
	if !strings.Contains(string(b), `"volume":"LTO001"`) {
		t.Errorf("the volume is not named in the record: %s", b)
	}
}

func TestLoadRejectsUnknownFormat(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.jsonl")
	if err := os.WriteFile(path, []byte(`{"_format":"something-else/9"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Error("expected a catalog written by an incompatible version to be refused")
	}
}

func TestLoadMissingFileIsFirstGeneration(t *testing.T) {
	cat, err := Load(filepath.Join(t.TempDir(), "nope.jsonl"))
	if err != nil {
		t.Fatalf("a missing catalog should mean generation 1, not an error: %v", err)
	}
	if len(cat.Records) != 0 || cat.MaxGen() != 0 {
		t.Errorf("expected an empty catalog, got %d records at gen %d", len(cat.Records), cat.MaxGen())
	}
}

func TestWriteReplacesAtomically(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the directory permissions this test uses to force a failure")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "catalog.jsonl")

	if err := Write(path, Header{Generation: 1}, []*Record{
		{Path: "/storage/a", Size: 10, Volume: "LTO001", Gen: 1},
	}); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })

	err := Write(path, Header{Generation: 2}, []*Record{
		{Path: "/storage/b", Size: 20, Volume: "LTO002", Gen: 2},
	})
	if err == nil {
		t.Fatal("writing into a read-only directory should have failed")
	}

	cat, err := Load(path)
	if err != nil {
		t.Fatalf("the previous catalog should still be readable: %v", err)
	}
	if cat.Header.Generation != 1 || len(cat.Records) != 1 || cat.Records[0].Path != "/storage/a" {
		t.Errorf("the failed write damaged the previous catalog: gen %d, %d records",
			cat.Header.Generation, len(cat.Records))
	}
}

func TestWriteLeavesNoTemporaryFileBehind(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "catalog.jsonl")
	if err := Write(path, Header{Generation: 1}, []*Record{{Path: "/storage/a", Gen: 1}}); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "catalog.jsonl" {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("expected only the catalog, found %v", names)
	}
}

func TestVolumesListsEveryMediumARecordDependsOn(t *testing.T) {
	cases := []struct {
		name string
		rec  *Record
		want string
	}{
		{"whole file", &Record{Volume: "LTO001"}, "LTO001"},
		{"split file", &Record{Parts: []Part{{Volume: "LTO001"}, {Volume: "LTO002"}}}, "LTO001,LTO002"},
		{"repeated part", &Record{Parts: []Part{{Volume: "LTO001"}, {Volume: "LTO001"}}}, "LTO001"},
		{"not yet written", &Record{}, ""},
	}
	for _, c := range cases {
		if got := strings.Join(c.rec.Volumes(), ","); got != c.want {
			t.Errorf("%s: Volumes() = %q, want %q", c.name, got, c.want)
		}
	}
}

// TestTombstoneMarksPathsAsGone: nothing set DeletedGen, so at-gen listed files
// deleted generations ago and restore recreated them.
func TestTombstoneMarksPathsAsGone(t *testing.T) {
	cat := New(
		&Record{Path: "/storage/x", Size: 10, Volume: "LTO001", Gen: 1},
		&Record{Path: "/storage/y", Size: 20, Volume: "LTO001", Gen: 1},
	)

	if n := cat.Tombstone([]string{"/storage/x"}, 2); n != 1 {
		t.Fatalf("Tombstone marked %d records, want 1", n)
	}
	if _, ok := cat.Lookup("/storage/x"); ok {
		t.Error("the path was deleted at generation 2 and must not look up as live")
	}
	if _, ok := cat.Lookup("/storage/y"); !ok {
		t.Error("an untouched path must stay live")
	}
	if findPath(cat.At(1), "/storage/x") == nil {
		t.Error("At(1): the path existed then and must still be restorable")
	}
	if r := findPath(cat.At(2), "/storage/x"); r != nil {
		t.Errorf("At(2): the path was gone, but got %+v", r)
	}
}

func TestTombstoneMarksOnlyTheNewestVersion(t *testing.T) {
	cat := New(
		&Record{Path: "/storage/x", Size: 10, Volume: "LTO001", Gen: 1},
		&Record{Path: "/storage/x", Size: 15, Volume: "LTO002", Gen: 3},
	)
	cat.Tombstone([]string{"/storage/x"}, 5)

	versions := cat.Versions("/storage/x")
	if versions[0].DeletedGen != 0 {
		t.Error("the generation-1 version was tombstoned; its bytes are still the right answer for generations 1 and 2")
	}
	if versions[1].DeletedGen == 0 {
		t.Error("the newest version was not tombstoned")
	}
	if r := findPath(cat.At(2), "/storage/x"); r == nil || r.Size != 10 {
		t.Errorf("At(2) should still give the 10-byte version, got %+v", r)
	}
}

func TestTombstoneIsIdempotent(t *testing.T) {
	cat := New(&Record{Path: "/storage/x", Size: 10, Volume: "LTO001", Gen: 1})

	if n := cat.Tombstone([]string{"/storage/x"}, 2); n != 1 {
		t.Fatalf("first Tombstone marked %d, want 1", n)
	}
	for _, gen := range []int{2, 3, 4} {
		if n := cat.Tombstone([]string{"/storage/x"}, gen); n != 0 {
			t.Errorf("Tombstone at generation %d marked %d records, want 0", gen, n)
		}
	}
	if got := cat.Versions("/storage/x")[0].DeletedGen; got != 2 {
		t.Errorf("DeletedGen = %d, want it pinned at 2", got)
	}
}

func TestTombstoneIgnoresUnknownPaths(t *testing.T) {
	cat := New(&Record{Path: "/storage/x", Size: 10, Gen: 1})
	if n := cat.Tombstone([]string{"/storage/nope", ""}, 2); n != 0 {
		t.Errorf("Tombstone marked %d records for paths that do not exist, want 0", n)
	}
}

func TestATombstonedPathThatReturnsIsNotFoundLive(t *testing.T) {
	cat := New(&Record{Path: "/storage/x", Size: 10, Gen: 1})
	cat.Tombstone([]string{"/storage/x"}, 2)

	if _, ok := cat.Lookup("/storage/x"); ok {
		t.Fatal("a tombstoned path must not look up as live")
	}
	cat.Add(&Record{Path: "/storage/x", Size: 99, Gen: 3})
	r, ok := cat.Lookup("/storage/x")
	if !ok || r.Size != 99 {
		t.Errorf("re-adding the path should make it live again at the new version, got %+v", r)
	}
}

func TestReadHeaderCostsOneLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "catalog.jsonl.gz")
	want := Header{Format: Format, Archive: "0123456789abcdef", Generation: 7}
	recs := []*Record{
		{Path: "/a", Size: 1, Gen: 7},
		{Path: "/b", Size: 2, Gen: 7},
	}
	if err := Write(path, want, recs); err != nil {
		t.Fatal(err)
	}

	got, err := ReadHeader(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Archive != want.Archive || got.Generation != want.Generation {
		t.Errorf("read back %+v, wrote %+v", got, want)
	}
}

func TestAHeaderlessCatalogIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "headerless.jsonl")
	if err := os.WriteFile(path, []byte(`{"path":"/a","size":1}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := ReadHeader(path); !errors.Is(err, errNoHeader) {
		t.Errorf("ReadHeader gave %v, wanted errNoHeader", err)
	}
	if _, err := Load(path); !errors.Is(err, errNoHeader) {
		t.Errorf("Load gave %v, wanted errNoHeader", err)
	}
}

func TestReadHeaderOnAnEmptyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "empty.jsonl")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := ReadHeader(path); !errors.Is(err, errNoHeader) {
		t.Errorf("ReadHeader gave %v, wanted errNoHeader", err)
	}
	if _, err := Load(path); !errors.Is(err, errNoHeader) {
		t.Errorf("Load gave %v, wanted errNoHeader", err)
	}
}

func TestReadHeaderOnAMissingFile(t *testing.T) {
	_, err := ReadHeader(filepath.Join(t.TempDir(), "absent.jsonl.gz"))
	if !os.IsNotExist(err) {
		t.Fatalf("a missing catalog gave %v, wanted a not-exist error", err)
	}
}

func TestReadHeaderOnCorruptGzip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "truncated.jsonl.gz")
	if err := os.WriteFile(path, []byte("not gzip at all"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := ReadHeader(path)
	if err == nil || !strings.Contains(err.Error(), "gzip") {
		t.Fatalf("a corrupt gzip catalog gave %v, wanted a gzip error", err)
	}
}

func TestReadHeaderOnAMalformedHeader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.jsonl")
	if err := os.WriteFile(path, []byte(`{"_format":"kura-catalog/1","timeline":7}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := ReadHeader(path)
	if err == nil || errors.Is(err, errNoHeader) {
		t.Fatalf("a malformed header gave %v, wanted a parse error", err)
	}
	if !strings.Contains(err.Error(), "catalog header") {
		t.Errorf("the error should name what failed to parse: %v", err)
	}
}

func TestRecordGenerationKeepsTheCyclesOriginalPlan(t *testing.T) {
	h := Header{Timeline: []GenerationInfo{{Gen: 1, Plan: "plan-a", Volumes: []string{"AAA001"}}}}

	h.RecordGeneration(1, "AAA002", "plan-b")

	g := h.Timeline[0]
	if g.Plan != "plan-a" {
		t.Errorf("the cycle's plan was overwritten with %q", g.Plan)
	}
	if len(g.Volumes) != 2 || g.Volumes[1] != "AAA002" {
		t.Errorf("the new volume should have joined the cycle, got %v", g.Volumes)
	}
}

// TestAGenerationThatWroteNoVolumeIsStillDated: a cycle that only deleted or
// moved files got no timeline entry.
func TestAGenerationThatWroteNoVolumeIsStillDated(t *testing.T) {
	var h Header
	h.RecordGeneration(2, "", "plan-2")
	h.RecordGeneration(2, "", "plan-2")
	if len(h.Timeline) != 1 {
		t.Fatalf("timeline %+v, want one entry", h.Timeline)
	}
	if g := h.Timeline[0]; g.Written == "" || g.Plan != "plan-2" || len(g.Volumes) != 0 {
		t.Errorf("entry %+v, want dated, naming its plan, with no volumes", g)
	}
}

// TestAddReplacesAVersionAtTheSameGeneration: a rerun of a written volume kept
// every file twice.
func TestAddReplacesAVersionAtTheSameGeneration(t *testing.T) {
	c := New()
	c.Add(&Record{Path: "/a", Size: 1, Gen: 1, FullHash: "first"})
	c.Add(&Record{Path: "/a", Size: 1, Gen: 1, FullHash: "rerun"})
	c.Add(&Record{Path: "/a", Size: 1, Gen: 2, FullHash: "next"})
	if len(c.Records) != 2 || len(c.Versions("/a")) != 2 {
		t.Fatalf("%d records, %d versions; want one per generation", len(c.Records), len(c.Versions("/a")))
	}
	if r := c.At(1)[0]; r.FullHash != "rerun" {
		t.Errorf("generation 1 holds %q, want the later record", r.FullHash)
	}
}

// TestALeadingBlankLineDoesNotHideTheHeader: a leading blank line made Load
// read the header as a record, and the next save lost the archive's identity.
func TestALeadingBlankLineDoesNotHideTheHeader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "catalog.jsonl.gz")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	gz.Write([]byte("\n{\"_format\":\"kura-catalog/1\",\"archive\":\"abc\",\"generation\":1}\n{\"path\":\"/x\",\"size\":1,\"mtime\":1,\"gen\":1}\n"))
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	f.Close()

	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.Header.Archive != "abc" || len(c.Records) != 1 {
		t.Errorf("Load read archive %q and %d records, want abc and 1", c.Header.Archive, len(c.Records))
	}
}
