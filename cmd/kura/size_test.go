package main

import (
	"testing"

	"kura/internal/catalog"
)

func TestParseSize(t *testing.T) {
	cases := map[string]int64{
		"0":       0,
		"512":     512,
		"1KB":     1_000,
		"2.5TB":   2_500_000_000_000,
		"200GB":   200_000_000_000,
		"1MiB":    1 << 20,
		"1GiB":    1 << 30,
		"  4 GB ": 4_000_000_000,
	}
	for in, want := range cases {
		got, err := parseSize(in)
		if err != nil {
			t.Errorf("parseSize(%q): %v", in, err)
			continue
		}
		if got != want {
			t.Errorf("parseSize(%q) = %d, want %d", in, got, want)
		}
	}
	// the last three parsed to -2^63 with no error
	for _, bad := range []string{"", "abc", "10XB", "GB", "99999999999999999999", "9223372036854775807", "10000000TB"} {
		if _, err := parseSize(bad); err == nil {
			t.Errorf("parseSize(%q) should have failed", bad)
		}
	}
}

func TestParseGenRejectsNonPositive(t *testing.T) {
	if got, err := parseGen("3"); err != nil || got != 3 {
		t.Errorf("parseGen(\"3\") = %d, %v", got, err)
	}
	for _, bad := range []string{"0", "-1", "", "two"} {
		if _, err := parseGen(bad); err == nil {
			t.Errorf("parseGen(%q) should have failed", bad)
		}
	}
}

// TestHeadroomLeavesTheVolumeSomething: -5% planned 2.625 TB onto 2.5 TB
// cartridges, and 100% planned a cycle of nothing.
func TestHeadroomLeavesTheVolumeSomething(t *testing.T) {
	const capacity = 2_500_000_000_000
	for _, bad := range []string{"-5%", "-0.1%", "NaN%", "Inf%", "100%", "150%"} {
		if n, err := parseHeadroom(bad, capacity); err == nil {
			t.Errorf("parseHeadroom(%q) = %d, want a refusal", bad, n)
		}
	}
	for in, want := range map[string]int64{"0%": 0, "1%": 25_000_000_000, "99.9%": 2_497_500_000_000, "0": 0, "25GB": 25_000_000_000} {
		if got, err := parseHeadroom(in, capacity); err != nil || got != want {
			t.Errorf("parseHeadroom(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
}

// TestAGenerationMustBeOneTheCatalogHas: at-gen 99 printed generation 1's tree
// under the heading for 99 and exited 0.
func TestAGenerationMustBeOneTheCatalogHas(t *testing.T) {
	cat := catalog.New()
	if _, err := inCatalog(cat, 0); err == nil {
		t.Error("an empty catalog offered a generation")
	}
	cat.Add(&catalog.Record{Path: "/a", Gen: 2}, &catalog.Record{Path: "/b", Gen: 1})
	for in, want := range map[int]int{0: 2, 1: 1, 2: 2} {
		if got, err := inCatalog(cat, in); err != nil || got != want {
			t.Errorf("inCatalog(%d) = %d, %v; want %d", in, got, err, want)
		}
	}
	if _, err := inCatalog(cat, 3); err == nil {
		t.Error("generation 3 was accepted from a catalog whose newest is 2")
	}
}
