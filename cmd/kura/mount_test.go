package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const mountInfoFixture = `21 26 0:20 / /sys rw,nosuid,nodev,noexec,relatime shared:7 - sysfs sysfs rw
26 1 8:2 / / rw,relatime shared:1 - ext4 /dev/sda2 rw
40 26 8:17 / /mnt rw,relatime - ext4 /dev/sdb1 rw
41 40 8:33 / /mnt/lto\040spare rw,relatime shared:21 - ext4 /dev/sdc1 rw
`

func fixtureMounts(t *testing.T) []mount {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mountinfo")
	if err := os.WriteFile(path, []byte(mountInfoFixture), 0o644); err != nil {
		t.Fatal(err)
	}
	old := mountInfoPath
	mountInfoPath = path
	t.Cleanup(func() { mountInfoPath = old })

	mounts, err := readMounts()
	if err != nil {
		t.Fatal(err)
	}
	return mounts
}

func TestAnUnmountedPathIsRefused(t *testing.T) {
	err := checkMountPoint("/mnt/lto", "/mnt/lto", fixtureMounts(t))
	if err == nil {
		t.Fatal("a directory that is not a mount point was accepted")
	}
	for _, want := range []string{"not a mount point", "/mnt", "ext4", "/dev/sdb1"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error should name %q, got: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), "/dev/sda2") {
		t.Errorf("named the root filesystem instead of the nearest mount: %v", err)
	}
}

func TestAMountPointIsAcceptedEvenWithASpaceInItsPath(t *testing.T) {
	mounts := fixtureMounts(t)
	for _, point := range []string{"/", "/mnt", "/mnt/lto spare"} {
		if err := checkMountPoint(point, point, mounts); err != nil {
			t.Errorf("%q is a mount point in the fixture but was refused: %v", point, err)
		}
	}
}

func TestFilesystemTypeSurvivesTheVariableOptionalFields(t *testing.T) {
	want := map[string]struct{ fstype, source string }{
		"/sys":           {"sysfs", "sysfs"},
		"/":              {"ext4", "/dev/sda2"},
		"/mnt":           {"ext4", "/dev/sdb1"},
		"/mnt/lto spare": {"ext4", "/dev/sdc1"},
	}
	for _, m := range fixtureMounts(t) {
		w, ok := want[m.point]
		if !ok {
			t.Errorf("unexpected mount point parsed: %q", m.point)
			continue
		}
		if m.fstype != w.fstype || m.source != w.source {
			t.Errorf("%s: got %s on %s, want %s on %s", m.point, m.fstype, m.source, w.fstype, w.source)
		}
		delete(want, m.point)
	}
	for point := range want {
		t.Errorf("mount point missing from the parse: %q", point)
	}
}

func TestTheHiddenFlagAllowsAnOrdinaryDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := requireMountPoint(dir, false); err == nil {
		t.Fatal("a temp directory was accepted as a mount point")
	}
	if err := requireMountPoint(dir, true); err != nil {
		t.Errorf("the hidden flag did not allow an ordinary directory: %v", err)
	}
}

func TestAMissingPathIsRefusedAsMissing(t *testing.T) {
	err := requireMountPoint(filepath.Join(t.TempDir(), "nope"), false)
	if err == nil {
		t.Fatal("a nonexistent path was accepted")
	}
	if strings.Contains(err.Error(), "not a mount point") {
		t.Errorf("a missing path should not be reported as an unmounted one: %v", err)
	}
}

func TestTheHiddenFlagIsStrippedFromArgvAndNothingElseIs(t *testing.T) {
	for _, tc := range []struct {
		name string
		argv []string
		want []string
		set  bool
	}{
		{"absent", []string{"-mount", "/mnt/lto"}, []string{"-mount", "/mnt/lto"}, false},
		{"single dash", []string{"-allow-any-dir", "-quiet"}, []string{"-quiet"}, true},
		{"double dash", []string{"--allow-any-dir"}, []string{}, true},
		{"explicit true", []string{"-allow-any-dir=true"}, []string{}, true},
		{"explicit false is still consumed", []string{"-allow-any-dir=false"}, []string{}, false},
		{"a flag with the same prefix survives", []string{"-allow-any-directory"}, []string{"-allow-any-directory"}, false},
		{"a value that looks like the flag survives", []string{"-mount", "allow-any-dir"}, []string{"-mount", "allow-any-dir"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, set := takeHiddenFlag(tc.argv, hiddenAnyDir)
			if set != tc.set {
				t.Errorf("set = %v, want %v", set, tc.set)
			}
			if strings.Join(got, " ") != strings.Join(tc.want, " ") {
				t.Errorf("argv = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestARelativeMountIsResolvedBeforeTheCheck: a relative -mount was refused as
// a bare directory even with a cartridge mounted there.
func TestARelativeMountIsResolvedBeforeTheCheck(t *testing.T) {
	t.Chdir("/")
	if err := requireMountPoint(".", false); err != nil {
		t.Errorf("-mount . from / was refused: %v", err)
	}
}
