package catalog

import (
	"bufio"
	"cmp"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

// Format is bumped only for changes a reader of the previous version could not survive.
const Format = "kura-catalog/1"

const HashKindSample = "sample-1m"

// Record is one version of one path. Field names stay readable: a copy of the
// catalog on every volume is the index someone may read with a text editor.
type Record struct {
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	ModTime int64  `json:"mtime"`
	CTime   int64  `json:"ctime,omitempty"` // ns where ModTime is s (DESIGN §6)
	Inode   uint64 `json:"inode,omitempty"`
	Mode    uint32 `json:"mode,omitempty"`

	Hash     string `json:"hash,omitempty"`
	HashKind string `json:"hash_kind,omitempty"`
	FullHash string `json:"full_hash,omitempty"`

	Volume string `json:"volume,omitempty"`
	// Object is recorded rather than derived from Path: a moved file points its
	// new name at bytes written under the old one. Empty on a split record.
	Object    string `json:"object,omitempty"`
	Container string `json:"container,omitempty"` // the tar holding Object as a member (DESIGN §4)

	Gen        int    `json:"gen,omitempty"`
	DeletedGen int    `json:"deleted_gen,omitempty"` // zero while live (DESIGN §5)
	Lost       *Lost  `json:"lost,omitempty"`
	Parts      []Part `json:"parts,omitempty"` // a file split across volumes
}

const LostMedia = "media"

// Lost marks a version, not a path (DESIGN §5.1).
type Lost struct {
	Gen    int    `json:"gen"`
	Reason string `json:"reason"`
	Detail string `json:"detail,omitempty"`
}

// Part is one fragment of a split file, with its own digest so each volume can
// be verified on its own.
type Part struct {
	Volume string `json:"volume"`
	Object string `json:"object,omitempty"`
	Offset int64  `json:"offset"`
	Length int64  `json:"length"`
	Hash   string `json:"hash,omitempty"`
}

func (r *Record) IsLost() bool { return r.Lost != nil }

// MarkLost keeps the first finding: its detail dates the discovery.
func (r *Record) MarkLost(l Lost) {
	if r.Lost == nil {
		r.Lost = &l
	}
}

// Stat is what a record remembers about the file rather than its content.
type Stat struct {
	ModTime int64  `json:"mtime"`
	CTime   int64  `json:"ctime,omitempty"`
	Inode   uint64 `json:"inode,omitempty"`
	Mode    uint32 `json:"mode,omitempty"`
}

func (r *Record) Stat() Stat {
	return Stat{ModTime: r.ModTime, CTime: r.CTime, Inode: r.Inode, Mode: r.Mode}
}

func (r *Record) SetStat(s Stat) {
	r.ModTime, r.CTime, r.Inode, r.Mode = s.ModTime, s.CTime, s.Inode, s.Mode
}

func (r *Record) Inside() bool { return r.Container != "" }

// ReadFrom is the object a restore asks the volume for.
func (r *Record) ReadFrom() string {
	if r.Container != "" {
		return r.Container
	}
	return r.Object
}

// location is what two versions share when one records a move against the
// other's bytes.
func (r *Record) location() string {
	if len(r.Parts) > 0 {
		return r.Parts[0].Volume + "\x00" + r.Parts[0].Object
	}
	return r.Volume + "\x00" + r.Container + "\x00" + r.Object
}

// Complete reports whether the fragments cover the file. A split record is
// written a volume at a time, and a refused fragment leaves one that does not.
func (r *Record) Complete() bool {
	if len(r.Parts) == 0 {
		return true
	}
	var next int64
	for _, p := range r.Parts { // offset order, kept by mergeParts
		if p.Offset != next {
			return false
		}
		next += p.Length
	}
	return next == r.Size
}

// Volumes is every volume holding part of this record, first appearance first.
func (r *Record) Volumes() []string {
	out := make([]string, 0, 1+len(r.Parts))
	add := func(v string) {
		if v != "" && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	add(r.Volume)
	for _, p := range r.Parts {
		add(p.Volume)
	}
	return out
}

// UsesVolume is Volumes without the allocation: it runs once per record over
// millions. An empty id matches nothing, though a split record's Volume is empty.
func (r *Record) UsesVolume(id string) bool {
	if id == "" {
		return false
	}
	if r.Volume == id {
		return true
	}
	for _, p := range r.Parts {
		if p.Volume == id {
			return true
		}
	}
	return false
}

// Header is the first line of a catalog file.
type Header struct {
	Format     string `json:"_format"`
	Archive    string `json:"archive,omitempty"`
	Generation int    `json:"generation"`

	// Timeline, not the records, says which volumes a generation has written.
	Timeline []GenerationInfo `json:"timeline,omitempty"`
	Volumes  []VolumeInfo     `json:"volumes,omitempty"` // the inventory a scrub schedule reads (DESIGN §8)
}

type VolumeInfo struct {
	ID           string `json:"id"`
	Written      string `json:"written,omitempty"`
	LastVerified string `json:"last_verified,omitempty"`
	Objects      int64  `json:"objects,omitempty"`
	Bytes        int64  `json:"bytes,omitempty"`
}

// Volume returns the inventory entry for id, creating it the first time.
func (h *Header) Volume(id string) *VolumeInfo {
	for i := range h.Volumes {
		if h.Volumes[i].ID == id {
			return &h.Volumes[i]
		}
	}
	h.Volumes = append(h.Volumes, VolumeInfo{ID: id})
	return &h.Volumes[len(h.Volumes)-1]
}

// RecordGeneration dates gen and names its plan, so a later volume of the cycle
// can be held to the same one. volumeID is empty for a generation that needed
// no volume.
func (h *Header) RecordGeneration(gen int, volumeID, planID string) {
	for i := range h.Timeline {
		g := &h.Timeline[i]
		if g.Gen != gen {
			continue
		}
		if volumeID != "" && !slices.Contains(g.Volumes, volumeID) {
			g.Volumes = append(g.Volumes, volumeID)
		}
		return
	}
	g := GenerationInfo{Gen: gen, Written: time.Now().UTC().Format(time.RFC3339), Plan: planID}
	if volumeID != "" {
		g.Volumes = []string{volumeID}
	}
	h.Timeline = append(h.Timeline, g)
}

// InService reports whether this archive has written volume id.
func (h *Header) InService(id string) bool {
	for _, v := range h.Volumes {
		if v.ID == id && v.Written != "" {
			return true
		}
	}
	return false
}

type GenerationInfo struct {
	Gen     int      `json:"gen"`
	Written string   `json:"written"`
	Volumes []string `json:"volumes,omitempty"`
	Plan    string   `json:"plan,omitempty"` // what ties a cycle's volumes together across days of invocations
}

// Catalog is everything ever written to media.
type Catalog struct {
	Header  Header
	Records []*Record
	byPath  map[string][]*Record // every version of a path, generation-ascending
}

func New(recs ...*Record) *Catalog {
	c := &Catalog{byPath: make(map[string][]*Record)}
	c.Add(recs...)
	return c
}

// Add keeps one record per path and generation; split fragments merge into it.
func (c *Catalog) Add(recs ...*Record) {
	for _, r := range recs {
		if into := c.version(r.Path, r.Gen); into != nil {
			// a rerun records its files again: kept twice, one damaged object would count as two losses
			if len(r.Parts) > 0 && len(into.Parts) > 0 {
				into.mergeParts(r.Parts)
			} else {
				*into = *r
			}
			continue
		}
		c.Records = append(c.Records, r)
		versions := c.byPath[r.Path]
		i := sort.Search(len(versions), func(i int) bool { return versions[i].Gen > r.Gen })
		c.byPath[r.Path] = slices.Insert(versions, i, r)
	}
}

// AddNew is idempotent, as it runs on every volume of a generation (DESIGN §5);
// a version pointing at bytes a scrub has since found lost is added lost.
func (c *Catalog) AddNew(recs ...*Record) int {
	if len(recs) == 0 {
		return 0
	}
	lost := make(map[string]*Lost)
	for _, r := range c.Records {
		if r.IsLost() {
			lost[r.location()] = r.Lost
		}
	}
	added := 0
	for _, r := range recs {
		if c.version(r.Path, r.Gen) != nil {
			continue
		}
		if l := lost[r.location()]; l != nil {
			r.MarkLost(*l)
		}
		c.Add(r)
		added++
	}
	return added
}

// Restat refreshes stat data alone, so a chmod -R is re-read once rather than every cycle.
func (c *Catalog) Restat(path string, gen int, s Stat) bool {
	r := c.newest(path, gen)
	if r == nil || r.Stat() == s {
		return false
	}
	r.SetStat(s)
	return true
}

func (c *Catalog) version(path string, g int) *Record {
	for _, v := range c.byPath[path] {
		if v.Gen == g {
			return v
		}
	}
	return nil
}

// mergeParts replaces a fragment at the same offset rather than adding it: a
// resumed write re-reports the pieces it recognises.
func (r *Record) mergeParts(parts []Part) {
	for _, p := range parts {
		if i := slices.IndexFunc(r.Parts, func(q Part) bool { return q.Offset == p.Offset }); i >= 0 {
			r.Parts[i] = p
		} else {
			r.Parts = append(r.Parts, p)
		}
	}
	slices.SortFunc(r.Parts, func(a, b Part) int { return cmp.Compare(a.Offset, b.Offset) })
}

// newest is the most recent version written at or before g; 0 means no limit.
func (c *Catalog) newest(path string, g int) *Record {
	versions := c.byPath[path]
	for i := len(versions) - 1; i >= 0; i-- {
		if g == 0 || versions[i].Gen <= g {
			return versions[i]
		}
	}
	return nil
}

// Lookup returns the current version of a path, if the path still exists, lost
// or not: what to do about a loss differs per caller.
func (c *Catalog) Lookup(path string) (*Record, bool) {
	r := c.newest(path, 0)
	if r == nil || r.DeletedGen != 0 {
		return nil, false
	}
	return r, true
}

func (c *Catalog) Versions(path string) []*Record { return c.byPath[path] }

// Tombstone marks each path's newest version only, and idempotently (DESIGN §5).
func (c *Catalog) Tombstone(paths []string, gen int) int {
	marked := 0
	for _, p := range paths {
		r := c.newest(p, gen)
		if r == nil || r.DeletedGen != 0 {
			continue
		}
		r.DeletedGen = gen
		marked++
	}
	return marked
}

// LiveRecords is one record per path that still exists: deletion detection
// over every record would re-report old deletions forever.
func (c *Catalog) LiveRecords() []*Record {
	out := make([]*Record, 0, len(c.byPath))
	for path := range c.byPath {
		if r, ok := c.Lookup(path); ok {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// At is the tree as of the end of generation g. Lost versions stay in: the
// bytes are gone now, for any g (DESIGN §5.1).
func (c *Catalog) At(g int) []*Record {
	out := make([]*Record, 0, len(c.byPath))
	for path := range c.byPath {
		// newest first, deletion second: in one pass an older version would resurface a removed path
		r := c.newest(path, g)
		if r != nil && (r.DeletedGen == 0 || r.DeletedGen > g) {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// OnVolume is every record with bytes on the volume, superseded and tombstoned
// versions included: those are still the answer for a restore of their time.
func (c *Catalog) OnVolume(id string) []*Record {
	var out []*Record
	for _, r := range c.Records {
		if r.UsesVolume(id) {
			out = append(out, r)
		}
	}
	sortRecords(out)
	return out
}

func (c *Catalog) MaxGen() int {
	g := c.Header.Generation
	for _, r := range c.Records {
		g = max(g, r.Gen)
	}
	return g
}

func (c *Catalog) index() {
	c.byPath = make(map[string][]*Record, len(c.Records))
	for _, r := range c.Records {
		c.byPath[r.Path] = append(c.byPath[r.Path], r)
	}
	for _, versions := range c.byPath {
		sort.Slice(versions, func(i, j int) bool { return versions[i].Gen < versions[j].Gen })
	}
}

var errNoHeader = errors.New("catalog: no header line")

func readHeader(dec *json.Decoder, h *Header) error {
	switch err := dec.Decode(h); {
	case errors.Is(err, io.EOF):
		return errNoHeader
	case err != nil:
		return fmt.Errorf("catalog header: %w", err)
	case h.Format == "": // the first line is a record
		return errNoHeader
	case h.Format != Format:
		return fmt.Errorf("catalog format %q, this build understands %q", h.Format, Format)
	}
	return nil
}

// Load reads a catalog. A missing file is the first generation's empty one.
func Load(path string) (*Catalog, error) {
	c := New()
	err := ReadFile(path, func(r io.Reader) error {
		dec := json.NewDecoder(r)
		if err := readHeader(dec, &c.Header); err != nil {
			return err
		}
		for {
			rec := new(Record)
			switch err := dec.Decode(rec); {
			case errors.Is(err, io.EOF):
				return nil
			case err != nil:
				return fmt.Errorf("catalog record %d: %w", len(c.Records)+1, err)
			}
			c.Records = append(c.Records, rec)
		}
	})
	if errors.Is(err, fs.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	c.index()
	return c, nil
}

// ReadHeader skips the records: Load is 1.16 GB of heap and six seconds at the
// real archive's 1.66 M paths.
func ReadHeader(path string) (Header, error) {
	var h Header
	err := ReadFile(path, func(r io.Reader) error { return readHeader(json.NewDecoder(r), &h) })
	return h, err
}

func Write(path string, h Header, recs []*Record) error {
	return WriteFile(path, func(w io.Writer) error { return Encode(w, h, recs) })
}

// Encode emits path-ordered JSONL, so copies diff by hand.
func Encode(w io.Writer, h Header, recs []*Record) error {
	h.Format = Format
	sorted := append([]*Record(nil), recs...)
	sortRecords(sorted)
	enc := json.NewEncoder(w)
	if err := enc.Encode(h); err != nil {
		return err
	}
	for _, r := range sorted {
		if err := enc.Encode(r); err != nil {
			return err
		}
	}
	return nil
}

// WriteFile replaces path whole or not at all, gzipped when it ends in .gz.
func WriteFile(path string, write func(io.Writer) error) (err error) {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp*") // 0600 stays: these files name every path (DESIGN §3.2)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			tmp.Close()
			os.Remove(tmp.Name())
		}
	}()
	bw := bufio.NewWriterSize(tmp, 1<<20)
	if strings.HasSuffix(path, ".gz") {
		gz := gzip.NewWriter(bw)
		if err = write(gz); err == nil {
			err = gz.Close()
		}
	} else {
		err = write(bw)
	}
	if err != nil {
		return err
	}
	if err = bw.Flush(); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	if err = os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync() // or the rename itself may not survive a power cut
}

// ReadFile hands read what WriteFile wrote.
func ReadFile(path string, read func(io.Reader) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if !strings.HasSuffix(path, ".gz") {
		return read(bufio.NewReader(f))
	}
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	return read(gz)
}

// sortRecords orders by path, then generation: the order a catalog is written in.
func sortRecords(recs []*Record) {
	sort.Slice(recs, func(i, j int) bool {
		if recs[i].Path != recs[j].Path {
			return recs[i].Path < recs[j].Path
		}
		return recs[i].Gen < recs[j].Gen
	})
}
