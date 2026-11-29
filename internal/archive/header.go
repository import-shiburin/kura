package archive

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"

	"kura/internal/catalog"
	"kura/internal/volume"
)

const (
	headerMagic  = "kura-volume"
	archiveMagic = "kura-archive" // apart from headerMagic, so neither object passes for the other
	headerFormat = 1
)

// archiveHeader stays byte-identical on every volume of the archive (DESIGN §3.1).
type archiveHeader struct {
	Magic     string `json:"magic"`
	Format    int    `json:"format"`
	Archive   string `json:"archive"`
	Encrypted bool   `json:"encrypted"` // refused: encryption is not built
}

// volumeHeader is write-once (DESIGN §3.1).
type volumeHeader struct {
	Magic   string `json:"magic"`
	Format  int    `json:"format"`
	Archive string `json:"archive"` // repeated, so a volume assembled from two archives is caught
	Volume  string `json:"volume"`
}

// NewArchiveID is random, so two archives over one source never collide (DESIGN §8.1).
func NewArchiveID() string {
	var b [16]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// readJSON returns errBlank for an absent object.
func readJSON(ctx context.Context, vol volume.Volume, name string, v any) error {
	rc, err := vol.Get(ctx, name)
	if errors.Is(err, fs.ErrNotExist) {
		return errBlank
	}
	if err != nil {
		return err
	}
	defer rc.Close()

	b, err := io.ReadAll(io.LimitReader(rc, 1<<20))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%s on the loaded volume: %w", name, err)
	}
	return nil
}

func readArchiveHeader(ctx context.Context, vol volume.Volume) (*archiveHeader, error) {
	h := new(archiveHeader)
	if err := readJSON(ctx, vol, archiveObject, h); err != nil {
		return nil, err
	}
	if h.Magic != archiveMagic {
		return nil, fmt.Errorf("%s on the loaded volume: not a kura archive (magic %q)", archiveObject, h.Magic)
	}
	if h.Format > headerFormat {
		return nil, fmt.Errorf("the loaded volume was written by a newer kura (archive format %d, this build understands %d)",
			h.Format, headerFormat)
	}
	if h.Archive == "" {
		return nil, fmt.Errorf("%s on the loaded volume names no archive", archiveObject)
	}
	return h, nil
}

// readHeader's errors say "the loaded volume": this is what establishes its ID.
func readHeader(ctx context.Context, vol volume.Volume) (*volumeHeader, error) {
	h := new(volumeHeader)
	if err := readJSON(ctx, vol, headerObject, h); err != nil {
		return nil, err
	}
	if h.Magic != headerMagic {
		return nil, fmt.Errorf("%s on the loaded volume: not a kura volume (magic %q)", headerObject, h.Magic)
	}
	if h.Format > headerFormat {
		return nil, fmt.Errorf("the loaded volume was written by a newer kura (header format %d, this build understands %d)",
			h.Format, headerFormat)
	}
	if h.Volume == "" { // no fallback: the mount point names the drive, not the cartridge
		return nil, fmt.Errorf("%s on the loaded volume names no volume", headerObject)
	}
	if h.Archive == "" {
		return nil, fmt.Errorf("%s on the loaded volume names no archive", headerObject)
	}
	return h, nil
}

// VolumeIDOn is "" for a blank cartridge (DESIGN §11).
func VolumeIDOn(ctx context.Context, vol volume.Volume) (string, error) {
	h, err := readHeader(ctx, vol)
	if errors.Is(err, errBlank) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return h.Volume, nil
}

// identify checks the archive too: volume IDs collide across archives. damaged
// is an unreadable kura.archive.json behind a matching volume header, which is
// not fatal: restore still has to read the volume.
func identify(ctx context.Context, vol volume.Volume, cat *catalog.Catalog) (h *volumeHeader, damaged, err error) {
	h, err = readHeader(ctx, vol)
	if err != nil {
		return nil, nil, err
	}
	if archiveID := cat.Header.Archive; archiveID != "" {
		if h.Archive != archiveID {
			return nil, nil, fmt.Errorf("%w: the loaded volume is %s of archive %s, and this catalog describes %s",
				ErrForeign, h.Volume, h.Archive, archiveID)
		}
		ah, err := readArchiveHeader(ctx, vol)
		switch {
		case errors.Is(err, errBlank): // copied without kura.archive.json; the volume header matched
		case err != nil:
			damaged = err
		case ah.Archive != archiveID:
			return nil, nil, fmt.Errorf("%w: the loaded volume is %s of archive %s, and this catalog describes %s",
				ErrForeign, h.Volume, ah.Archive, archiveID)
		}
	}
	if !cat.Header.InService(h.Volume) {
		return nil, nil, fmt.Errorf("volume %s is not in this catalog's inventory; "+
			"the catalog did not write it, so it has nothing to check it against", h.Volume)
	}
	return h, damaged, nil
}

var (
	errBlank   = errors.New("volume is blank")
	ErrForeign = errors.New("volume belongs to another archive")
)

// Reconcile is DESIGN §11's startup check: want, from the plan, is checked
// against a written cartridge and stamped on a blank one.
func Reconcile(ctx context.Context, vol volume.Volume, archiveID, want string, gen int) (*volumeHeader, error) {
	if want == "" { // a hand-copied plan.json can name no volume
		return nil, errors.New("archive: cannot reconcile without the volume the plan expects")
	}

	// the archive header is stamped only after the volume header is read: neither can
	// be rewritten, and ours beside another archive's would brand the cartridge for both
	ah, err := readArchiveHeader(ctx, vol)
	unstamped := errors.Is(err, errBlank)
	switch {
	case unstamped:
	case err != nil:
		return nil, err
	case ah.Archive != archiveID:
		return nil, fmt.Errorf("%w: the loaded volume belongs to archive %s, this one is %s",
			ErrForeign, ah.Archive, archiveID)
	case ah.Encrypted:
		return nil, errors.New("the loaded volume is encrypted and encryption is not implemented yet")
	}

	h, err := readHeader(ctx, vol)
	switch {
	case errors.Is(err, errBlank): // blank, or a first write interrupted between the stamps
		h = &volumeHeader{
			Magic:   headerMagic,
			Format:  headerFormat,
			Archive: archiveID,
			Volume:  want,
		}
		if unstamped {
			if err := stampArchiveHeader(ctx, vol, archiveID); err != nil {
				return nil, err
			}
		}
		if err := putJSON(ctx, vol, headerObject, h); err != nil {
			return nil, fmt.Errorf("stamping the loaded volume as %s: %w", want, err)
		}
		return h, nil

	case err != nil:
		return nil, err
	}

	if h.Archive != archiveID && unstamped { // copied without kura.archive.json
		return nil, fmt.Errorf("%w: the loaded volume is %s of archive %s, this one is %s",
			ErrForeign, h.Volume, h.Archive, archiveID)
	}
	if h.Archive != archiveID { // assembled from two archives: corrupt, not foreign
		return nil, fmt.Errorf("volume %s: %s names archive %s but %s names %s; the volume's own metadata disagrees",
			h.Volume, headerObject, h.Archive, archiveObject, archiveID)
	}
	if h.Volume != want {
		return nil, fmt.Errorf("the drive holds volume %s but the plan expects %s; load %s",
			h.Volume, want, want)
	}

	// DESIGN §11's "volume ahead": adopting is not built, so this stops
	newest, err := newestGeneration(ctx, vol)
	if err != nil {
		return nil, err
	}
	if newest > gen {
		return nil, fmt.Errorf("volume %s holds generation %d but this run is generation %d: the volume is ahead of the catalog, which needs an explicit adopt rather than a write",
			h.Volume, newest, gen)
	}
	if unstamped {
		if err := stampArchiveHeader(ctx, vol, archiveID); err != nil {
			return nil, err
		}
	}
	return h, nil
}

func stampArchiveHeader(ctx context.Context, vol volume.Volume, archiveID string) error {
	ah := &archiveHeader{Magic: archiveMagic, Format: headerFormat, Archive: archiveID}
	if err := putJSON(ctx, vol, archiveObject, ah); err != nil {
		return fmt.Errorf("stamping the archive header on the loaded volume: %w", err)
	}
	return nil
}

// newestGeneration is answered from object names: a listing, not a read.
func newestGeneration(ctx context.Context, vol volume.Volume) (int, error) {
	objs, err := vol.List(ctx)
	if err != nil {
		return 0, err
	}
	newest := 0
	for _, o := range objs {
		if g := generationOf(o.Name); g > newest {
			newest = g
		}
	}
	return newest, nil
}

func putJSON(ctx context.Context, vol volume.Volume, name string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if err := vol.Put(ctx, name, int64(len(b)), bytes.NewReader(b)); err != nil {
		return err
	}
	return vol.Sync(ctx) // every later object depends on this identity

}
