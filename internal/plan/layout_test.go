package plan

import (
	"archive/tar"
	"bytes"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"kura/internal/scan"
)

// mtimes the writer can meet; the first encodes longest.
var mtimes = []time.Time{
	time.Unix(math.MinInt64, 1),
	time.Date(2025, 3, 14, 15, 9, 26, 535897932, time.UTC),
	time.Unix(1_700_000_000, 0),
	time.Unix(-1, 1),
}

// encodedSize is the real tar a container describes, built with the writer's header.
func encodedSize(t *testing.T, c Container, mtime time.Time) int64 {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, f := range c.Files {
		if err := tw.WriteHeader(MemberHeader(StoredName(f.Path), f.Size, 0o644, mtime)); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(make([]byte, f.Size)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return int64(buf.Len())
}

// packing overfilled volumes by tar's framing, PAX headers included
func TestContainerEstimateCoversTheRealTar(t *testing.T) {
	long := "/storage/" + strings.Repeat("deeply/nested/", 12) + "file"

	cases := []struct {
		name  string
		files []*scan.File
	}{
		{"short names", []*scan.File{
			mkfile("/a", 10), mkfile("/b", 511), mkfile("/c", 512), mkfile("/d", 513),
		}},
		{"empty files", []*scan.File{mkfile("/e1", 0), mkfile("/e2", 0)}},
		{"long names needing an extended header", []*scan.File{
			mkfile(long+"1.jpg", 4096), mkfile(long+"2.jpg", 4096),
		}},
		{"exactly at the ustar name limit", []*scan.File{
			mkfile("/"+strings.Repeat("x", 99), 100),
			mkfile("/"+strings.Repeat("y", 100), 100),
			mkfile("/"+strings.Repeat("z", 101), 100),
		}},
		{"one file", []*scan.File{mkfile("/only", 1)}},
		{"a short name that is not ASCII", []*scan.File{mkfile("/storage/音楽/曲.mp3", 4096)}},
		{"names where a path and an mtime record outgrow the slack", []*scan.File{
			mkfile("/"+strings.Repeat("w", 472), 10), mkfile("/"+strings.Repeat("v", 479), 10),
		}},
	}

	lay := Layout{Generation: 1, TarBelow: 1 << 20}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			it := lay.makeItem("/item/", c.files, true)
			if len(it.Containers) != 1 {
				t.Fatalf("expected one container, got %d", len(it.Containers))
			}
			for _, mtime := range mtimes {
				actual := encodedSize(t, it.Containers[0], mtime)
				if it.Containers[0].Size < actual {
					t.Errorf("mtime %v: estimated %d bytes, the tar is actually %d — a volume packed on this would overfill",
						mtime, it.Containers[0].Size, actual)
				}
				// Generous is fine, wildly generous is waste.
				if it.Containers[0].Size > actual+int64(len(c.files)+1)*1024 {
					t.Errorf("mtime %v: estimated %d bytes for a %d-byte tar, which over-reserves badly",
						mtime, it.Containers[0].Size, actual)
				}
			}
		})
	}
}

type countingWriter int64

func (c *countingWriter) Write(p []byte) (int, error) {
	*c += countingWriter(len(p))
	return len(p), nil
}

// exact at the longest mtime and never short at others, for the archive/tar that builds the binary
func TestTheEstimateIsWhatArchiveTarWrites(t *testing.T) {
	for n := 1; n <= 1100; n++ {
		for _, name := range []string{
			strings.Repeat("a", n),
			strings.Repeat("音", n/3) + strings.Repeat("a", n%3),
			strings.Repeat("a", n-1) + "\xff",
		} {
			for _, size := range []int64{0, 513, 1 << 33} {
				want := tarMemberBytes(name, size)
				for i, mtime := range mtimes {
					var c countingWriter
					if err := tar.NewWriter(&c).WriteHeader(MemberHeader(name, size, 0o644, mtime)); err != nil {
						t.Fatal(err)
					}
					got := int64(c) + padTo(size, tarBlock)
					if i == 0 && got != want || got > want {
						t.Fatalf("%d-byte name %q, size %d, mtime %v: archive/tar writes %d, the estimate is %d",
							len(name), name[:min(len(name), 12)], size, mtime, got, want)
					}
				}
			}
		}
	}
}

func TestItemSizeIsStoredBytesNotSourceBytes(t *testing.T) {
	files := []*scan.File{mkfile("/storage/a", 10), mkfile("/storage/b", 20)}

	loose := Layout{}.makeItem("/storage/", files, true)
	if loose.Size != 30 {
		t.Errorf("with no bundling an item is its source bytes, got %d", loose.Size)
	}
	if len(loose.Containers) != 0 || len(loose.Loose) != 2 {
		t.Errorf("nothing should be containerised, got %d containers", len(loose.Containers))
	}

	bundled := Layout{Generation: 1, TarBelow: 1 << 20}.makeItem("/storage/", files, true)
	if bundled.Size <= 30 {
		t.Errorf("a container costs more than its contents, got %d for 30 source bytes", bundled.Size)
	}
	if len(bundled.Containers) != 1 || len(bundled.Loose) != 0 {
		t.Errorf("both files should be in one container, got %d containers and %d loose",
			len(bundled.Containers), len(bundled.Loose))
	}
}

func TestLargeFilesStayOutOfContainers(t *testing.T) {
	lay := Layout{Generation: 3, TarBelow: 1 << 20}
	it := lay.makeItem("/storage/Movie/", []*scan.File{
		mkfile("/storage/Movie/film.mkv", 4<<30),
		mkfile("/storage/Movie/poster.jpg", 40<<10),
		mkfile("/storage/Movie/film.srt", 900),
	}, true)

	if len(it.Loose) != 1 || it.Loose[0].Path != "/storage/Movie/film.mkv" {
		t.Errorf("only the 4 GB file should stand alone, got %d loose", len(it.Loose))
	}
	if len(it.Containers) != 1 || len(it.Containers[0].Files) != 2 {
		t.Fatalf("the poster and subtitle should share one container, got %d", len(it.Containers))
	}
	if got := it.Containers[0].Name; got != "containers/g0003/storage/Movie.part001.tar" {
		t.Errorf("container name %q does not carry the generation and path", got)
	}
}

// the cap bounds the staging file and the blast radius of a torn container
func TestContainersRollAtTheCap(t *testing.T) {
	var files []*scan.File
	for i := range 10 {
		files = append(files, mkfile(fmt.Sprintf("/storage/d/f%02d", i), 300))
	}
	lay := Layout{Generation: 1, TarBelow: 1 << 20, MaxContainer: 1000}
	it := lay.makeItem("/storage/d/", files, true)

	if len(it.Containers) != 4 {
		t.Fatalf("3000 source bytes at a 1000-byte cap should need 4 containers, got %d", len(it.Containers))
	}
	names := map[string]bool{}
	var members int
	for i, c := range it.Containers {
		if names[c.Name] {
			t.Errorf("container name %q reused", c.Name)
		}
		names[c.Name] = true
		if !strings.HasSuffix(c.Name, fmt.Sprintf("part%03d.tar", i+1)) {
			t.Errorf("container %d is named %q", i+1, c.Name)
		}
		members += len(c.Files)
	}
	if members != len(files) {
		t.Errorf("containers hold %d files, the item has %d", members, len(files))
	}
}

func TestEveryFileIsWrittenExactlyOnce(t *testing.T) {
	var files []*scan.File
	for i := range 200 {
		size := int64(i * 20000) // straddles the threshold
		files = append(files, mkfile(fmt.Sprintf("/storage/mix/f%03d", i), size))
	}
	it := Layout{Generation: 1, TarBelow: 1 << 20, MaxContainer: 1 << 16}.makeItem("/storage/mix/", files, true)

	seen := make(map[string]int)
	for _, f := range it.Loose {
		seen[f.Path]++
	}
	for _, c := range it.Containers {
		for _, f := range c.Files {
			seen[f.Path]++
		}
	}
	for _, f := range files {
		if seen[f.Path] != 1 {
			t.Errorf("%s is written %d times", f.Path, seen[f.Path])
		}
	}
	if len(seen) != len(files) {
		t.Errorf("laid out %d files, had %d", len(seen), len(files))
	}
}

// ".partNNN.tar" pushed a long directory name past 255 bytes, failing the write on every rerun
func TestNamesKuraLengthensStillFitTheFilesystem(t *testing.T) {
	if got := FitName("storage/Music", ".part001.tar"); got != "storage/Music.part001.tar" {
		t.Errorf("a name with room to spare changed: %q", got)
	}

	long := strings.Repeat("d", 249)
	run := "[" + strings.Repeat("a", 200) + " .. " + strings.Repeat("b", 200) + "]"
	hangul := strings.Repeat("사", 84) // 252 bytes, three to a character
	names := map[string]bool{}
	for _, item := range []string{
		"/storage/" + long + "/",
		"/storage/" + long + "x/",
		"/storage/" + run + "/",
		"/storage/" + hangul + "/",
	} {
		for part := 1; part <= 2; part++ {
			name := containerName(1, item, part)
			for _, c := range strings.Split(name, "/") {
				if len(c) > maxNameLen {
					t.Errorf("%q has a %d-byte component", name, len(c))
				}
				if !utf8.ValidString(c) {
					t.Errorf("%q was cut inside a character", c)
				}
			}
			if names[name] {
				t.Errorf("two containers share the name %q", name)
			}
			names[name] = true
		}
	}
}
