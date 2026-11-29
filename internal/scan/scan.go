package scan

import (
	"bufio"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
)

// Root is a directory to walk, recorded under As when it is a snapshot (DESIGN §7).
type Root struct {
	Scan string // where to read from
	As   string // what to call it in the catalog; empty means the same as Scan
}

func (r Root) Canonical() string {
	if r.As != "" {
		return r.As
	}
	return r.Scan
}

func (r Root) rewrite(path string) string {
	if r.As == "" {
		return path
	}
	return filepath.Join(r.As, strings.TrimPrefix(path, r.Scan))
}

// ParseRoot accepts "path" or "path=canonical".
func ParseRoot(s string) (Root, error) {
	scan, as, found := strings.Cut(s, "=")
	scan = strings.TrimSpace(scan)
	if scan == "" {
		return Root{}, fmt.Errorf("empty root")
	}
	if !filepath.IsAbs(scan) {
		return Root{}, fmt.Errorf("%q: a root must be an absolute path", s)
	}
	r := Root{Scan: filepath.Clean(scan)}
	if found {
		as = strings.TrimSpace(as)
		if as == "" {
			return Root{}, fmt.Errorf("%q: empty canonical path after =", s)
		}
		if !filepath.IsAbs(as) {
			return Root{}, fmt.Errorf("%q: the path to record it under must be absolute", s)
		}
		r.As = filepath.Clean(as)
	}
	return r, nil
}

type File struct {
	Path string // canonical: the file's identity in the catalog
	Real string // where the bytes are, when not Path; open through OpenPath

	Size    int64
	ModTime int64
	CTime   int64 // ns where ModTime is s (DESIGN §6)

	Mode fs.FileMode
	Ino  uint64

	HardLinkTo string // the earlier path holding the same inode
	Unreadable bool   // unknown, not absent: Diff must not tombstone what is beneath it
}

// IsRegular reports whether the entry carries data that must be written.
func (f *File) IsRegular() bool { return f.Mode.IsRegular() && f.HardLinkTo == "" && !f.Unreadable }

func (f *File) OpenPath() string {
	if f.Real != "" {
		return f.Real
	}
	return f.Path
}

// Excluder patterns: a rooted literal path excludes its subtree, a rooted glob
// matches the full path, anything else matches the basename.
type Excluder struct {
	prefixes []string
	globs    []string
	names    []string
}

var VCSPatterns = []string{".git", ".svn", ".hg", ".bzr", "CVS", ".gitignore", ".gitattributes"}

func NewExcluder(patterns []string) *Excluder {
	e := new(Excluder)
	for _, p := range patterns {
		p = strings.TrimSpace(p)
		if p == "" || strings.HasPrefix(p, "#") {
			continue
		}
		switch {
		case strings.HasPrefix(p, "/") && !hasMeta(p):
			e.prefixes = append(e.prefixes, filepath.Clean(p))
		case strings.HasPrefix(p, "/"):
			e.globs = append(e.globs, filepath.Clean(p))
		default:
			e.names = append(e.names, p)
		}
	}
	return e
}

func hasMeta(s string) bool { return strings.ContainsAny(s, "*?[") }

func (e *Excluder) Match(path string) bool {
	for _, p := range e.prefixes {
		if path == p || strings.HasPrefix(path, p+"/") {
			return true
		}
	}
	for _, g := range e.globs {
		if ok, _ := filepath.Match(g, path); ok {
			return true
		}
	}
	base := filepath.Base(path)
	for _, n := range e.names {
		if ok, _ := filepath.Match(n, base); ok {
			return true
		}
	}
	return false
}

// LoadPatterns refuses a line the Excluder would read as something other than
// it says, which would exclude more or less than asked, silently.
func LoadPatterns(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var out []string
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		if err := checkPattern(strings.TrimSpace(sc.Text())); err != nil {
			return nil, fmt.Errorf("%s:%d: %w", path, n, err)
		}
		out = append(out, sc.Text())
	}
	return out, sc.Err()
}

func checkPattern(p string) error {
	switch {
	case p == "" || strings.HasPrefix(p, "#"):
		return nil
	case strings.HasPrefix(p, "!"):
		return fmt.Errorf("%q: there is no negation, every pattern excludes", p)
	case !strings.HasPrefix(p, "/") && strings.Contains(p, "/"):
		return fmt.Errorf("%q: a pattern without a leading / is matched against names, and no name holds a /", p)
	}
	if _, err := filepath.Match(p, ""); err != nil {
		return fmt.Errorf("%q: %w", p, err)
	}
	return nil
}

type Stats struct {
	Files     int64
	Bytes     int64
	Dirs      int64
	Symlinks  int64
	HardLinks int64
	Excluded  int64
	Errors    int64

	SkippedRoots []string // covered by another root
}

// dedupeRoots drops any root another covers. Symlinks are resolved for the
// comparison only: the path recorded stays the one asked for.
func dedupeRoots(roots []Root) (kept []Root, dropped []string) {
	type entry struct {
		root     Root
		resolved string
	}

	seen := make(map[string]bool)
	var cleaned []entry
	for _, r := range roots {
		r.Scan = filepath.Clean(r.Scan)
		resolved, err := filepath.EvalSymlinks(r.Scan)
		if err != nil {
			resolved = r.Scan // unreadable roots surface during the walk
		}
		if seen[resolved] {
			dropped = append(dropped, r.Scan)
			continue
		}
		seen[resolved] = true
		cleaned = append(cleaned, entry{r, resolved})
	}

	sort.Slice(cleaned, func(i, j int) bool { return cleaned[i].resolved < cleaned[j].resolved }) // parents first

	var keptResolved []string
	for _, e := range cleaned {
		covered := false
		for _, k := range keptResolved {
			if e.resolved == k || strings.HasPrefix(e.resolved, k+"/") {
				covered = true
				break
			}
		}
		if covered {
			dropped = append(dropped, e.root.Scan)
			continue
		}
		keptResolved = append(keptResolved, e.resolved)
		kept = append(kept, e.root)
	}
	return kept, dropped
}

// openRoot follows a symlinked root, which WalkDir would record as a link and
// never enter.
func openRoot(r Root) (Root, error) {
	fi, err := os.Lstat(r.Scan)
	if err != nil {
		return r, fmt.Errorf("root %s: %w", r.Scan, err)
	}
	if fi.Mode()&fs.ModeSymlink == 0 {
		return r, nil
	}
	target, err := filepath.EvalSymlinks(r.Scan)
	if err != nil {
		return r, fmt.Errorf("root %s: %w", r.Scan, err)
	}
	if r.As == "" {
		r.As = r.Scan
	}
	r.Scan = target
	return r, nil
}

// Walk fails on an unreadable root, and marks unreadable paths below one.
func Walk(roots []Root, ex *Excluder, onErr func(string, error)) ([]*File, *Stats, error) {
	stats := new(Stats)
	var out []*File
	seen := make(map[[2]uint64]string) // (dev, ino) -> first path holding the data

	roots, stats.SkippedRoots = dedupeRoots(roots)

	for _, root := range roots {
		root, err := openRoot(root)
		if err != nil {
			return nil, nil, err
		}
		err = filepath.WalkDir(root.Scan, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				if path == root.Scan {
					return fmt.Errorf("root %s: %w", root.Scan, err)
				}
				stats.Errors++
				onErr(path, err)
				out = append(out, &File{Path: root.rewrite(path), Unreadable: true})
				if d != nil && d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			canonical := root.rewrite(path) // what exclusions match, whatever the snapshot is called (DESIGN §7)
			if path != root.Scan && ex.Match(canonical) {
				stats.Excluded++
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				stats.Dirs++
				return nil
			}

			info, err := d.Info()
			if err != nil {
				stats.Errors++
				onErr(path, err)
				out = append(out, &File{Path: canonical, Unreadable: true})
				return nil
			}

			sf := &File{
				Path:    canonical,
				Size:    info.Size(),
				ModTime: info.ModTime().Unix(),
				Mode:    info.Mode(),
			}
			if canonical != path {
				sf.Real = path
			}

			if !info.Mode().IsRegular() { // symlinks and specials: no data to write
				if info.Mode()&fs.ModeSymlink != 0 {
					stats.Symlinks++
				}
				sf.Size = 0
				out = append(out, sf)
				return nil
			}

			st := info.Sys().(*syscall.Stat_t)
			sf.Ino, sf.CTime = st.Ino, st.Ctim.Nano()
			if st.Nlink > 1 {
				key := [2]uint64{uint64(st.Dev), st.Ino}
				if first, dup := seen[key]; dup {
					sf.HardLinkTo = first
					stats.HardLinks++
					out = append(out, sf)
					return nil
				}
				seen[key] = canonical
			}

			stats.Files++
			stats.Bytes += sf.Size
			out = append(out, sf)
			return nil
		})
		if err != nil {
			return nil, nil, err
		}
	}
	return out, stats, nil
}
