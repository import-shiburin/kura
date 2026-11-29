package plan

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"kura/internal/scan"
)

type Layout struct {
	Generation   int   // part of every container's name, so later cycles cannot collide (DESIGN §4.1)
	TarBelow     int64 // smaller files go into containers; <= 0 bundles none
	MaxContainer int64 // source bytes per container; <= 0 is no cap
}

// Container is one tar an item will be written as.
type Container struct {
	Name  string
	Files []*scan.File
	Size  int64 // encoded size, framing included
}

const tarBlock = 1024 / 2
const tarTrailer = 2 * tarBlock // two zero blocks end every tar

// MemberHeader is the header a container member is written under, which
// tarMemberBytes must cover.
func MemberHeader(name string, size int64, mode fs.FileMode, mtime time.Time) *tar.Header {
	return &tar.Header{Name: name, Mode: int64(mode.Perm()), Size: size, ModTime: mtime, Format: tar.FormatPAX}
}

// tarMemberBytes must never under-count, or a volume the plan said would fit
// overflows mid-write. The mtime is read only at write time, so its PAX record
// is budgeted at its longest.
func tarMemberBytes(name string, size int64) int64 {
	ext := paxRecordBytes("mtime", len("-9223372036854775807.999999999"))
	if len(name) > 100 || !ascii(name) { // ustar's name field: 100 bytes of ASCII
		ext += paxRecordBytes("path", len(name))
	}
	if size >= 1<<33 { // past ustar's 11 octal digits
		ext += paxRecordBytes("size", len(strconv.FormatInt(size, 10)))
	}
	return 2*tarBlock + padTo(ext, tarBlock) + padTo(size, tarBlock)
}

// paxRecordBytes is the length of "<len> key=value\n", whose length counts itself.
func paxRecordBytes(key string, value int) int64 {
	n := len(key) + value + len(" =\n")
	return int64(n + len(strconv.Itoa(n+len(strconv.Itoa(n)))))
}

func ascii(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func padTo(n, block int64) int64 { return (n + block - 1) / block * block }

func (l Layout) bundled(f *scan.File) bool { return l.TarBelow > 0 && f.Size < l.TarBelow }

// makeItem fixes container membership once and for all (DESIGN §4.1).
func (l Layout) makeItem(name string, files []*scan.File, dir bool) Item {
	it := Item{Name: name, Count: len(files), Dir: dir, Files: files}

	var small []*scan.File
	for _, f := range files {
		if l.bundled(f) {
			small = append(small, f)
			continue
		}
		it.Loose = append(it.Loose, f)
		it.Size += f.Size
	}
	if len(small) == 0 {
		return it
	}
	sort.Slice(small, func(i, j int) bool { return small[i].Path < small[j].Path })

	cap := l.MaxContainer
	if cap <= 0 {
		cap = int64(1) << 62
	}
	cur := Container{Name: containerName(l.Generation, name, 1), Size: tarTrailer}
	var source int64
	for _, f := range small {
		if len(cur.Files) > 0 && source+f.Size > cap {
			it.Size += cur.Size
			it.Containers = append(it.Containers, cur)
			cur = Container{Name: containerName(l.Generation, name, len(it.Containers)+1), Size: tarTrailer}
			source = 0
		}
		cur.Files = append(cur.Files, f)
		cur.Size += tarMemberBytes(StoredName(f.Path), f.Size)
		source += f.Size
	}
	it.Size += cur.Size
	it.Containers = append(it.Containers, cur)
	return it
}

func containerName(gen int, itemName string, part int) string {
	trimmed := strings.Trim(itemName, "/")
	if trimmed == "" {
		trimmed = "root"
	}
	return fmt.Sprintf("containers/g%04d/", gen) + FitName(trimmed, fmt.Sprintf(".part%03d.tar", part))
}

const maxNameLen = 255 // NAME_MAX on ext4, XFS, btrfs and ZFS

// FitName appends suffix to the last component of name, cutting one that would
// outgrow maxNameLen and tagging it with a digest of the whole (DESIGN §4.1).
func FitName(name, suffix string) string {
	dir, base := path.Split(name)
	if len(base)+len(suffix) <= maxNameLen {
		return name + suffix
	}
	sum := sha256.Sum256([]byte(base))
	tag := "~" + hex.EncodeToString(sum[:8])
	keep := maxNameLen - len(tag) - len(suffix)
	for keep > 0 && !utf8.RuneStart(base[keep]) {
		keep--
	}
	return dir + base[:keep] + tag + suffix
}

// StoredName is a path as a volume or a tar holds it: relative, with ".." clamped
// at the root so it cannot climb out.
func StoredName(p string) string { return strings.TrimPrefix(path.Clean("/"+p), "/") }
