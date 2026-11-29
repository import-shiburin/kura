package archive

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"syscall"
	"time"

	"kura/internal/catalog"
)

const resumeFormat = "kura-resume-1"

// Checkpoint is written only after volume.Sync, so its presence tells a pause
// from a crash (DESIGN §11.1).
type Checkpoint struct {
	Objects []Placed `json:"-"` // a line each after the header line

	Format string `json:"_format"`

	// bind the file to one cycle (DESIGN §10.2)
	Archive    string `json:"archive"`
	Plan       string `json:"plan,omitempty"`
	Generation int    `json:"generation"`
	Volume     string `json:"volume"`

	Paused    string              `json:"paused"`             // RFC3339
	Problems  []checkpointProblem `json:"problems,omitempty"` // files the resume still owes a report
	Remaining int                 `json:"remaining,omitempty"`

	Count int `json:"objects,omitempty"` // a stream short of it is truncated, not a shorter pause
}

// Placed is what a resume needs to adopt an object without reading it back.
type Placed struct {
	Object  string            `json:"object"`
	Stored  int64             `json:"stored"` // a container's encoded tar, not its members' sum
	Records []*catalog.Record `json:"records"`
	Sources []Source          `json:"sources"` // as read: a re-read of the medium cannot see a source change
}

type Source struct {
	Path  string `json:"path"`
	Size  int64  `json:"size"`
	CTime int64  `json:"ctime,omitempty"`
	Inode uint64 `json:"inode,omitempty"`
}

type checkpointProblem struct {
	Path string `json:"path"`
	Err  string `json:"err"`
}

func ctimeInode(info os.FileInfo) (int64, uint64) {
	st := info.Sys().(*syscall.Stat_t)
	return st.Ctim.Nano(), st.Ino
}

func sourceOf(path string, info os.FileInfo) Source {
	s := Source{Path: path, Size: info.Size()}
	s.CTime, s.Inode = ctimeInode(info)
	return s
}

func (s Source) unchanged() error {
	info, err := os.Stat(s.Path)
	if err != nil {
		return err
	}
	ctime, ino := ctimeInode(info)
	switch {
	case info.Size() != s.Size:
		return fmt.Errorf("%d bytes now, %d when it was written", info.Size(), s.Size)
	case ino != s.Inode:
		return fmt.Errorf("inode %d now, %d when it was written", ino, s.Inode)
	case ctime != s.CTime: // a same-size rewrite with its mtime put back (DESIGN §6)
		return errors.New("changed since it was written")
	}
	return nil
}

// LoadCheckpoint is nil, nil for a missing checkpoint.
func LoadCheckpoint(path string) (*Checkpoint, error) { return loadCheckpoint(path, true) }

// ReadCheckpointHeader skips the object stream, ~20 MB on the largest volume.
func ReadCheckpointHeader(path string) (*Checkpoint, error) { return loadCheckpoint(path, false) }

func loadCheckpoint(path string, objects bool) (*Checkpoint, error) {
	cp := new(Checkpoint)
	err := catalog.ReadFile(path, func(r io.Reader) error {
		dec := json.NewDecoder(r) // not a Scanner: one line can be a container's whole membership
		if err := dec.Decode(cp); err != nil {
			return err
		}
		if cp.Format != resumeFormat {
			return fmt.Errorf("format %q, this build writes %q", cp.Format, resumeFormat)
		}
		for objects {
			var pl Placed
			switch err := dec.Decode(&pl); {
			case errors.Is(err, io.EOF):
				if cp.Count != len(cp.Objects) {
					return fmt.Errorf("claims %d objects and carries %d: it is truncated", cp.Count, len(cp.Objects))
				}
				return nil
			case err != nil:
				return fmt.Errorf("object %d: %w", len(cp.Objects)+1, err)
			}
			cp.Objects = append(cp.Objects, pl)
		}
		return nil
	})
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return cp, nil
}

// SaveCheckpoint is durable when it returns: a pause promises the host can be
// switched off.
func SaveCheckpoint(path string, cp *Checkpoint) error {
	cp.Format = resumeFormat
	cp.Count = len(cp.Objects)
	return catalog.WriteFile(path, func(w io.Writer) error {
		enc := json.NewEncoder(w)
		if err := enc.Encode(cp); err != nil {
			return err
		}
		for i := range cp.Objects {
			if err := enc.Encode(&cp.Objects[i]); err != nil {
				return err
			}
		}
		return nil
	})
}

// RemoveCheckpoint succeeds on a missing checkpoint.
func RemoveCheckpoint(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (cp *Checkpoint) Describes(archiveID, planID string, gen int, volumeID string) bool {
	return cp != nil && cp.Archive == archiveID && cp.Plan == planID && cp.Generation == gen && cp.Volume == volumeID
}

func (w *writer) checkpoint(remaining int) *Checkpoint {
	cp := &Checkpoint{
		Archive:    w.opt.Archive,
		Plan:       w.opt.Plan,
		Generation: w.opt.Generation,
		Volume:     w.id,
		Paused:     time.Now().UTC().Format(time.RFC3339),
		Objects:    w.placed,
		Remaining:  remaining,
	}
	for _, p := range w.res.Problems {
		cp.Problems = append(cp.Problems, checkpointProblem{Path: p.Path, Err: p.Err.Error()})
	}
	return cp
}
