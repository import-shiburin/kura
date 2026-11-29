package main

import (
	"bytes"
	"strings"
	"testing"

	"kura/internal/catalog"
	"kura/internal/plan"
	"kura/internal/scan"
)

const gb = int64(1e9)

func mkfile(path string, size int64) *scan.File {
	return &scan.File{Path: path, Size: size, Mode: 0o644}
}

func TestGroupKeyIsRootRelative(t *testing.T) {
	roots := []scan.Root{{Scan: "/storage"}, {Scan: "/storage_ssd"}}
	cases := []struct {
		path  string
		depth int
		want  string
	}{
		{"/storage/Movie/film01.mkv", 2, "/storage/Movie"},
		{"/storage/Anime/Show 01/Season 01/ep01.mkv", 2, "/storage/Anime/Show 01"},
		{"/storage/Anime/Show 01/Season 01/ep01.mkv", 1, "/storage/Anime"},
		{"/storage/readme.txt", 2, "/storage/"},
		{"/storage_ssd/db/x.sql", 1, "/storage_ssd/db"},
		{"/storage/ISOs/disc15.iso", 2, "/storage/ISOs"},
	}
	for _, c := range cases {
		if got := groupKey(c.path, roots, c.depth); got != c.want {
			t.Errorf("groupKey(%q, depth %d) = %q, want %q", c.path, c.depth, got, c.want)
		}
	}
}

func TestTopDirsAggregatesByDirectory(t *testing.T) {
	files := []*scan.File{
		mkfile("/storage/ISOs/a.iso", 40*gb),
		mkfile("/storage/ISOs/b.iso", 30*gb),
		mkfile("/storage/Music/x/1.flac", 5*gb),
	}
	var buf bytes.Buffer
	topDirs(files, []scan.Root{{Scan: "/storage"}}, 1, 10, &buf)
	out := buf.String()

	if !strings.Contains(out, "/storage/ISOs") {
		t.Errorf("expected an aggregated /storage/ISOs row, got:\n%s", out)
	}
	if strings.Contains(out, "a.iso") {
		t.Errorf("individual files should not appear in the directory report:\n%s", out)
	}
	if !strings.Contains(out, "70.00 GB") {
		t.Errorf("expected the two ISOs summed to 70 GB, got:\n%s", out)
	}
}

func TestReportCallsOutLostRewrites(t *testing.T) {
	d := &scan.Delta{
		Modified:      []*scan.File{mkfile("/storage/x", 100)},
		ModifiedBytes: 100,
		ReplacingLost: 1,
	}
	p := &plan.Plan{Format: plan.Format}
	p.Finalize(d)

	var buf bytes.Buffer
	writeReport(&buf, p, d, new(scan.Stats))
	if !strings.Contains(buf.String(), "recorded as lost") {
		t.Errorf("the report did not distinguish damage from ordinary edits:\n%s", buf.String())
	}
}

func TestWriteHistoryRendersTheTimeline(t *testing.T) {
	cat := catalog.New(
		&catalog.Record{Path: "/storage/a", Size: 10, Volume: "LTO001", Gen: 1, DeletedGen: 3},
		&catalog.Record{Path: "/storage/b", Size: 20, Volume: "LTO001", Gen: 1},
		&catalog.Record{Path: "/storage/b", Size: 25, Volume: "LTO002", Gen: 2},
		&catalog.Record{Path: "/storage/c", Size: 30, Volume: "LTO001", Gen: 1, DeletedGen: 2},
		&catalog.Record{Path: "/storage/d", Size: 40, Volume: "LTO003", Gen: 3},
	)
	cat.Header.Timeline = []catalog.GenerationInfo{
		{Gen: 1, Written: "2026-01-05T00:00:00Z", Volumes: []string{"LTO001"}},
		{Gen: 2, Written: "2026-03-02T00:00:00Z", Volumes: []string{"LTO002"}},
		{Gen: 3, Written: "2026-05-11T00:00:00Z", Volumes: []string{"LTO003"}},
	}

	var buf bytes.Buffer
	writeHistory(&buf, cat)
	out := buf.String()

	for _, want := range []string{"2026-01-05T00:00:00Z", "LTO003", "=== HISTORY ==="} {
		if !strings.Contains(out, want) {
			t.Errorf("history output missing %q:\n%s", want, out)
		}
	}
}

func TestStateAtIsHonestAboutHoles(t *testing.T) {
	cat := catalog.New(
		&catalog.Record{Path: "/storage/fine", Size: 100, Volume: "LTO002", Gen: 1},
		&catalog.Record{Path: "/storage/damaged", Size: 200, Volume: "LTO001", Gen: 1,
			Lost: &catalog.Lost{Gen: 4, Reason: catalog.LostMedia, Detail: "LTO001 unreadable"}},
		&catalog.Record{Path: "/storage/dropped", Size: 300, Volume: "LTO001", Gen: 1,
			Lost: &catalog.Lost{Gen: 5, Reason: catalog.LostMedia, Detail: "LTO001 unreadable"}},
	)

	var buf bytes.Buffer
	lost := writeStateAt(&buf, cat, 1)
	out := buf.String()

	if lost != 2 {
		t.Errorf("expected 2 unavailable objects, got %d", lost)
	}
	if !strings.Contains(out, "3 files") {
		t.Errorf("all three paths existed at generation 1:\n%s", out)
	}
	if !strings.Contains(out, "UNAVAILABLE") {
		t.Errorf("the holes were not reported:\n%s", out)
	}
	if !strings.Contains(out, "unreadable on their media") {
		t.Errorf("media loss not described:\n%s", out)
	}
}

// TestStateAtCountsASplitFileMissingAFragment: at-gen counted only lost
// markers, so a split file missing a fragment was no hole and it exited 0.
func TestStateAtCountsASplitFileMissingAFragment(t *testing.T) {
	cat := catalog.New(
		&catalog.Record{Path: "/storage/whole", Size: 100, Volume: "LTO001", Gen: 1},
		&catalog.Record{Path: "/storage/film.mkv", Size: 3000, Gen: 1, Parts: []catalog.Part{
			{Volume: "LTO001", Object: "data/storage/film.mkv.part001", Offset: 0, Length: 1000},
			{Volume: "LTO003", Object: "data/storage/film.mkv.part003", Offset: 2000, Length: 1000},
		}},
	)

	var buf bytes.Buffer
	missing := writeStateAt(&buf, cat, 1)
	out := buf.String()

	if missing != 1 {
		t.Errorf("expected the half-stored split file to count as unavailable, got %d", missing)
	}
	if !strings.Contains(out, "INCOMPLETE") {
		t.Errorf("the missing fragment was not reported:\n%s", out)
	}
}

// TestStateAtListsASplitFileUnderTheVolumesHoldingIt: a split file was tallied
// under "(no volume recorded)" and its volumes left out of those to mount.
func TestStateAtListsASplitFileUnderTheVolumesHoldingIt(t *testing.T) {
	cat := catalog.New(
		&catalog.Record{Path: "/storage/whole", Size: 1000, Volume: "LTO001", Gen: 1},
		&catalog.Record{Path: "/storage/film.mkv", Size: 2000, Gen: 1, Parts: []catalog.Part{
			{Volume: "LTO002", Object: "data/storage/film.mkv.part001", Offset: 0, Length: 1000},
			{Volume: "LTO003", Object: "data/storage/film.mkv.part002", Offset: 1000, Length: 1000},
		}},
	)

	var buf bytes.Buffer
	writeStateAt(&buf, cat, 1)
	out := buf.String()
	rows := make(map[string]string)
	for _, line := range strings.Split(out, "\n") {
		if f := strings.Fields(line); len(f) >= 4 {
			rows[f[0]] = strings.Join(f[1:4], " ")
		}
	}
	for _, v := range []string{"LTO002", "LTO003"} {
		if rows[v] != "1 1.00 kB" {
			t.Errorf("%s should hold one file's fragment of 1.00 kB:\n%s", v, out)
		}
	}
	if strings.Contains(out, "no volume recorded") || !strings.Contains(out, "Mount 3 volumes") {
		t.Errorf("all three volumes are needed, by name:\n%s", out)
	}
}
