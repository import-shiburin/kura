package archive

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"time"

	"kura/internal/catalog"
	"kura/internal/scan"
	"kura/internal/volume"
)

type Finding struct {
	Path   string
	Object string
	Err    error
}

type VerifyResult struct {
	Volume     string
	Checked    int
	Bytes      int64
	Findings   []Finding
	Metadata   []Finding // bookkeeping damage: fails the scrub, marks nothing lost
	Superseded []string  // catalog copies a rerun replaced, not judged: a power cut may have zeroed them
	Stopped    bool      // a partial pass: stamps no LastVerified, calls nothing unclaimed
	Unclaimed  []string  // reported, never deleted: the catalog lost track of a write
	Recovered  []string  // lost before, read back as recorded now

	clean map[[2]string]bool // (path, object) that read back as recorded
}

func (r *VerifyResult) Failed() bool { return len(r.Findings) > 0 || len(r.Metadata) > 0 }

// Verify detects and never repairs (DESIGN §8.1). With mark, failed records are
// marked lost, so the next plan writes those files again.
func Verify(ctx context.Context, vol volume.Volume, cat *catalog.Catalog, mark bool) (*VerifyResult, error) {
	h, damaged, err := identify(ctx, vol, cat)
	if err != nil {
		return nil, err
	}
	res := &VerifyResult{Volume: h.Volume, clean: make(map[[2]string]bool)}
	if damaged != nil {
		res.Metadata = append(res.Metadata, Finding{Path: archiveObject, Object: archiveObject, Err: damaged})
	}

	claimed := map[string]bool{headerObject: true, archiveObject: true}
	res.Stopped = eachObject(ctx, cat.OnVolume(h.Volume),
		func(rec *catalog.Record) { res.checkParts(ctx, vol, rec, claimed) },
		func(name string, recs []*catalog.Record) { res.checkObject(ctx, vol, name, recs, claimed) },
		func(name string, recs []*catalog.Record) { res.checkContainer(ctx, vol, name, recs, claimed) })

	if !res.Stopped { // what was not reached is not in claimed
		objs, err := vol.List(ctx)
		if err != nil {
			return nil, err
		}
		var copies []string
		for _, o := range objs {
			switch {
			case claimed[o.Name]:
			case isGenerationObject(o.Name):
				copies = append(copies, o.Name)
			default:
				res.Unclaimed = append(res.Unclaimed, o.Name)
			}
		}
		current, superseded := newestCopies(copies)
		for _, name := range current {
			res.checkCatalogCopy(ctx, vol, name, cat.Header.Archive)
		}
		res.Superseded = superseded
	}

	if mark {
		res.markLost(cat) // right on a partial pass too: findings are objects that were read
		info := cat.Header.Volume(res.Volume)
		if !res.Failed() && !res.Stopped { // a volume found wanting stays overdue
			info.LastVerified = time.Now().UTC().Format(time.RFC3339)
		}
	}
	return res, nil
}

// eachObject visits each object once: fragments as met, whole objects in
// first-seen order, then containers in name order so a tape reads front to back.
// It reports whether ctx stopped it, which happens only between objects.
func eachObject(ctx context.Context, recs []*catalog.Record, parts func(*catalog.Record), object, container func(string, []*catalog.Record)) bool {
	byContainer := make(map[string][]*catalog.Record)
	byObject := make(map[string][]*catalog.Record) // every move of a file adds a record naming the same bytes
	var objects []string
	for _, rec := range recs {
		if ctx.Err() != nil {
			return true
		}
		switch {
		case rec.Inside():
			byContainer[rec.Container] = append(byContainer[rec.Container], rec)
		case len(rec.Parts) > 0:
			parts(rec)
		default:
			if _, seen := byObject[rec.Object]; !seen {
				objects = append(objects, rec.Object)
			}
			byObject[rec.Object] = append(byObject[rec.Object], rec)
		}
	}
	for _, name := range objects {
		if ctx.Err() != nil {
			return true
		}
		object(name, byObject[name])
	}
	for _, name := range slices.Sorted(maps.Keys(byContainer)) {
		if ctx.Err() != nil {
			return true
		}
		container(name, byContainer[name])
	}
	return false
}

func (r *VerifyResult) checkObject(ctx context.Context, vol volume.Volume, name string, recs []*catalog.Record, claimed map[string]bool) {
	claimed[name] = true
	_, full, err := digestObject(ctx, vol, name, recs[0].Size)
	if err != nil {
		for _, rec := range recs {
			r.Findings = append(r.Findings, Finding{Path: rec.Path, Object: name, Err: err})
		}
		return
	}
	r.Checked++
	r.Bytes += recs[0].Size
	for _, rec := range recs {
		if full != rec.FullHash {
			r.Findings = append(r.Findings, Finding{
				Path: rec.Path, Object: name,
				Err: errors.New("digest mismatch: the object read back is not what was written"),
			})
			continue
		}
		r.clean[[2]string{rec.Path, name}] = true
	}
}

func (r *VerifyResult) checkParts(ctx context.Context, vol volume.Volume, rec *catalog.Record, claimed map[string]bool) {
	for _, p := range rec.Parts {
		if p.Volume != r.Volume {
			continue
		}
		claimed[p.Object] = true
		_, full, err := digestObject(ctx, vol, p.Object, p.Length)
		if err != nil {
			r.Findings = append(r.Findings, Finding{Path: rec.Path, Object: p.Object, Err: err})
			continue
		}
		r.Checked++
		r.Bytes += p.Length
		if full != p.Hash {
			r.Findings = append(r.Findings, Finding{
				Path: rec.Path, Object: p.Object,
				Err: errors.New("digest mismatch on a fragment"),
			})
		}
	}
}

func (r *VerifyResult) checkContainer(ctx context.Context, vol volume.Volume, name string, members []*catalog.Record, claimed map[string]bool) {
	claimed[name] = true
	digests, err := digestContainer(ctx, vol, name)
	if err != nil {
		for _, m := range members {
			r.Findings = append(r.Findings, Finding{Path: m.Path, Object: name, Err: err})
		}
		return
	}
	for _, m := range members {
		d, ok := digests[m.Object]
		if !ok {
			r.Findings = append(r.Findings, Finding{
				Path: m.Path, Object: name,
				Err: fmt.Errorf("container does not hold member %q", m.Object),
			})
			continue
		}
		r.Checked++
		r.Bytes += m.Size
		if d.full != m.FullHash {
			r.Findings = append(r.Findings, Finding{
				Path: m.Path, Object: name,
				Err: errors.New("digest mismatch inside the container"),
			})
			continue
		}
		r.clean[[2]string{m.Path, name}] = true
	}
}

// markLost marks only the versions stored in the failed object (DESIGN §5.1).
func (r *VerifyResult) markLost(cat *catalog.Catalog) {
	byPath := make(map[string][]*catalog.Record)
	for _, rec := range cat.OnVolume(r.Volume) {
		byPath[rec.Path] = append(byPath[rec.Path], rec)
		// a split file's marker stays: this pass cannot vouch for fragments on other volumes
		if rec.IsLost() && len(rec.Parts) == 0 && r.clean[[2]string{rec.Path, rec.ReadFrom()}] {
			rec.Lost = nil
			r.Recovered = append(r.Recovered, rec.Path)
		}
	}
	gen := cat.MaxGen()
	for _, f := range r.Findings {
		for _, rec := range byPath[f.Path] {
			if !storedIn(rec, r.Volume, f.Object) {
				continue
			}
			rec.MarkLost(catalog.Lost{
				Gen:    gen,
				Reason: catalog.LostMedia,
				Detail: fmt.Sprintf("%s on %s: %v", f.Object, r.Volume, f.Err),
			})
		}
	}
}

func storedIn(rec *catalog.Record, id, object string) bool {
	for _, p := range rec.Parts {
		if p.Volume == id && p.Object == object {
			return true
		}
	}
	if rec.Volume != id {
		return false
	}
	if rec.Inside() {
		return rec.Container == object
	}
	return rec.Object == object
}

func newestCopies(names []string) (current, superseded []string) {
	newest := make(map[int]int)
	for _, name := range names {
		if gen, n, ok := catalogCopyNumber(name); ok {
			newest[gen] = max(newest[gen], n/catalogCopyBlock)
		}
	}
	for _, name := range names {
		if gen, n, ok := catalogCopyNumber(name); ok && n/catalogCopyBlock < newest[gen] {
			superseded = append(superseded, name)
			continue
		}
		current = append(current, name)
	}
	return current, superseded
}

// checkCatalogCopy reads a copy to the end, where gzip checks its CRC.
func (r *VerifyResult) checkCatalogCopy(ctx context.Context, vol volume.Volume, name, archiveID string) {
	if err := readCatalogCopy(ctx, vol, name, archiveID); err != nil {
		r.Metadata = append(r.Metadata, Finding{Path: name, Object: name, Err: err})
		return
	}
	r.Checked++
}

func readCatalogCopy(ctx context.Context, vol volume.Volume, name, archiveID string) error {
	rc, err := vol.Get(ctx, name)
	if err != nil {
		return err
	}
	defer rc.Close()
	gz, err := gzip.NewReader(rc)
	if err != nil {
		return fmt.Errorf("the volume's own index does not decompress: %w", err)
	}
	defer gz.Close()
	dec := json.NewDecoder(gz)
	var h catalog.Header
	switch err := dec.Decode(&h); {
	case errors.Is(err, io.EOF):
		return errors.New("the volume's own index is empty")
	case err != nil:
		return fmt.Errorf("the volume's own index has no readable header: %w", err)
	case archiveID != "" && h.Archive != archiveID:
		return fmt.Errorf("the volume's own index names archive %s, and this catalog describes %s", h.Archive, archiveID)
	}
	for {
		var rec catalog.Record
		switch err := dec.Decode(&rec); {
		case errors.Is(err, io.EOF):
			return nil
		case err != nil:
			return fmt.Errorf("reading the volume's own index: %w", err)
		}
	}
}

func digest(r io.Reader, n int64) (sampled, full string, err error) {
	h := scan.NewHasher(n)
	if _, err := io.Copy(h, r); err != nil {
		return "", "", err
	}
	return h.Sums()
}

func digestObject(ctx context.Context, vol volume.Volume, name string, size int64) (sampled, full string, err error) {
	rc, err := vol.Get(ctx, name)
	if err != nil {
		return "", "", err
	}
	defer rc.Close()
	return digest(rc, size)
}

type memberDigest struct{ sampled, full string }

func digestContainer(ctx context.Context, vol volume.Volume, name string) (map[string]memberDigest, error) {
	rc, err := vol.Get(ctx, name)
	if err != nil {
		return nil, err
	}
	defer rc.Close()

	out := make(map[string]memberDigest)
	tr := tar.NewReader(rc)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		if _, seen := out[hdr.Name]; seen || hdr.Typeflag != tar.TypeReg { // the first of a repeated name, as restore takes it
			continue
		}
		sampled, full, err := digest(tr, hdr.Size)
		if err != nil {
			return nil, fmt.Errorf("member %s: %w", hdr.Name, err)
		}
		out[hdr.Name] = memberDigest{sampled, full}
	}
}
