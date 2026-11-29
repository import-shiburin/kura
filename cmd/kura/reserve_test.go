package main

import (
	"path/filepath"
	"testing"

	"kura/internal/archive"
	"kura/internal/catalog"
)

// TestAFirstCycleReservesRoomForItsWholeCatalog: sized off a bare header, the
// reserve was the 1 MiB floor and a full volume failed writing its index.
func TestAFirstCycleReservesRoomForItsWholeCatalog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "catalog.jsonl.gz")
	h := catalog.Header{Format: catalog.Format, Archive: "0123456789abcdef0123456789abcdef"}
	if err := catalog.Write(path, h, nil); err != nil {
		t.Fatal(err)
	}

	const records = 20000
	const measured = 115 // gzipped bytes a record, the low end measured over the real archive's paths
	if got, want := metadataReserve(path, records), int64(records*archive.CatalogCopies*measured); got < want {
		t.Errorf("reserved %d B for %d records in %d copies, under the %d B they were measured to take",
			got, records, archive.CatalogCopies, want)
	}
}
