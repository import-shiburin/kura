package workdir

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kura/internal/catalog"
)

const (
	idA = "0123456789abcdef0123456789abcdef"
	idB = "fedcba9876543210fedcba9876543210"
)

// rootAt keeps a test off the host's real archives under DefaultRoot.
func rootAt(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(RootEnv, dir)
	return dir
}

func started(t *testing.T, path, marker string) Dir {
	t.Helper()
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, marker), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return At(path)
}

// withCatalog writes a real header for Archive() to read.
func withCatalog(t *testing.T, path, archiveID string) Dir {
	t.Helper()
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	d := At(path)
	h := catalog.Header{Format: catalog.Format, Archive: archiveID, Generation: 1}
	if err := catalog.Write(d.Catalog(), h, nil); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestTheOnlyArchiveNeedsNoNaming(t *testing.T) {
	root := rootAt(t)
	want := started(t, filepath.Join(root, idA), CatalogName)

	got, err := Resolve("", "")
	if err != nil {
		t.Fatalf("the one archive under the root was not found: %v", err)
	}
	if got.Path != want.Path {
		t.Errorf("resolved %s, wanted %s", got.Path, want.Path)
	}
}

func TestTwoArchivesRefuseToBeGuessedBetween(t *testing.T) {
	root := rootAt(t)
	started(t, filepath.Join(root, idA), CatalogName)
	started(t, filepath.Join(root, idB), CatalogName)

	_, err := Resolve("", "")
	if err == nil {
		t.Fatal("one of two archives was picked without being asked for")
	}
	for _, want := range []string{idA, idB, "-archive"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal must mention %q: %v", want, err)
		}
	}
}

func TestArchiveIDSelectsBetweenThem(t *testing.T) {
	root := rootAt(t)
	started(t, filepath.Join(root, idA), CatalogName)
	started(t, filepath.Join(root, idB), CatalogName)

	got, err := Resolve("", idB)
	if err != nil {
		t.Fatalf("naming an archive did not select it: %v", err)
	}
	if got.Path != filepath.Join(root, idB) {
		t.Errorf("resolved %s, wanted the %s workdir", got.Path, idB)
	}
}

func TestWorkdirIsTriedBeforeLookingInsideIt(t *testing.T) {
	dir := t.TempDir()
	started(t, dir, CatalogName)
	started(t, filepath.Join(dir, idA), CatalogName)

	got, err := Resolve(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if got.Path != dir {
		t.Errorf("resolved %s, wanted the named directory %s", got.Path, dir)
	}
}

// a plan left at the root was taken for the workdir, ahead of the archive under it
func TestAStrayPlanAtTheRootIsNotAWorkdir(t *testing.T) {
	root := rootAt(t)
	want := withCatalog(t, filepath.Join(root, idA), idA)
	started(t, root, PlanName)

	for _, id := range []string{"", idA} {
		if got, err := Resolve("", id); err != nil || got.Path != want.Path {
			t.Errorf("Resolve(\"\", %q) = %s, %v; want %s", id, got.Path, err, want.Path)
		}
	}
	if got, _, err := Locate("", "", idB); err != nil || got.Path != want.Path {
		t.Errorf("Locate = %s, %v; want %s", got.Path, err, want.Path)
	}
}

// a workdir naming no archive let any -archive through
func TestAnArchiveAssertionNeedsAnArchiveToCheck(t *testing.T) {
	dir := t.TempDir()
	started(t, dir, PlanName)
	if _, err := Resolve(dir, idA); err == nil {
		t.Error("-archive was accepted for a workdir that names no archive")
	}
}

func TestArchiveIDFindsAWorkdirUnderTheNamedDirectory(t *testing.T) {
	dir := t.TempDir()
	started(t, filepath.Join(dir, idA), CatalogName)

	got, err := Resolve(dir, idA)
	if err != nil {
		t.Fatal(err)
	}
	if got.Path != filepath.Join(dir, idA) {
		t.Errorf("resolved %s, wanted %s", got.Path, filepath.Join(dir, idA))
	}
}

func TestArchiveIDIsAnAssertion(t *testing.T) {
	dir := t.TempDir()
	withCatalog(t, dir, idA)

	_, err := Resolve(dir, idB)
	if err == nil {
		t.Fatal("a workdir holding one archive was accepted as another")
	}
	if !strings.Contains(err.Error(), idA) || !strings.Contains(err.Error(), idB) {
		t.Errorf("the refusal must name both archives: %v", err)
	}
}

func TestAPlanAloneMakesAWorkdir(t *testing.T) {
	root := rootAt(t)
	started(t, filepath.Join(root, idA), PlanName)

	got, err := Resolve("", "")
	if err != nil {
		t.Fatalf("a workdir holding only a plan was not found: %v", err)
	}
	if got.Path != filepath.Join(root, idA) {
		t.Errorf("resolved %s, wanted %s", got.Path, filepath.Join(root, idA))
	}
}

func TestNothingAnywhereIsErrNotFound(t *testing.T) {
	rootAt(t)
	if _, err := Resolve("", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an empty root gave %v, wanted ErrNotFound", err)
	}
}

func TestLocateNamesANewArchiveAfterItself(t *testing.T) {
	root := rootAt(t)

	d, fresh, err := Locate("", "", idA)
	if err != nil {
		t.Fatal(err)
	}
	if !fresh || d.Path != filepath.Join(root, idA) {
		t.Errorf("a new archive landed in %s (fresh %v), wanted %s", d.Path, fresh, filepath.Join(root, idA))
	}
	if d.Archive() != idA {
		t.Errorf("the new workdir does not know its archive: %q", d.Archive())
	}
	// plan makes it with the plan file, so a dry run leaves no archive behind
	if _, err := os.Stat(d.Path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("locating a new workdir made it: %v", err)
	}
}

func TestLocateFindsAnExistingArchiveInsteadOfMakingAnother(t *testing.T) {
	root := rootAt(t)
	started(t, filepath.Join(root, idA), CatalogName)

	d, fresh, err := Locate("", "", idB)
	if err != nil {
		t.Fatal(err)
	}
	if fresh || d.Path != filepath.Join(root, idA) {
		t.Errorf("a second cycle made a new workdir %s instead of reusing %s", d.Path, idA)
	}
}

func TestLocateHonoursANamedDirectoryVerbatim(t *testing.T) {
	rootAt(t)
	dir := filepath.Join(t.TempDir(), "photos")

	d, fresh, err := Locate(dir, "", idA)
	if err != nil {
		t.Fatal(err)
	}
	if !fresh || d.Path != dir {
		t.Errorf("a named workdir became %s", d.Path)
	}
	if got := d.Archive(); got != "" {
		t.Errorf("a fresh named workdir claimed archive %q", got)
	}
}

func TestTheCatalogOutranksTheDirectoryName(t *testing.T) {
	root := rootAt(t)
	d := withCatalog(t, filepath.Join(root, idA), idB)

	if got := d.Archive(); got != idB {
		t.Errorf("Archive() answered %q from the directory name; the catalog says %q", got, idB)
	}
}

func TestNonArchiveDirectoriesUnderTheRootAreIgnored(t *testing.T) {
	root := rootAt(t)
	started(t, filepath.Join(root, idA), CatalogName)
	started(t, filepath.Join(root, "notes"), CatalogName)
	started(t, filepath.Join(root, strings.ToUpper(idB)), CatalogName) // hex, but not lower-case

	got, err := Resolve("", "")
	if err != nil {
		t.Fatalf("neighbours in the root made the one archive ambiguous: %v", err)
	}
	if got.Path != filepath.Join(root, idA) {
		t.Errorf("resolved %s, wanted %s", got.Path, filepath.Join(root, idA))
	}
}

func TestPathsAreAbsolute(t *testing.T) {
	root := rootAt(t)
	started(t, filepath.Join(root, idA), CatalogName)
	t.Chdir(root) // os.Chdir would leak into every later test

	got, err := Resolve(idA, "")
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(got.Path) {
		t.Errorf("a relative -workdir stayed relative: %s", got.Path)
	}
}

func TestARelativePathWithNoWorkingDirectoryIsRefused(t *testing.T) {
	gone := t.TempDir()
	t.Chdir(gone)
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	t.Setenv(RootEnv, "relative-root")
	if _, err := Resolve("relative", ""); err == nil {
		t.Error("a relative -workdir was resolved with no working directory")
	}
	if _, err := Resolve("", ""); err == nil {
		t.Error("a relative root was resolved with no working directory")
	}
}

func TestCreateUnderAFileFails(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := At(filepath.Join(file, idA)).Create(); err == nil {
		t.Error("a workdir was created under a regular file")
	}
}

func TestAPauseDoesNotMakeADirectoryLookLikeAnArchive(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ResumeName), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, PauseName), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if At(dir).Started() {
		t.Error("a directory holding only a pause's files claimed to hold an archive")
	}
}

// any -archive became the archive's identity: "main" one two archives shared, "../x" one outside the root
func TestAnArchiveThatIsNotAnIDIsRefused(t *testing.T) {
	root := rootAt(t)
	for _, bad := range []string{"main", "../escaped", strings.ToUpper(idA), idA[:31]} {
		if _, _, err := Locate("", bad, idB); err == nil {
			t.Errorf("Locate accepted -archive %q", bad)
		}
		if _, err := Resolve("", bad); err == nil || errors.Is(err, ErrNotFound) {
			t.Errorf("Resolve answered -archive %q with %v, want it refused as no archive ID", bad, err)
		}
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Errorf("a refused -archive still left %v under the root (%v)", entries, err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(root), "escaped")); !os.IsNotExist(err) {
		t.Errorf("-archive ../escaped created a directory outside the root: %v", err)
	}
}

// a verify saving over a write's catalog erased the volume the write recorded
func TestASecondCommandIsRefusedWhileOneHoldsTheWorkdir(t *testing.T) {
	d := At(t.TempDir())
	first, err := d.Lock()
	if err != nil {
		t.Fatal(err)
	}
	if second, err := d.Lock(); err == nil {
		second.Close()
		t.Fatal("a second command took the workdir while the first held it")
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	again, err := d.Lock()
	if err != nil {
		t.Fatalf("the workdir stayed locked after the command holding it let go: %v", err)
	}
	again.Close()

	if f, err := At(filepath.Join(t.TempDir(), "gone")).Lock(); err == nil {
		f.Close()
		t.Error("a workdir with nowhere to put the lock file was locked anyway")
	}
}

// a kill left staged containers and atomic-write temporaries behind for good
func TestSweepClearsWhatAnInterruptedCommandLeft(t *testing.T) {
	d := withCatalog(t, t.TempDir(), idA)
	if err := d.Create(); err != nil {
		t.Fatal(err)
	}
	debris := []string{
		filepath.Join(d.Stage(), "container-123"),
		filepath.Join(d.Path, "."+CatalogName+".tmp456"),
		filepath.Join(d.Path, "."+PlanName+".tmp789"),
	}
	for _, p := range debris {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f, err := d.Lock()
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	for _, p := range debris {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s survived the sweep", p)
		}
	}
	if _, err := os.Stat(d.Catalog()); err != nil {
		t.Errorf("the sweep took the catalog: %v", err)
	}
}

// globbing a workdir path with brackets swept a neighbour's temporaries, not its own
func TestSweepTakesOnlyItsOwnTemporaries(t *testing.T) {
	parent := t.TempDir()
	d := withCatalog(t, filepath.Join(parent, "kura[1]"), idA)
	neighbour := withCatalog(t, filepath.Join(parent, "kura1"), idB)
	own := filepath.Join(d.Path, "."+CatalogName+".tmp1")
	theirs := filepath.Join(neighbour.Path, "."+CatalogName+".tmp2")
	for _, p := range []string{own, theirs} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f, err := d.Lock()
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if _, err := os.Stat(own); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the workdir's own temporary survived the sweep: %v", err)
	}
	if _, err := os.Stat(theirs); err != nil {
		t.Errorf("the sweep reached into another workdir: %v", err)
	}
}

func TestAWorkdirThatCannotBeSweptIsRefusedAndLeftUnlocked(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the directory permissions this test uses to force a failure")
	}
	d := withCatalog(t, t.TempDir(), idA)
	f, err := d.Lock()
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if err := os.Chmod(d.Path, 0o500); err != nil { // the lock file still opens; stage cannot be removed
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(d.Path, 0o700) })

	if f, err := d.Lock(); err == nil {
		f.Close()
		t.Fatal("a workdir whose leftovers could not be cleared was locked anyway")
	}
	if err := os.Chmod(d.Path, 0o700); err != nil {
		t.Fatal(err)
	}
	f, err = d.Lock()
	if err != nil {
		t.Fatalf("the failed sweep left the workdir locked: %v", err)
	}
	f.Close()
}

func TestLocateBringsALostWorkdirBackUnderItsArchive(t *testing.T) {
	root := rootAt(t)

	d, fresh, err := Locate("", idA, idB)
	if err != nil {
		t.Fatal(err)
	}
	if !fresh || d.Path != filepath.Join(root, idA) {
		t.Errorf("the lost archive came back as %s (fresh %v), wanted %s", d.Path, fresh, filepath.Join(root, idA))
	}
}

func TestANamedArchiveThatIsNotThereIsNotFound(t *testing.T) {
	root := rootAt(t)
	started(t, filepath.Join(root, idB), CatalogName)

	if d, err := Resolve("", idA); !errors.Is(err, ErrNotFound) {
		t.Fatalf("-archive %s gave %s, %v; wanted ErrNotFound", idA, d.Path, err)
	}
}

func TestARootThatCannotBeListedIsNotAnEmptyOne(t *testing.T) {
	root := filepath.Join(t.TempDir(), "kura")
	if err := os.WriteFile(root, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(RootEnv, root)

	if _, err := Resolve("", ""); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("Resolve on an unreadable root gave %v", err)
	}
	if d, _, err := Locate("", "", idA); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("Locate on an unreadable root gave %s, %v", d.Path, err)
	}
	if d, _, err := Locate("", idA, idB); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("Locate -archive on an unreadable root gave %s, %v", d.Path, err)
	}
}
