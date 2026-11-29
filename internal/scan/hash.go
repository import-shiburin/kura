package scan

import (
	"bufio"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"os"
	"runtime"
	"sync"

	"kura/internal/catalog"
)

const sampleWindow = 1 << 20 // read from each end of a file for a sampled digest

// SampleHash is a cheap match key for moved content, not an integrity check.
func SampleHash(path string, size int64) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := sha256.New()
	var sz [8]byte
	binary.LittleEndian.PutUint64(sz[:], uint64(size))
	h.Write(sz[:])

	head := min(int64(sampleWindow), size)
	if _, err := io.CopyN(h, f, head); err != nil && err != io.EOF {
		return "", err
	}
	if size > 2*sampleWindow { // no tail while it would overlap the head
		if _, err := f.Seek(size-sampleWindow, io.SeekStart); err != nil {
			return "", err
		}
		if _, err := io.CopyN(h, f, sampleWindow); err != nil && err != io.EOF {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func FullHash(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, bufio.NewReaderSize(f, 1<<20)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// fragmentsDiffer digests each range the way the writer digests a fragment.
func fragmentsDiffer(path string, parts []catalog.Part) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()

	buf := make([]byte, 1<<20)
	for _, p := range parts {
		h := sha256.New()
		if _, err := io.CopyBuffer(h, io.NewSectionReader(f, p.Offset, p.Length), buf); err != nil {
			return false, err
		}
		if hex.EncodeToString(h.Sum(nil)) != p.Hash {
			return true, nil
		}
	}
	return false, nil
}

func hashAll(files []*File, onErr func(string, error)) map[string]string {
	type result struct{ path, hash string }
	hashes := make(map[string]string, len(files))
	parallel(files, func(f *File) result {
		h, err := SampleHash(f.OpenPath(), f.Size)
		if err != nil {
			onErr(f.OpenPath(), err)
			return result{}
		}
		return result{f.Path, h}
	}, func(r result) {
		if r.path != "" {
			hashes[r.path] = r.hash
		}
	})
	return hashes
}

// parallel runs f over items on every CPU, handing each result to collect in turn.
func parallel[T, R any](items []T, f func(T) R, collect func(R)) {
	in := make(chan T)
	out := make(chan R)
	var wg sync.WaitGroup
	for range runtime.NumCPU() {
		wg.Go(func() {
			for it := range in {
				out <- f(it)
			}
		})
	}
	go func() {
		for _, it := range items {
			in <- it
		}
		close(in)
		wg.Wait()
		close(out)
	}()
	for r := range out {
		collect(r)
	}
}

// SampleBytes is how much SampleHash reads.
func SampleBytes(size int64) int64 {
	if size > 2*sampleWindow {
		return 2 * sampleWindow
	}
	return min(size, sampleWindow)
}

// Hasher's sampled digest must equal SampleHash's, or moved files all look new.
type Hasher struct {
	size  int64
	full  hash.Hash
	head  hash.Hash // size, then the leading window
	n     int64     // bytes seen
	tail  []byte    // ring holding the trailing window
	start int       // ring head, once it has wrapped
}

func NewHasher(size int64) *Hasher {
	h := &Hasher{size: size, full: sha256.New(), head: sha256.New()}
	var sz [8]byte
	binary.LittleEndian.PutUint64(sz[:], uint64(size))
	h.head.Write(sz[:])
	if size > 2*sampleWindow {
		h.tail = make([]byte, 0, sampleWindow)
	}
	return h
}

func (h *Hasher) Write(p []byte) (int, error) {
	h.full.Write(p)
	if remaining := min(int64(sampleWindow), h.size) - h.n; remaining > 0 {
		h.head.Write(p[:min(int64(len(p)), remaining)])
	}
	if h.tail != nil {
		h.keepTail(p)
	}
	h.n += int64(len(p))
	return len(p), nil
}

func (h *Hasher) keepTail(p []byte) {
	if len(p) >= sampleWindow {
		h.tail = append(h.tail[:0], p[len(p)-sampleWindow:]...)
		h.start = 0
		return
	}
	for _, b := range p {
		if len(h.tail) < sampleWindow {
			h.tail = append(h.tail, b)
			continue
		}
		h.tail[h.start] = b
		h.start = (h.start + 1) % sampleWindow
	}
}

// Sums refuses a stream of any length but the declared one, which the sampled
// digest encodes.
func (h *Hasher) Sums() (sampled, full string, err error) {
	if h.n != h.size {
		return "", "", fmt.Errorf("hasher: declared %d bytes, saw %d", h.size, h.n)
	}
	var sum hash.Hash = h.head
	if h.tail != nil { // the ring replayed in stream order, on a copy so Sums can be asked twice
		c, err := h.head.(hash.Cloner).Clone()
		if err != nil {
			return "", "", err
		}
		sum = c
		sum.Write(h.tail[h.start:])
		sum.Write(h.tail[:h.start])
	}
	return hex.EncodeToString(sum.Sum(nil)), hex.EncodeToString(h.full.Sum(nil)), nil
}
