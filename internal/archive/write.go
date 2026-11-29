package archive

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"kura/internal/catalog"
	"kura/internal/plan"
	"kura/internal/scan"
	"kura/internal/volume"
)

const CatalogCopies = 2

type Options struct {
	Archive    string
	Generation int
	Plan       string // what the timeline and a checkpoint bind this volume to
	StageDir   string // where a container is built: Put needs its size up front

	Pause  func() bool // polled between objects: one left half-written burns its name (DESIGN §11.1)
	Resume *Checkpoint // what a paused run vouches for, taken on trust

	OnStart   func(name string, size int64)
	OnObject  func(name string, size int64)
	OnProblem func(path string, err error)
}

type Result struct {
	Volume     string
	Records    []*catalog.Record
	Bytes      int64
	Objects    int
	Containers int
	Resumed    int // read back after a crash
	Adopted    int // taken from a pause's checkpoint unread

	Checkpoint *Checkpoint // set on a pause, which commits nothing to the catalog: persist this instead

	ResumeNotes []string  // what a resume would not take on trust, and why
	Problems    []Problem // left out of the records, so the next cycle writes them
}

type Problem struct {
	Path string
	Err  error
}

// Unless Write pauses, cat takes the records and goes onto the volume as its index.
func Write(ctx context.Context, vol volume.Volume, pv *plan.Volume, cat *catalog.Catalog, opt Options) (*Result, error) {
	// before Reconcile, which is what stamps a blank cartridge
	if err := freeToStamp(ctx, vol, cat, pv.ID, opt); err != nil {
		return nil, err
	}
	h, err := Reconcile(ctx, vol, opt.Archive, pv.ID, opt.Generation)
	if err != nil {
		return nil, err
	}
	present, err := existing(ctx, vol)
	if err != nil {
		return nil, err
	}

	w := &writer{
		vol:       vol,
		id:        h.Volume,
		opt:       opt,
		cat:       cat,
		present:   present,
		claimed:   claimedObjects(cat, h.Volume),
		paused:    make(map[string]Placed),
		problemAt: make(map[string]int),
		res:       &Result{Volume: h.Volume},
	}

	// another volume's checkpoint is not stale: it is left for that volume's write
	if opt.Resume.Describes(opt.Archive, opt.Plan, opt.Generation, h.Volume) {
		for _, pl := range opt.Resume.Objects {
			if _, on := present[pl.Object]; on { // absent never landed: Put is atomic
				w.paused[pl.Object] = pl
			}
		}
		for _, pr := range opt.Resume.Problems {
			w.problemAt[pr.Path] = len(w.res.Problems)
			w.res.Problems = append(w.res.Problems, Problem{Path: pr.Path, Err: errors.New(pr.Err)})
		}
	} else if opt.Resume != nil {
		w.res.ResumeNotes = []string{fmt.Sprintf(
			"the paused write in this workdir is volume %s of generation %d, not %s of %d; leaving it alone",
			opt.Resume.Volume, opt.Resume.Generation, h.Volume, opt.Generation)}
	}

	// a name an earlier generation holds fails the volume, so that is settled
	// before anything lands that no record would index
	for _, e := range pv.Entries {
		name := dataObjectName(e.Path)
		switch {
		case e.Container != "":
			continue
		case e.Split():
			name = fragmentObjectName(e.Path, e.Part)
		}
		if _, on := w.present[name]; on {
			if err := w.taken(name, e.Path); err != nil {
				return nil, err
			}
		}
	}

	containers := make(map[string][]plan.Entry) // collected so each tar is built in one pass
	paused := false
	for _, e := range pv.Entries {
		if w.asked() {
			paused = true
			break
		}
		switch {
		case e.Split():
			if err := w.fragment(ctx, e); err != nil {
				return nil, err
			}
		case e.Container != "":
			containers[e.Container] = append(containers[e.Container], e)
		default:
			if err := w.object(ctx, e); err != nil {
				return nil, err
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(containers)) {
		if paused || w.asked() {
			paused = true
			break
		}
		if err := w.container(ctx, name, containers[name]); err != nil {
			return nil, err
		}
	}

	if paused {
		// synced before the checkpoint vouches for it, and no catalog in either place:
		// the records live in the checkpoint until the volume is done (DESIGN §11.1)
		if err := vol.Sync(ctx); err != nil {
			return nil, fmt.Errorf("syncing %s: %w", w.id, err)
		}
		w.res.Checkpoint = w.checkpoint(len(pv.Entries) - w.done)
		return w.res, nil
	}

	// into the catalog before it goes onto the volume, so the copy there describes it
	cat.Add(w.res.Records...)
	cat.Header.Generation = max(cat.Header.Generation, opt.Generation)
	cat.Header.RecordGeneration(opt.Generation, w.id, opt.Plan)
	info := cat.Header.Volume(w.id)
	if info.Written == "" {
		info.Written = time.Now().UTC().Format(time.RFC3339)
	}
	info.Objects, info.Bytes = w.held()

	if err := w.writeCatalog(ctx, cat); err != nil {
		return nil, err
	}
	if err := vol.Sync(ctx); err != nil { // the point the volume becomes safe to eject
		return nil, fmt.Errorf("syncing %s: %w", w.id, err)
	}
	return w.res, nil
}

type writer struct {
	vol volume.Volume
	id  string
	opt Options
	cat *catalog.Catalog // consulted, not added to, until the volume is done

	present map[string]int64  // what was on the volume at the start, by size
	claimed map[string]int    // object name to the generation that wrote it: names carry none
	paused  map[string]Placed // what a pause placed that is still on the medium

	res       *Result
	problemAt map[string]int // a file failing before and after a pause is named once

	placed []Placed // what a checkpoint would vouch for, in order
	done   int      // plan entries accounted for, however
}

func (w *writer) asked() bool { return w.opt.Pause != nil && w.opt.Pause() }

// fromPause adopts an object a pause placed, or reports its files; it never
// reads one back (DESIGN §11.1). False means the pause said nothing about it.
func (w *writer) fromPause(name string, files ...plan.Entry) bool {
	pl, ok := w.paused[name]
	if !ok {
		return false
	}
	why := ""
	if size := w.present[name]; size != pl.Stored {
		why = fmt.Sprintf("%d bytes on %s, the pause recorded %d", size, w.id, pl.Stored)
	} else if bad := changedSource(pl.Sources); bad != "" {
		why = bad
	} else if missing := w.uncovered(pl, files); missing != "" {
		why = fmt.Sprintf("the pause did not record %s, which the plan puts in it", missing)
	}
	if why == "" {
		w.res.Adopted++
		w.kept(name, pl.Stored, pl.Records, pl.Sources)
		return true
	}
	w.res.ResumeNotes = append(w.res.ResumeNotes, fmt.Sprintf("%s: %s", name, why))
	for _, e := range files {
		w.problem(e.Path, fmt.Errorf("a pause placed %s and it can no longer be vouched for: %s", name, why))
	}
	return true
}

func changedSource(sources []Source) string {
	for _, s := range sources {
		if err := s.unchanged(); err != nil {
			return fmt.Sprintf("%s %v", s.Path, err)
		}
	}
	return ""
}

// uncovered skips a file the pause already reported unreadable: that one is not missing.
func (w *writer) uncovered(pl Placed, files []plan.Entry) string {
	have := make(map[string]bool, len(pl.Records))
	for _, rec := range pl.Records {
		have[rec.Path] = true
	}
	for _, e := range files {
		if _, known := w.problemAt[e.Path]; !have[e.Path] && !known {
			return e.Path
		}
	}
	return ""
}

// Nil sources keep the object out of any checkpoint, so a resume reads it back.
func (w *writer) kept(name string, stored int64, recs []*catalog.Record, sources []Source) {
	if sources != nil {
		w.placed = append(w.placed, Placed{Object: name, Stored: stored, Records: recs, Sources: sources})
	}
	w.res.Records = append(w.res.Records, recs...)
}

func (w *writer) starting(name string, size int64) {
	if w.opt.OnStart != nil {
		w.opt.OnStart(name, size)
	}
}

// freeToStamp refuses to stamp an ID already in service, which Reconcile cannot
// see. A paused volume is in its checkpoint, not yet in the inventory.
func freeToStamp(ctx context.Context, vol volume.Volume, cat *catalog.Catalog, want string, opt Options) error {
	id, err := VolumeIDOn(ctx, vol)
	if err != nil || id != "" {
		return err
	}
	if opt.Resume.Describes(opt.Archive, opt.Plan, opt.Generation, want) {
		return fmt.Errorf("the plan calls this blank cartridge %s, but %s was paused at %s with %d objects on another cartridge: "+
			"load that one to finish it. Stamping this one too would leave two cartridges answering to %s",
			want, want, opt.Resume.Paused, len(opt.Resume.Objects), want)
	}
	for _, v := range cat.Header.Volumes {
		if v.ID != want || v.Written == "" {
			continue
		}
		return fmt.Errorf("the plan calls this blank cartridge %s, but the archive already has a volume %s, written %s: "+
			"two cartridges answering to one ID cannot be told apart afterwards, so this one is not stamped. "+
			"Re-plan, or load %s", want, want, v.Written, want)
	}
	return nil
}

// claimedObjects keeps the earliest generation per name: a moved file's later
// record points at the same bytes, but the name is the placing cycle's.
func claimedObjects(cat *catalog.Catalog, id string) map[string]int {
	out := make(map[string]int)
	claim := func(name string, gen int) {
		if name == "" {
			return
		}
		if g, seen := out[name]; !seen || gen < g {
			out[name] = gen
		}
	}
	for _, rec := range cat.OnVolume(id) {
		for _, p := range rec.Parts {
			if p.Volume == id {
				claim(p.Object, rec.Gen)
			}
		}
		switch {
		case rec.Volume != id:
		case rec.Inside():
			claim(rec.Container, rec.Gen)
		case len(rec.Parts) == 0:
			claim(rec.Object, rec.Gen)
		}
	}
	return out
}

// taken fails the volume, not the file: there is no second name for a corrected copy.
func (w *writer) taken(name, path string) error {
	g, ok := w.claimed[name]
	if !ok || g == 0 || g >= w.opt.Generation {
		return nil
	}
	return fmt.Errorf("%s on %s was written at generation %d and this run is generation %d: "+
		"an object is named after its path alone, so one cartridge cannot hold both versions of %s. "+
		"This volume ID has been reused across generations; re-plan so generation %d gets a cartridge of its own",
		name, w.id, g, w.opt.Generation, path, w.opt.Generation)
}

func sourceDigest(e plan.Entry) (os.FileInfo, string, error) {
	src, info, err := openSource(e)
	if err != nil {
		return nil, "", err
	}
	defer src.Close()

	h := scan.NewHasher(e.Size)
	if _, err := io.Copy(h, io.LimitReader(src, e.Size)); err != nil {
		return nil, "", err
	}
	_, full, err := h.Sums()
	return info, full, err
}

func existing(ctx context.Context, vol volume.Volume) (map[string]int64, error) {
	objs, err := vol.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]int64, len(objs))
	for _, o := range objs {
		out[o.Name] = o.Size
	}
	return out, nil
}

// held counts what was on the medium rather than adding up runs, so a rerun or
// a crash's unrecorded container counts once.
func (w *writer) held() (objects, stored int64) {
	for name, size := range w.present {
		if strings.HasPrefix(name, dataPrefix) || strings.HasPrefix(name, containerPrefix) {
			objects++
			stored += size
		}
	}
	return objects + int64(w.res.Objects+w.res.Containers), stored + w.res.Bytes
}

func (w *writer) object(ctx context.Context, e plan.Entry) error {
	name := dataObjectName(e.Path)
	w.done++

	if w.fromPause(name, e) {
		return nil
	}
	if _, done := w.present[name]; done {
		if rec, src := w.resumeObject(ctx, e, name); rec != nil {
			w.kept(name, w.present[name], []*catalog.Record{rec}, []Source{src})
			w.res.Resumed++
		}
		return nil
	}

	src, info, err := openSource(e)
	if err != nil {
		w.problem(e.Path, err)
		return nil
	}
	defer src.Close()

	w.starting(name, e.Size)
	h := scan.NewHasher(e.Size)
	if err := w.put(ctx, name, e.Size, io.TeeReader(src, h)); err != nil {
		if errors.Is(err, volume.ErrVolumeFull) { // despite the plan: stop rather than scatter the rest
			return fmt.Errorf("%s: %w", e.Path, err)
		}
		w.problem(e.Path, err)
		return nil
	}
	sampled, full, err := h.Sums()
	if err != nil {
		w.problem(e.Path, err)
		return nil
	}

	w.res.Objects++
	w.res.Bytes += e.Size
	w.kept(name, e.Size,
		[]*catalog.Record{w.record(e, info, name, "", sampled, full)},
		[]Source{sourceOf(e.ReadFrom(), info)})
	return nil
}

// resumeObject, the crash path, reads the source too: a power cut leaves objects
// zero-filled, and those read back fine (DESIGN §11.1).
func (w *writer) resumeObject(ctx context.Context, e plan.Entry, name string) (*catalog.Record, Source) {
	if w.present[name] != e.Size {
		w.problem(e.Path, fmt.Errorf("%s on %s is %d bytes, the plan says %d", name, w.id, w.present[name], e.Size))
		return nil, Source{}
	}
	info, want, err := sourceDigest(e)
	if err != nil {
		w.problem(e.Path, err)
		return nil, Source{}
	}
	sampled, full, err := digestObject(ctx, w.vol, name, e.Size)
	if err != nil {
		w.problem(e.Path, fmt.Errorf("re-reading a resumed object: %w", err))
		return nil, Source{}
	}
	if full != want {
		w.problem(e.Path, fmt.Errorf("%s on %s is not what %s holds now", name, w.id, e.ReadFrom()))
		return nil, Source{}
	}
	return w.record(e, info, name, "", sampled, full), sourceOf(e.ReadFrom(), info)
}

func (w *writer) container(ctx context.Context, name string, files []plan.Entry) error {
	w.done += len(files)

	if w.fromPause(name, files...) {
		return nil
	}
	if _, done := w.present[name]; done {
		return w.resumeContainer(ctx, name, files)
	}

	w.starting(name, sourceBytes(files)) // before staging, which is most of the work; the size is an estimate

	stage, err := os.CreateTemp(w.opt.StageDir, "kura-container-*.tar")
	if err != nil {
		return err
	}
	defer os.Remove(stage.Name())
	defer stage.Close()

	tw := tar.NewWriter(stage)
	type member struct {
		entry   plan.Entry
		info    os.FileInfo
		sampled string
		full    string
	}
	var members []member

	for _, e := range files {
		src, info, err := openSource(e)
		if err != nil { // one file, not the container
			w.problem(e.Path, err)
			continue
		}
		if err := tw.Flush(); err != nil { // a block boundary to cut back to if this source fails
			src.Close()
			return err
		}
		start, err := stage.Seek(0, io.SeekCurrent)
		if err != nil {
			src.Close()
			return err
		}
		if err := tw.WriteHeader(plan.MemberHeader(plan.StoredName(e.Path), e.Size, info.Mode(), info.ModTime())); err != nil {
			src.Close()
			return err
		}
		h := scan.NewHasher(e.Size)
		r := &sourceReader{r: io.LimitReader(src, e.Size)}
		n, err := io.Copy(tw, io.TeeReader(r, h))
		src.Close()
		if err != nil && r.err == nil {
			return err
		}
		if err == nil && n != e.Size {
			err = fmt.Errorf("changed while being read: %d of %d bytes", n, e.Size)
		}
		if err != nil {
			w.problem(e.Path, err)
			if err := stage.Truncate(start); err != nil {
				return err
			}
			if _, err := stage.Seek(start, io.SeekStart); err != nil {
				return err
			}
			tw = tar.NewWriter(stage)
			continue
		}
		sampled, full, err := h.Sums()
		if err != nil {
			return fmt.Errorf("%s: %w", e.Path, err)
		}
		members = append(members, member{e, info, sampled, full})
	}
	if err := tw.Close(); err != nil {
		return err
	}
	if len(members) == 0 {
		return nil
	}

	size, err := stage.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	if _, err := stage.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := w.put(ctx, name, size, stage); err != nil {
		if errors.Is(err, volume.ErrVolumeFull) {
			return fmt.Errorf("%s: %w", name, err)
		}
		for _, m := range members {
			w.problem(m.entry.Path, fmt.Errorf("placing container %s: %w", name, err))
		}
		return nil
	}

	w.res.Containers++
	w.res.Bytes += size
	recs := make([]*catalog.Record, 0, len(members))
	sources := make([]Source, 0, len(members))
	for _, m := range members {
		recs = append(recs, w.record(m.entry, m.info, plan.StoredName(m.entry.Path), name, m.sampled, m.full))
		sources = append(sources, sourceOf(m.entry.ReadFrom(), m.info))
	}
	w.kept(name, size, recs, sources)
	return nil
}

func (w *writer) resumeContainer(ctx context.Context, name string, files []plan.Entry) error {
	digests, err := digestContainer(ctx, w.vol, name)
	if err != nil {
		for _, e := range files {
			w.problem(e.Path, fmt.Errorf("re-reading container %s on %s: %w", name, w.id, err))
		}
		w.res.Resumed++
		return nil
	}
	var recs []*catalog.Record
	sources := make([]Source, 0, len(files))
	vouch := true
	for _, e := range files {
		d, ok := digests[plan.StoredName(e.Path)]
		if !ok {
			if _, known := w.problemAt[e.Path]; known { // a pause reported it unreadable
				continue
			}
			// one file's problem, not the cartridge's: a zero-filled container reads as an empty tar
			w.problem(e.Path, fmt.Errorf("container %s on %s does not hold %s", name, w.id, e.Path))
			vouch = false
			continue
		}
		info, want, err := sourceDigest(e)
		if err != nil {
			w.problem(e.Path, err)
			vouch = false // nothing can say the rest still matches the tree
			continue
		}
		if d.full != want {
			w.problem(e.Path, fmt.Errorf("the copy of %s inside %s on %s is not what the file holds now", e.Path, name, w.id))
			continue
		}
		recs = append(recs, w.record(e, info, plan.StoredName(e.Path), name, d.sampled, d.full))
		sources = append(sources, sourceOf(e.ReadFrom(), info))
	}
	if !vouch {
		sources = nil
	}
	w.kept(name, w.present[name], recs, sources)
	w.res.Resumed++
	return nil
}

// fragment's record carries only this volume's part; the catalog merges the rest.
func (w *writer) fragment(ctx context.Context, e plan.Entry) error {
	name := fragmentObjectName(e.Path, e.Part)
	w.done++

	if w.fromPause(name, e) {
		return nil
	}
	f, err := os.Open(e.ReadFrom())
	if err != nil {
		w.problem(e.Path, err)
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		w.problem(e.Path, err)
		return nil
	}
	if info.Size() != e.FileSize {
		w.problem(e.Path, fmt.Errorf("changed since planning: %d bytes now, %d when planned", info.Size(), e.FileSize))
		return nil
	}
	if err := w.sameVersion(e, info); err != nil {
		w.problem(e.Path, err)
		return nil
	}

	rec := &catalog.Record{
		Path:    e.Path,
		Size:    e.FileSize,
		ModTime: info.ModTime().Unix(),
		Mode:    uint32(info.Mode().Perm()),
		Gen:     w.opt.Generation,
	}
	stamp(rec, info)
	part := catalog.Part{Volume: w.id, Object: name, Offset: e.Offset, Length: e.Size}

	if _, done := w.present[name]; done {
		want, err := rangeDigest(f, e.Offset, e.Size)
		if err != nil {
			w.problem(e.Path, err)
			return nil
		}
		_, full, err := digestObject(ctx, w.vol, name, e.Size)
		if err != nil {
			w.problem(e.Path, fmt.Errorf("re-reading resumed fragment %s: %w", name, err))
			return nil
		}
		if full != want {
			w.problem(e.Path, fmt.Errorf("%s on %s is not the bytes %s holds at offset %d now", name, w.id, e.ReadFrom(), e.Offset))
			return nil
		}
		part.Hash = full
		rec.Parts = []catalog.Part{part}
		w.kept(name, w.present[name], []*catalog.Record{rec}, []Source{sourceOf(e.ReadFrom(), info)})
		w.res.Resumed++
		return nil
	}

	if _, err := f.Seek(e.Offset, io.SeekStart); err != nil {
		w.problem(e.Path, err)
		return nil
	}
	w.starting(name, e.Size)
	h := scan.NewHasher(e.Size)
	if err := w.put(ctx, name, e.Size, io.TeeReader(io.LimitReader(f, e.Size), h)); err != nil {
		if errors.Is(err, volume.ErrVolumeFull) {
			return fmt.Errorf("%s part %d: %w", e.Path, e.Part, err)
		}
		w.problem(e.Path, err)
		return nil
	}
	_, full, err := h.Sums()
	if err != nil {
		w.problem(e.Path, err)
		return nil
	}
	part.Hash = full
	rec.Parts = []catalog.Part{part}
	w.res.Objects++
	w.res.Bytes += e.Size
	w.kept(name, e.Size, []*catalog.Record{rec}, []Source{sourceOf(e.ReadFrom(), info)})
	return nil
}

// sameVersion holds a fragment to its file's first one: each digests only its own
// range, so a rewrite between cartridges restores as a splice that verify passes.
func (w *writer) sameVersion(e plan.Entry, info os.FileInfo) error {
	first := w.firstFragment(e.Path)
	if first == nil {
		return nil
	}
	changed := func(what string, was, now any) error {
		return fmt.Errorf("%s changed between the cartridges holding its pieces (%s was %v, now %v): "+
			"the parts already written are of the other version", e.Path, what, was, now)
	}
	ctime, ino := ctimeInode(info)
	switch {
	case first.Size != info.Size():
		return changed("size", first.Size, info.Size())
	case first.ModTime != info.ModTime().Unix():
		return changed("mtime", first.ModTime, info.ModTime().Unix())
	case first.CTime != ctime:
		return changed("ctime", first.CTime, ctime)
	case first.Inode != ino:
		return changed("inode", first.Inode, ino)
	}
	return nil
}

func (w *writer) firstFragment(path string) *catalog.Record {
	for _, rec := range w.res.Records {
		if rec.Path == path && len(rec.Parts) > 0 {
			return rec
		}
	}
	for _, rec := range w.cat.Versions(path) {
		if rec.Gen == w.opt.Generation && len(rec.Parts) > 0 {
			return rec
		}
	}
	return nil
}

func rangeDigest(f *os.File, offset, length int64) (string, error) {
	_, full, err := digest(io.NewSectionReader(f, offset, length), length)
	return full, err
}

// record takes its stat data from the file as read, not from the plan: a stale
// ctime would make the next cycle read it again for nothing.
func (w *writer) record(e plan.Entry, info os.FileInfo, object, container, sampled, full string) *catalog.Record {
	rec := &catalog.Record{
		Path:      e.Path,
		Size:      e.Size,
		ModTime:   info.ModTime().Unix(),
		Mode:      uint32(info.Mode().Perm()),
		Hash:      sampled,
		HashKind:  catalog.HashKindSample,
		FullHash:  full,
		Volume:    w.id,
		Object:    object,
		Container: container,
		Gen:       w.opt.Generation,
	}
	stamp(rec, info)
	return rec
}

// stamp copies ctime and inode, without which the change check is mtime alone (DESIGN §6).
func stamp(rec *catalog.Record, info os.FileInfo) {
	rec.CTime, rec.Inode = ctimeInode(info)
}

func (w *writer) put(ctx context.Context, name string, size int64, r io.Reader) error {
	if err := w.vol.Put(ctx, name, size, r); err != nil {
		return err
	}
	if w.opt.OnObject != nil {
		w.opt.OnObject(name, size)
	}
	return nil
}

func (w *writer) problem(path string, err error) {
	if at, seen := w.problemAt[path]; seen {
		w.res.Problems[at].Err = err
	} else {
		w.problemAt[path] = len(w.res.Problems)
		w.res.Problems = append(w.res.Problems, Problem{Path: path, Err: err})
	}
	if w.opt.OnProblem != nil {
		w.opt.OnProblem(path, err)
	}
}

// writeCatalog places the index, more than once (DESIGN §8.1a).
func (w *writer) writeCatalog(ctx context.Context, cat *catalog.Catalog) error {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if err := catalog.Encode(gz, cat.Header, cat.Records); err != nil {
		return err
	}
	if err := gz.Close(); err != nil {
		return err
	}
	b := buf.Bytes()

	// fresh names: a taken one may be zero-filled by a power cut, or stale after a rerun
	first := w.nextCatalogCopy()
	if first+CatalogCopies > maxCatalogCopies {
		return fmt.Errorf("volume %s already carries catalog copies from %d writes of generation %d, which is as many as the name can number",
			w.id, first/catalogCopyBlock, w.opt.Generation)
	}
	for i := range CatalogCopies {
		name := catalogObjectName(w.opt.Generation, first+i)
		if err := w.vol.Put(ctx, name, int64(len(b)), bytes.NewReader(b)); err != nil {
			return fmt.Errorf("writing %s: %w", name, err)
		}
	}
	return nil
}

func (w *writer) nextCatalogCopy() int {
	next := 0
	for n := range maxCatalogCopies {
		if _, taken := w.present[catalogObjectName(w.opt.Generation, n)]; taken {
			next = (n/catalogCopyBlock + 1) * catalogCopyBlock
		}
	}
	return next
}

const maxCatalogCopies = 1000 // three digits in the name: ten writes of a generation to one volume

// openSource refuses a file whose size changed since planning: Put would reject
// it anyway, less plainly.
func openSource(e plan.Entry) (*os.File, os.FileInfo, error) {
	src, err := os.Open(e.ReadFrom())
	if err != nil {
		return nil, nil, err
	}
	info, err := src.Stat()
	if err != nil {
		src.Close()
		return nil, nil, err
	}
	if info.Size() != e.Size {
		src.Close()
		return nil, nil, fmt.Errorf("changed since planning: %d bytes now, %d when planned", info.Size(), e.Size)
	}
	return src, info, nil
}

// sourceReader keeps a source's read error, so a failed copy is put down to
// the file rather than to the staging disk.
type sourceReader struct {
	r   io.Reader
	err error
}

func (s *sourceReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if err != nil && err != io.EOF {
		s.err = err
	}
	return n, err
}

func sourceBytes(files []plan.Entry) int64 {
	var n int64
	for _, e := range files {
		n += e.Size
	}
	return n
}
