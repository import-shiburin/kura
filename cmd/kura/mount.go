package main

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

var mountInfoPath = "/proc/self/mountinfo"

type mount struct {
	point  string
	fstype string
	source string
}

// requireMountPoint: an unmounted path is a plain directory the backend accepts,
// and the write records a volume on no medium (DESIGN §10.1).
func requireMountPoint(path string, allowAny bool) error {
	if allowAny {
		return nil
	}
	// mountinfo records points absolute and resolved
	abs, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("-mount %s: %w", path, err)
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return fmt.Errorf("-mount %s: %w", path, err)
	}
	mounts, err := readMounts()
	if err != nil {
		// the one place the hatch is named: a check that cannot run needs a documented way past it
		return fmt.Errorf("cannot tell whether %s is a mount point: %w\n"+
			"       pass -allow-any-dir to use it anyway, having checked it yourself", path, err)
	}
	return checkMountPoint(path, resolved, mounts)
}

func checkMountPoint(named, resolved string, mounts []mount) error {
	var holder mount
	for _, m := range mounts {
		if m.point == resolved {
			return nil
		}
		// the longest match is where the bytes would land
		if under(resolved, m.point) && len(m.point) > len(holder.point) {
			holder = m
		}
	}

	where := "the host's filesystem"
	if holder.point != "" {
		where = fmt.Sprintf("%s, which is %s on %s", holder.point, holder.fstype, holder.source)
	}
	return fmt.Errorf("-mount %s is not a mount point: it is a directory on %s.\n"+
		"       Mount the cartridge there first; written to, it would record a volume on no medium",
		named, where)
}

func under(path, dir string) bool {
	if dir == "/" {
		return strings.HasPrefix(path, "/")
	}
	return strings.HasPrefix(path, dir+"/")
}

// readMounts parses proc_pid_mountinfo(5): optional fields end at a lone "-",
// so the filesystem type has no fixed index.
func readMounts() ([]mount, error) {
	f, err := os.Open(mountInfoPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var mounts []mount
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 7 {
			continue
		}
		m := mount{point: unescapeMountField(fields[4])}
		for i := 6; i < len(fields)-2; i++ {
			if fields[i] == "-" {
				m.fstype, m.source = fields[i+1], unescapeMountField(fields[i+2])
				break
			}
		}
		mounts = append(mounts, m)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return mounts, nil
}

// unescapeMountField: mountinfo writes space, tab, newline and backslash as
// \040 \011 \012 \134.
func unescapeMountField(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == '\\' && i+4 <= len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 4
				continue
			}
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}
