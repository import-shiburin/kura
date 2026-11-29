package archive

import (
	"archive/tar"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"kura/internal/catalog"
	"kura/internal/plan"
	"kura/internal/scan"
	"kura/internal/volume"
)

type RestoreResult struct {
	Volume     string
	Restored   int
	Bytes      int64
	Failed     []Finding
	Elsewhere  map[string]int // what still has to be mounted, by volume
	Incomplete []string       // split files still under PartialSuffix
	Lost       []string       // already marked lost, so not attempted
	Metadata   []Finding      // bookkeeping damage the restore worked around
	Stopped    bool           // the files written are whole, the tree is not
}

func (r *RestoreResult) OK() bool { return len(r.Failed) == 0 && len(r.Lost) == 0 && !r.Stopped }

// PartialSuffix marks a split file not yet whole: under its real name it would
// be a silent short answer.
const PartialSuffix = ".kura-partial"

// Restore names whatever it could not produce (DESIGN §8.1d).
func Restore(ctx context.Context, vol volume.Volume, cat *catalog.Catalog, gen int, dest string, verify bool) (*RestoreResult, error) {
	h, damaged, err := identify(ctx, vol, cat)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dest)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	res := &RestoreResult{Volume: h.Volume, Elsewhere: make(map[string]int)}
	if damaged != nil {
		res.Metadata = append(res.Metadata, Finding{Path: archiveObject, Object: archiveObject, Err: damaged})
	}

	var here []*catalog.Record
	for _, rec := range cat.At(gen) {
		switch {
		case !rec.UsesVolume(res.Volume):
			for _, v := range rec.Volumes() {
				res.Elsewhere[v]++
			}
		case rec.IsLost():
			res.Lost = append(res.Lost, rec.Path)
		default:
			here = append(here, rec)
		}
	}

	res.Stopped = eachObject(ctx, here,
		func(rec *catalog.Record) { res.restoreParts(ctx, vol, rec, root) },
		func(name string, recs []*catalog.Record) { res.restoreObject(ctx, vol, name, recs, root, verify) },
		func(name string, recs []*catalog.Record) { res.restoreContainer(ctx, vol, name, recs, root, verify) })
	sort.Strings(res.Lost)
	sort.Strings(res.Incomplete)
	return res, nil
}

func (r *RestoreResult) restoreObject(ctx context.Context, vol volume.Volume, name string, recs []*catalog.Record, root *os.Root, verify bool) {
	rc, err := vol.Get(ctx, name)
	if err != nil {
		for _, rec := range recs {
			r.Failed = append(r.Failed, Finding{Path: rec.Path, Object: name, Err: err})
		}
		return
	}
	defer rc.Close()
	r.produce(root, name, recs, rc, verify)
}

// produce reads src once and copies the other names from the first: a tar
// member cannot be rewound.
func (r *RestoreResult) produce(root *os.Root, name string, recs []*catalog.Record, src io.Reader, verify bool) {
	var first string
	for _, rec := range recs {
		target, err := destPath(rec.Path)
		var n int64
		switch {
		case err != nil:
		case first == "":
			n, err = writeFile(root, target, rec, src, verify)
		default:
			n, err = copyFile(root, first, target, rec)
		}
		if err != nil {
			r.Failed = append(r.Failed, Finding{Path: rec.Path, Object: name, Err: err})
			continue
		}
		if first == "" {
			first = target
		}
		r.Restored++
		r.Bytes += n
	}
}

func (r *RestoreResult) restoreContainer(ctx context.Context, vol volume.Volume, name string, members []*catalog.Record, root *os.Root, verify bool) {
	wanted := make(map[string][]*catalog.Record, len(members))
	for _, m := range members {
		wanted[m.Object] = append(wanted[m.Object], m)
	}
	failAll := func(err error) {
		for _, recs := range wanted {
			for _, m := range recs {
				r.Failed = append(r.Failed, Finding{Path: m.Path, Object: name, Err: err})
			}
		}
	}

	rc, err := vol.Get(ctx, name)
	if err != nil {
		failAll(err)
		return
	}
	defer rc.Close()

	tr := tar.NewReader(rc)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			failAll(err)
			return
		}
		recs, ok := wanted[hdr.Name]
		if !ok || hdr.Typeflag != tar.TypeReg {
			continue
		}
		delete(wanted, hdr.Name)
		r.produce(root, name, recs, tr, verify)
	}
	for _, recs := range wanted {
		for _, m := range recs {
			r.Failed = append(r.Failed, Finding{
				Path: m.Path, Object: name,
				Err: fmt.Errorf("container does not hold member %q", m.Object),
			})
		}
	}
}

func copyFile(root *os.Root, from, target string, rec *catalog.Record) (int64, error) {
	src, err := root.Open(from)
	if err != nil {
		return 0, err
	}
	defer src.Close()
	return writeFile(root, target, rec, src, false)
}

func (r *RestoreResult) restoreParts(ctx context.Context, vol volume.Volume, rec *catalog.Record, root *os.Root) {
	target, err := destPath(rec.Path)
	if err != nil {
		r.Failed = append(r.Failed, Finding{Path: rec.Path, Err: err})
		return
	}
	if err := root.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		r.Failed = append(r.Failed, Finding{Path: rec.Path, Err: err})
		return
	}
	partial := plan.FitName(target, PartialSuffix)
	if _, err := root.Lstat(partial); errors.Is(err, fs.ErrNotExist) {
		if done, err := root.Open(target); err == nil {
			err = complete(done, rec)
			done.Close()
			if err == nil {
				r.Restored++
				return
			}
		}
	}

	f, err := root.OpenFile(partial, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		r.Failed = append(r.Failed, Finding{Path: rec.Path, Err: err})
		return
	}
	defer f.Close()
	if err := f.Truncate(rec.Size); err != nil {
		r.Failed = append(r.Failed, Finding{Path: rec.Path, Err: err})
		return
	}

	var got int64
	for _, p := range rec.Parts {
		if p.Volume != r.Volume {
			r.Elsewhere[p.Volume]++
			continue
		}
		rc, err := vol.Get(ctx, p.Object)
		if err != nil {
			r.Failed = append(r.Failed, Finding{Path: rec.Path, Object: p.Object, Err: err})
			continue
		}
		_, full, err := digest(io.TeeReader(rc, io.NewOffsetWriter(f, p.Offset)), p.Length)
		rc.Close()
		if err != nil {
			r.Failed = append(r.Failed, Finding{Path: rec.Path, Object: p.Object, Err: err})
			continue
		}
		if full != p.Hash {
			r.Failed = append(r.Failed, Finding{
				Path: rec.Path, Object: p.Object,
				Err: errors.New("fragment did not read back as recorded"),
			})
			continue
		}
		got += p.Length
	}

	r.Bytes += got

	// judged from the partial, not from this mount: the other fragments landed days ago
	if err := complete(f, rec); err != nil {
		r.Incomplete = append(r.Incomplete, rec.Path)
		return
	}
	if err := f.Close(); err != nil {
		r.Failed = append(r.Failed, Finding{Path: rec.Path, Err: err})
		return
	}
	if err := root.Rename(partial, target); err != nil {
		r.Failed = append(r.Failed, Finding{Path: rec.Path, Err: err})
		return
	}
	applyMeta(root, target, rec)
	r.Restored++
}

func complete(f *os.File, rec *catalog.Record) error {
	var covered int64
	for _, p := range rec.Parts {
		_, full, err := digest(io.NewSectionReader(f, p.Offset, p.Length), p.Length)
		if err != nil {
			return err
		}
		if full != p.Hash {
			return fmt.Errorf("fragment at %d is not yet in place", p.Offset)
		}
		covered += p.Length
	}
	if covered != rec.Size {
		return fmt.Errorf("fragments cover %d of %d bytes", covered, rec.Size)
	}
	return nil
}

func writeFile(root *os.Root, target string, rec *catalog.Record, src io.Reader, verify bool) (int64, error) {
	if err := root.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return 0, err
	}
	tmpName := filepath.Join(filepath.Dir(target), ".kura-restore-"+rand.Text())
	tmp, err := root.OpenFile(tmpName, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return 0, err
	}
	defer root.Remove(tmpName)

	var w io.Writer = tmp
	h := scan.NewHasher(rec.Size)
	if verify {
		w = io.MultiWriter(tmp, h)
	}
	n, err := io.Copy(w, src)
	if err != nil {
		tmp.Close()
		return 0, err
	}
	if err := tmp.Close(); err != nil {
		return 0, err
	}
	if n != rec.Size {
		return 0, fmt.Errorf("read %d bytes, the catalog says %d", n, rec.Size)
	}
	if verify {
		_, full, err := h.Sums()
		if err != nil {
			return 0, err
		}
		if full != rec.FullHash {
			return 0, errors.New("digest mismatch: the restored bytes are not what was written")
		}
	}
	if err := root.Rename(tmpName, target); err != nil {
		return 0, err
	}
	applyMeta(root, target, rec)
	return n, nil
}

// applyMeta ignores errors: failing a file whose content is right helps nobody.
func applyMeta(root *os.Root, target string, rec *catalog.Record) {
	root.Chmod(target, os.FileMode(rec.Mode).Perm())
	t := time.Unix(rec.ModTime, 0)
	root.Chtimes(target, t, t)
}

// destPath refuses rather than cleans a path that escapes dest: a cleaned name
// is not the file the record claims.
func destPath(p string) (string, error) {
	rel := filepath.FromSlash(strings.TrimLeft(p, "/"))
	if !filepath.IsLocal(rel) || filepath.Clean(rel) == "." {
		return "", fmt.Errorf("the catalog calls this file %q, which is not under the destination; refusing to write above it", p)
	}
	return filepath.Clean(rel), nil
}
