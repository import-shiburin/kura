package workdir

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"kura/internal/catalog"
)

const (
	DefaultRoot = "/var/lib/kura" // not under $HOME: a service or root runs the cycle on the backup host
	RootEnv     = "KURA_HOME"

	CatalogName = "catalog.jsonl.gz"
	PlanName    = "plan.json"
	StageName   = "stage"
	ResumeName  = "resume.jsonl.gz" // a pause's checkpoint, all that tells it from a crash (DESIGN §11.1)
	PauseName   = "PAUSE"           // kura pause's flag, for a write with no terminal to signal (DESIGN §11.1)

	// SourceMountsName lists the mounts the last plan found files under (DESIGN §5),
	// kept out of plan.json so that a -force over an unreadable plan keeps it.
	SourceMountsName = "source-mounts.json"

	LockName = "lock"

	archiveIDLen = 32 // archive.NewArchiveID's hex, repeated: archive's tests import this package
)

// ErrNotFound means nothing is there yet, never that the search failed.
var ErrNotFound = errors.New("no workdir")

func Root() string {
	if r := os.Getenv(RootEnv); r != "" {
		return r
	}
	return DefaultRoot
}

// Dir is one archive's local state (DESIGN §10.3).
type Dir struct{ Path string }

func At(path string) Dir { return Dir{Path: path} }

func (d Dir) Catalog() string { return filepath.Join(d.Path, CatalogName) }
func (d Dir) Plan() string    { return filepath.Join(d.Path, PlanName) }
func (d Dir) Stage() string   { return filepath.Join(d.Path, StageName) }
func (d Dir) Resume() string  { return filepath.Join(d.Path, ResumeName) }
func (d Dir) Pause() string   { return filepath.Join(d.Path, PauseName) }

func (d Dir) SourceMounts() string { return filepath.Join(d.Path, SourceMountsName) }

func (d Dir) String() string { return d.Path }

// Lock holds the workdir until the file is closed or the process exits.
func (d Dir) Lock() (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(d.Path, LockName), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			err = errors.New("another kura command is using it; wait for it to finish")
		}
		return nil, fmt.Errorf("locking %s: %w", d.Path, err)
	}
	if err := d.sweep(); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// sweep removes what an interrupted command left behind: the staging area's
// contents and the workdir's atomic-write temporaries. Only the lock holder may:
// a running command's files look the same.
func (d Dir) sweep() error {
	if err := os.RemoveAll(d.Stage()); err != nil {
		return err
	}
	if err := os.MkdirAll(d.Stage(), 0o700); err != nil {
		return err
	}
	entries, err := os.ReadDir(d.Path)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if tmp, _ := filepath.Match(".*.tmp*", e.Name()); tmp { // not globbed: an operator-named workdir may hold glob syntax
			if err := os.Remove(filepath.Join(d.Path, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// Started counts a plan alone, which means a lost catalog (plan writes the
// catalog first); the plan still names the archive and its cycle.
func (d Dir) Started() bool {
	for _, p := range []string{d.Catalog(), d.Plan()} {
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() {
			return true
		}
	}
	return false
}

// Archive falls back to the directory's name, which names a new archive under
// the root before its catalog does (DESIGN §10.3).
func (d Dir) Archive() string {
	if h, err := catalog.ReadHeader(d.Catalog()); err == nil && h.Archive != "" {
		return h.Archive
	}
	if name := filepath.Base(d.Path); isArchiveID(name) {
		return name
	}
	return ""
}

// Create makes the workdir with its staging area, a subdirectory so that a
// half-built container is never taken for state.
func (d Dir) Create() error {
	if err := os.MkdirAll(d.Stage(), 0o700); err != nil {
		return fmt.Errorf("preparing workdir %s: %w", d.Path, err)
	}
	return nil
}

// Resolve searches in DESIGN §10.3's order. The default root is never a workdir
// itself, or a stray plan or catalog there would outrank the archive under it.
func Resolve(dir, archiveID string) (Dir, error) {
	// plan makes an asserted ID a new archive's identity, and two archives could
	// share a typed name
	if archiveID != "" && !isArchiveID(archiveID) {
		return Dir{}, fmt.Errorf("-archive %q is not an archive ID, which is %d lowercase hex digits as kura volumes prints it",
			archiveID, archiveIDLen)
	}
	root, err := abs(dir)
	if err != nil {
		return Dir{}, err
	}
	if root == "" {
		if root, err = abs(Root()); err != nil {
			return Dir{}, err
		}
	} else if d := At(root); d.Started() {
		return d, d.mustBe(archiveID)
	}

	if archiveID != "" {
		d := At(filepath.Join(root, archiveID))
		if !d.Started() {
			if _, err := os.Stat(d.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return Dir{}, err
			}
			return Dir{}, fmt.Errorf("%w for archive %s under %s", ErrNotFound, archiveID, root)
		}
		return d, d.mustBe(archiveID)
	}

	found, err := archivesIn(root)
	if err != nil {
		return Dir{}, err
	}
	switch len(found) {
	case 0:
		return Dir{}, fmt.Errorf("%w under %s", ErrNotFound, root)
	case 1:
		return found[0], nil
	default:
		paths := make([]string, len(found))
		for i, d := range found {
			paths[i] = d.Path
		}
		return Dir{}, fmt.Errorf("%s holds %d archives; name one with -archive:\n  %s",
			root, len(found), strings.Join(paths, "\n  "))
	}
}

// Locate falls back, when Resolve finds nothing, to the workdir a first cycle
// would make, without making it; fresh reports the fallback. newID names a new
// archive under the root.
func Locate(dir, archiveID, newID string) (d Dir, fresh bool, err error) {
	d, err = Resolve(dir, archiveID)
	switch {
	case err == nil:
		return d, false, nil
	case !errors.Is(err, ErrNotFound):
		return Dir{}, false, err
	}

	// a named directory is used as named; under the root, the ID is the only
	// name sure to be unique
	switch {
	case dir != "":
		d = At(dir)
	case archiveID != "":
		d = At(filepath.Join(Root(), archiveID))
	default:
		d = At(filepath.Join(Root(), newID))
	}
	if d.Path, err = abs(d.Path); err != nil {
		return Dir{}, false, err
	}
	return d, true, nil
}

func abs(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	return filepath.Abs(path)
}

// mustBe makes -archive an assertion (DESIGN §10.3).
func (d Dir) mustBe(archiveID string) error {
	if archiveID == "" {
		return nil
	}
	switch got := d.Archive(); got {
	case archiveID:
		return nil
	case "":
		return fmt.Errorf("%s names no archive, so it cannot be the archive %s", d.Path, archiveID)
	default:
		return fmt.Errorf("%s holds archive %s, not %s", d.Path, got, archiveID)
	}
}

// archivesIn ignores directories not named like an archive: the root is a
// system path and may hold other things.
func archivesIn(root string) ([]Dir, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var found []Dir
	for _, e := range entries {
		if !e.IsDir() || !isArchiveID(e.Name()) {
			continue
		}
		if d := At(filepath.Join(root, e.Name())); d.Started() {
			found = append(found, d)
		}
	}
	return found, nil
}

func isArchiveID(s string) bool {
	return len(s) == archiveIDLen && strings.Trim(s, "0123456789abcdef") == ""
}
