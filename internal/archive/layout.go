package archive

import (
	"fmt"
	"path"
	"strconv"
	"strings"

	"kura/internal/plan"
)

const (
	archiveObject    = "kura.archive.json"
	headerObject     = "kura.volume.json"
	generationPrefix = "generations/" // per-cycle metadata: the root holds only write-once identity (DESIGN §3.1)

	dataPrefix      = "data/" // so a source file named kura.volume.json cannot shadow the header
	containerPrefix = "containers/"
)

// n is the copy number (DESIGN §8.1a).
func catalogObjectName(gen, n int) string {
	return fmt.Sprintf("%sg%04d/catalog.%03d.jsonl.gz", generationPrefix, gen, n)
}

const catalogCopyBlock = 100 // copy numbers per write of a generation: the newest block is its current index

func catalogCopyNumber(name string) (gen, n int, ok bool) {
	gen = generationOf(name)
	digits, found := strings.CutPrefix(path.Base(name), "catalog.")
	if gen == 0 || !found {
		return 0, 0, false
	}
	digits, found = strings.CutSuffix(digits, ".jsonl.gz")
	if !found {
		return 0, 0, false
	}
	n, err := strconv.Atoi(digits)
	if err != nil || n < 0 {
		return 0, 0, false
	}
	return gen, n, true
}

func isGenerationObject(name string) bool {
	return strings.HasPrefix(name, generationPrefix)
}

// generationOf is 0 for anything but a per-cycle object.
func generationOf(name string) int {
	rest, ok := strings.CutPrefix(name, generationPrefix)
	if !ok {
		return 0
	}
	dir, _, ok := strings.Cut(rest, "/")
	if !ok {
		return 0
	}
	digits, ok := strings.CutPrefix(dir, "g")
	if !ok {
		return 0
	}
	gen, err := strconv.Atoi(digits)
	if err != nil || gen < 1 {
		return 0
	}
	return gen
}

// dataObjectName keeps the source path, so a volume is browsable with ordinary tools.
func dataObjectName(filePath string) string {
	return dataPrefix + plan.StoredName(filePath)
}

func fragmentObjectName(filePath string, part int) string {
	return plan.FitName(dataPrefix+plan.StoredName(filePath), fmt.Sprintf(".part%03d", part))
}
