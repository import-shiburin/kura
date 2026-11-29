package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kura/internal/catalog"
	"kura/internal/plan"
	"kura/internal/scan"
	"kura/internal/workdir"
)

// TestARootTheScanFoundEmptyIsNamed: an unmounted /storage scanned as empty,
// and the next write recorded the whole archive as deleted.
func TestARootTheScanFoundEmptyIsNamed(t *testing.T) {
	recs := []*catalog.Record{
		{Path: "/storage/a", Size: 1, Gen: 1},
		{Path: "/storage/b", Size: 1, Gen: 1},
		{Path: "/ssd/c", Size: 1, Gen: 1},
	}
	cat := catalog.New()
	cat.Add(recs...)
	roots := []scan.Root{{Scan: "/storage"}}

	got := emptiedRoots(roots, cat, &scan.Delta{Deleted: recs})
	if len(got) != 2 || !strings.Contains(got[0], "/ssd/c") || !strings.Contains(got[1], "under /storage") {
		t.Errorf("an empty /storage and a forgotten /ssd: %q", got)
	}

	if got := emptiedRoots(roots, cat, &scan.Delta{Deleted: recs[1:]}); len(got) != 1 || strings.Contains(got[0], "under /storage") {
		t.Errorf("one of /storage's files is still there, so it is mounted: %q", got)
	}

	moved := &scan.Delta{Deleted: recs[:2], Reused: []scan.Reuse{
		{From: recs[0], To: &scan.File{Path: "/storage/new/a"}},
		{From: recs[1], To: &scan.File{Path: "/storage/new/b"}},
	}}
	if got := emptiedRoots([]scan.Root{{Scan: "/storage"}, {Scan: "/ssd"}}, cat, moved); len(got) != 0 {
		t.Errorf("a renamed tree was taken for an empty one: %q", got)
	}

	if got := emptiedRoots([]scan.Root{{Scan: "/"}}, cat, &scan.Delta{}); len(got) != 0 {
		t.Errorf("-root / covers every path: %q", got)
	}
}

// TestAPlanThatCannotBeReadIsNotNothingToProtect: a truncated plan.json
// counted as no cycle, and the next plan replaced a part-written one.
func TestAPlanThatCannotBeReadIsNotNothingToProtect(t *testing.T) {
	wd := workdir.At(t.TempDir())
	cat := catalog.New()
	if prev, _, err := unfinishedCycle(wd, cat); prev != nil || err != nil {
		t.Fatalf("a workdir with no plan yet: %v, %v", prev, err)
	}

	p := &plan.Plan{Format: plan.Format, Archive: "arch", Generation: 2, ID: "plan-2", Volumes: []*plan.Volume{{ID: "LTO001"}}}
	if err := writeJSON(wd.Plan(), p); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(wd.Path)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("writing the plan left %d files behind, want plan.json alone", len(entries))
	}

	b, err := os.ReadFile(wd.Plan())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wd.Plan(), b[:len(b)/2], 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := unfinishedCycle(wd, cat); err == nil {
		t.Error("a plan cut off half way counted as no cycle; the next plan would replace it unasked")
	}
}

func mountedAt(t *testing.T, points ...string) {
	t.Helper()
	var b strings.Builder
	for i, p := range append([]string{"/"}, points...) {
		fmt.Fprintf(&b, "%d 1 0:%d / %s rw - ext4 /dev/sd%c rw\n", 20+i, 20+i, p, 'a'+i)
	}
	path := filepath.Join(t.TempDir(), "mountinfo")
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	old := mountInfoPath
	mountInfoPath = path
	t.Cleanup(func() { mountInfoPath = old })
}

// TestAChildMountThatFailedIsNamed: under a root still holding other files, a
// failed child mount had everything on it recorded as deleted.
func TestAChildMountThatFailedIsNamed(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	storage := filepath.Join(base, "storage")
	for _, d := range []string{"media", "skip", "snap/media"} {
		if err := os.MkdirAll(filepath.Join(storage, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(storage, "media", "written-since"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	media, skip := filepath.Join(storage, "media"), filepath.Join(storage, "skip")
	live := []scan.Root{{Scan: storage}}
	none := scan.NewExcluder(nil)

	mountedAt(t, media, skip)
	if lost, err := lostMounts(live, []string{media, skip}, none); err != nil || len(lost) != 0 {
		t.Errorf("both still mounted: %q, %v", lost, err)
	}

	mountedAt(t)
	lost, err := lostMounts(live, []string{media, skip}, scan.NewExcluder([]string{skip}))
	if err != nil || len(lost) != 1 || !strings.Contains(lost[0], media) {
		t.Errorf("media unmounted, skip unmounted but excluded: %q, %v", lost, err)
	}
	if lost, _ := lostMounts([]scan.Root{{Scan: filepath.Join(base, "elsewhere")}}, []string{media}, none); len(lost) != 0 {
		t.Errorf("a mount under no root given is emptiedRoots' to report: %q", lost)
	}

	// a snapshot lacks its child datasets, so the live mount does not count (DESIGN §5)
	mountedAt(t, media)
	snap := []scan.Root{{Scan: filepath.Join(storage, "snap"), As: storage}}
	if lost, _ := lostMounts(snap, []string{media}, none); len(lost) != 1 || !strings.Contains(lost[0], filepath.Join(storage, "snap", "media")) {
		t.Errorf("a snapshot root missing its child dataset: %q", lost)
	}
}

func TestOnlyMountsHoldingScannedFilesAreRemembered(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	snap := filepath.Join(base, "snap")
	if err := os.MkdirAll(snap, 0o755); err != nil {
		t.Fatal(err)
	}
	mountedAt(t, filepath.Join(snap, "media"), filepath.Join(snap, ".zfs", "snapshot", "x"), filepath.Join(base, "other"))
	files := []*scan.File{
		{Path: "/storage/media/a.mkv", Mode: 0o644},
		{Path: "/storage/top.txt", Mode: 0o644},
		{Path: "/storage/.zfs/snapshot/x/link", Mode: os.ModeSymlink},
	}

	got, err := mountsUnder([]scan.Root{{Scan: snap, As: "/storage"}}, files)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "/storage/media" {
		t.Errorf("remembered %q, want only /storage/media", got)
	}
}

func TestAMountCheckThatCannotRunFailsThePlan(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "source-mounts.json")
	if got, err := readSourceMounts(path); got != nil || err != nil {
		t.Errorf("before the first plan: %q, %v", got, err)
	}
	if err := os.WriteFile(path, []byte(`["/storage/me`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readSourceMounts(path); err == nil {
		t.Error("a list cut short was read as none")
	}
	if _, err := readSourceMounts(dir); err == nil {
		t.Error("a list that is not a file was read as none")
	}

	old := mountInfoPath
	mountInfoPath = filepath.Join(dir, "no-mountinfo")
	t.Cleanup(func() { mountInfoPath = old })
	roots := []scan.Root{{Scan: dir}}
	if _, err := lostMounts(roots, []string{filepath.Join(dir, "media")}, scan.NewExcluder(nil)); err == nil {
		t.Error("lostMounts could not read the host's mounts and called nothing lost")
	}
	if _, err := mountsUnder(roots, nil); err == nil {
		t.Error("mountsUnder could not read the host's mounts and remembered nothing")
	}
	mountedAt(t)
	if _, err := mountsUnder([]scan.Root{{Scan: filepath.Join(dir, "gone")}}, nil); err == nil {
		t.Error("a root that cannot be resolved was skipped")
	}
}

func TestExcludeVCSIsAnExcludeFileOfTheWellKnownNames(t *testing.T) {
	dir := t.TempDir()
	repo := filepath.Join(dir, "code", ".git")
	if o := planFlags([]string{"-root", dir}); o.excluder.Match(repo) {
		t.Errorf("%s was excluded without -exclude-vcs", repo)
	}
	if o := planFlags([]string{"-root", dir, "-exclude-vcs"}); !o.excluder.Match(repo) {
		t.Errorf("-exclude-vcs left %s in", repo)
	}
}

// TestADryRunLeavesNoArchiveBehind: a dry run made the workdir and minted an
// archive ID into it.
func TestADryRunLeavesNoArchiveBehind(t *testing.T) {
	t.Setenv(workdir.RootEnv, t.TempDir())
	src := t.TempDir()
	writeTree(t, src, map[string]int{"a.bin": 10})

	runPlan(planFlags([]string{"-root", src, "-dry-run", "-quiet"}))
	if d, err := workdir.Resolve("", ""); !errors.Is(err, workdir.ErrNotFound) {
		t.Errorf("a dry run left %s behind: %v", d, err)
	}
	named := filepath.Join(t.TempDir(), "named")
	runPlan(planFlags([]string{"-root", src, "-workdir", named, "-dry-run", "-quiet"}))
	if _, err := os.Stat(named); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a dry run made %s: %v", named, err)
	}
}

// TestAFirstPlanInANamedWorkdirNamesItsArchive: a first plan in a -workdir
// named no archive, so it could be carried into another one unrefused.
func TestAFirstPlanInANamedWorkdirNamesItsArchive(t *testing.T) {
	t.Setenv(workdir.RootEnv, t.TempDir())
	src := t.TempDir()
	writeTree(t, src, map[string]int{"a.bin": 10})
	named := filepath.Join(t.TempDir(), "named")

	runPlan(planFlags([]string{"-root", src, "-workdir", named, "-quiet"}))
	wd := workdir.At(named)
	p, err := loadPlan(wd.Plan())
	if err != nil {
		t.Fatal(err)
	}
	h, err := catalog.ReadHeader(wd.Catalog())
	if err != nil {
		t.Fatal(err)
	}
	if p.Archive == "" || p.Archive != h.Archive {
		t.Errorf("the plan names archive %q, the catalog %q", p.Archive, h.Archive)
	}
}
