package volume

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// Volume is one mounted medium. It has no ID method: identity is on the medium
// (DESIGN §3.1).
type Volume interface {
	// Put refuses a name already taken: on never-reclaimed media that means the
	// catalog lost track. It is atomic, not durable; a power cut before Sync can
	// leave an object full-size and zero-filled.
	Put(ctx context.Context, name string, size int64, r io.Reader) error
	Get(ctx context.Context, name string) (io.ReadCloser, error)
	List(ctx context.Context) ([]Object, error) // in name order
	Sync(ctx context.Context) error
	Close() error
}

type Object struct {
	Name string
	Size int64
}

var ErrVolumeFull = errors.New("volume full")

const tmpDir = ".kura-tmp" // inside the volume, so the rename that completes a Put never crosses filesystems

// Dir is a volume stored as a directory: the test harness (DESIGN §1.1), and a
// real backend for an archive on rotating disks.
type Dir struct {
	dir      string
	root     *os.Root // every object goes through it, so no symlink on the medium leads off it
	capacity int64
	used     int64
	tmpMade  bool // a mount that only reads never creates tmpDir
}

// Open mounts dir. A non-zero capacity holds the volume to that many bytes,
// whatever the filesystem has free.
func Open(dir string, capacity int64) (*Dir, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	d := &Dir{dir: dir, root: root, capacity: capacity}
	if capacity > 0 {
		objs, err := d.List(context.Background())
		if err != nil {
			root.Close()
			return nil, err
		}
		for _, o := range objs {
			d.used += o.Size
		}
	}
	return d, nil
}

func (d *Dir) Put(ctx context.Context, name string, size int64, r io.Reader) (err error) {
	defer func() {
		if errors.Is(err, syscall.ENOSPC) {
			err = fmt.Errorf("%w: %w", ErrVolumeFull, err)
		}
	}()
	dst, err := resolve(name)
	if err != nil {
		return err
	}
	if !d.tmpMade {
		if err := d.root.RemoveAll(tmpDir); err != nil { // a killed run's partial: on the medium, but uncounted
			return err
		}
		if err := d.root.MkdirAll(tmpDir, 0o755); err != nil {
			return err
		}
		d.tmpMade = true
	}
	if _, err := d.root.Lstat(dst); err == nil {
		return fmt.Errorf("volume: %q already exists on the volume at %s", name, d.dir)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if d.capacity > 0 && d.used+size > d.capacity {
		return fmt.Errorf("%w: %s needs %d bytes, %d free", ErrVolumeFull, name, size, max(d.capacity-d.used, 0))
	}

	tmpName := tmpDir + "/put-" + rand.Text()
	tmp, err := d.root.OpenFile(tmpName, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer d.root.Remove(tmpName) // a no-op once renamed

	written, err := io.Copy(tmp, io.LimitReader(r, size))
	switch {
	case err != nil:
	case written != size:
		err = fmt.Errorf("volume: %q declared %d bytes, reader yielded %d", name, size, written)
	default:
		var extra [1]byte
		if n, _ := r.Read(extra[:]); n > 0 {
			err = fmt.Errorf("volume: %q declared %d bytes, reader yielded more", name, size)
		}
	}
	if cerr := tmp.Close(); err == nil { // no fsync: Put is atomic, Sync is durable (DESIGN §4)
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := d.root.MkdirAll(path.Dir(dst), 0o755); err != nil {
		return err
	}
	if err := d.root.Rename(tmpName, dst); err != nil {
		return err
	}
	d.used += size
	return nil
}

func (d *Dir) Get(ctx context.Context, name string) (io.ReadCloser, error) {
	p, err := resolve(name)
	if err != nil {
		return nil, err
	}
	return d.root.Open(p)
}

func (d *Dir) List(ctx context.Context) ([]Object, error) {
	var out []Object
	err := fs.WalkDir(d.root.FS(), ".", func(p string, e fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case p == tmpDir:
			return fs.SkipDir
		case e.IsDir():
			return nil
		}
		fi, err := e.Info()
		if err != nil {
			return err
		}
		out = append(out, Object{Name: p, Size: fi.Size()})
		return nil
	})
	slices.SortFunc(out, func(a, b Object) int { return strings.Compare(a.Name, b.Name) })
	return out, err
}

// Sync flushes every object and every directory naming one: a durable file
// nothing links to is no better than no file.
func (d *Dir) Sync(ctx context.Context) error {
	return fs.WalkDir(d.root.FS(), ".", func(p string, e fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case p == tmpDir:
			return fs.SkipDir
		case !e.IsDir() && !e.Type().IsRegular():
			return nil
		}
		f, err := d.root.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		return f.Sync()
	})
}

// Close unmounts, discarding partial writes.
func (d *Dir) Close() error {
	var err error
	if d.tmpMade {
		d.tmpMade = false
		err = d.root.RemoveAll(tmpDir)
	}
	return errors.Join(err, d.root.Close())
}

// resolve refuses a name that leaves the volume. Names come from catalogs that
// may have been read off someone else's medium; the check is lexical, and the
// os.Root is what stops a symlink already on it.
func resolve(name string) (string, error) {
	clean := path.Clean(name)
	if !filepath.IsLocal(name) || clean == "." || clean == tmpDir || strings.HasPrefix(clean, tmpDir+"/") {
		return "", fmt.Errorf("volume: object name %q is outside the volume or reserved", name)
	}
	return clean, nil
}
