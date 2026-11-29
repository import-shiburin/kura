package main

import (
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"kura/internal/catalog"
	"kura/internal/workdir"
)

func stdoutOf(t *testing.T, f func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	saved := os.Stdout
	os.Stdout = w
	f()
	os.Stdout = saved
	w.Close()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestAVolumeVerifiedLongAgoIsMarkedOverdue(t *testing.T) {
	wd := workdir.At(t.TempDir())
	if err := wd.Create(); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * verifyEvery).UTC().Format(time.RFC3339)
	h := catalog.Header{
		Archive: "0123456789abcdef0123456789abcdef",
		Volumes: []catalog.VolumeInfo{{ID: "LTO001", Written: old, LastVerified: old}},
	}
	if err := catalog.Write(wd.Catalog(), h, nil); err != nil {
		t.Fatal(err)
	}

	out := stdoutOf(t, func() { runVolumes(stateFlags{dir: wd.Path}) })
	if !strings.Contains(out, old+"  (overdue)") || !strings.Contains(out, "Most overdue first: [LTO001]") {
		t.Errorf("a volume last verified %s is not marked overdue:\n%s", old, out)
	}
}

// TestTheMostOverdueVolumeIsSuggestedFirst: "most overdue first" came out in
// volume-ID order.
func TestTheMostOverdueVolumeIsSuggestedFirst(t *testing.T) {
	vols := []catalog.VolumeInfo{
		{ID: "LTO001", Written: "2025-08-01T00:00:00Z", LastVerified: "2026-01-10T00:00:00Z"},
		{ID: "LTO002", Written: "2025-08-02T00:00:00Z", LastVerified: "2025-09-01T00:00:00Z"},
		{ID: "LTO003", Written: "2025-08-03T00:00:00Z"},
		{ID: "LTO004", Written: "2025-08-04T00:00:00Z", LastVerified: "2026-10-20T00:00:00Z"},
		{ID: "LTO005", Written: "2025-08-05T00:00:00Z", LastVerified: "yesterday"},
	}
	now := time.Date(2026, 10, 25, 0, 0, 0, 0, time.UTC)
	got := dueForVerify(vols, 180*24*time.Hour, now)
	want := []string{"LTO003", "LTO005", "LTO002", "LTO001"}
	if len(got) != len(want) {
		t.Fatalf("due %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("due %v, want %v", got, want)
		}
	}
}
