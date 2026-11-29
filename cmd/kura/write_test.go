package main

import (
	"strings"
	"testing"

	"kura/internal/catalog"
	"kura/internal/plan"
)

func catalogWith(archive string, gens ...catalog.GenerationInfo) *catalog.Catalog {
	c := catalog.New()
	c.Header.Archive = archive
	c.Header.Timeline = gens
	return c
}

// TestPlanFromAnotherArchiveIsRefused: one archive's plan run against another's
// catalog stamped a cartridge with both identities, and verify called it Clean.
func TestPlanFromAnotherArchiveIsRefused(t *testing.T) {
	p := &plan.Plan{Generation: 4, Archive: "aaaa", ID: "plan-a"}
	err := checkPlanCatalog(p, catalogWith("bbbb"), "other.jsonl.gz")
	if err == nil {
		t.Fatal("a plan for archive aaaa was accepted against archive bbbb")
	}
	for _, want := range []string{"aaaa", "bbbb", "other.jsonl.gz"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal must name %q so the operator can tell which pair is wrong: %v", want, err)
		}
	}
}

func TestPlanFromAnotherCycleIsRefused(t *testing.T) {
	p := &plan.Plan{Generation: 1, Archive: "bbbb", ID: "plan-a"}
	cat := catalogWith("bbbb", catalog.GenerationInfo{Gen: 1, Plan: "plan-b", Volumes: []string{"BBB001"}})

	err := checkPlanCatalog(p, cat, "other.jsonl.gz")
	if err == nil {
		t.Fatal("a plan was accepted into a generation another plan had started")
	}
	if !strings.Contains(err.Error(), "BBB001") {
		t.Errorf("the refusal must name what the other plan already wrote: %v", err)
	}
}

func TestResumingTheSameCycleIsAllowed(t *testing.T) {
	p := &plan.Plan{Generation: 1, Archive: "aaaa", ID: "plan-a"}
	cat := catalogWith("aaaa", catalog.GenerationInfo{Gen: 1, Plan: "plan-a", Volumes: []string{"AAA001"}})

	if err := checkPlanCatalog(p, cat, "catalog.jsonl.gz"); err != nil {
		t.Fatalf("volume 2 of a cycle was refused its own plan: %v", err)
	}
}

func TestInterruptedFirstWriteIsStillResumable(t *testing.T) {
	p := &plan.Plan{Generation: 1, Archive: "aaaa", ID: "plan-a"}
	cat := catalogWith("aaaa") // ID stamped, nothing written yet

	if err := checkPlanCatalog(p, cat, "catalog.jsonl.gz"); err != nil {
		t.Fatalf("an interrupted first write could not be resumed: %v", err)
	}
}

func TestPlanWithoutIdentityIsRefused(t *testing.T) {
	cat := catalogWith("aaaa", catalog.GenerationInfo{Gen: 2, Plan: "plan-b", Volumes: []string{"AAA001"}})

	if err := checkPlanCatalog(&plan.Plan{Generation: 2, ID: "plan-b"}, cat, "catalog.jsonl.gz"); err == nil {
		t.Error("a plan that names no archive was accepted")
	}
	if err := checkPlanCatalog(&plan.Plan{Generation: 2, Archive: "aaaa"}, cat, "catalog.jsonl.gz"); err == nil {
		t.Error("a plan with no ID was accepted into a cycle another plan started")
	}
}

func TestOtherGenerationsInTheTimelineAreIgnored(t *testing.T) {
	p := &plan.Plan{Generation: 3, Archive: "aaaa", ID: "plan-c"}
	cat := catalogWith("aaaa",
		catalog.GenerationInfo{Gen: 1, Plan: "plan-a"},
		catalog.GenerationInfo{Gen: 2, Plan: "plan-b"},
	)

	if err := checkPlanCatalog(p, cat, "catalog.jsonl.gz"); err != nil {
		t.Fatalf("a new generation was refused over its predecessors' plans: %v", err)
	}
}

// TestAMovedFileDoesNotMarkItsOldCartridgeWritten: a moved file's record made
// the cartridge holding its bytes look written, and write skipped that volume.
func TestAMovedFileDoesNotMarkItsOldCartridgeWritten(t *testing.T) {
	cat := catalogWith("aaaa", catalog.GenerationInfo{Gen: 2, Volumes: []string{"LTO001"}})
	cat.Add(&catalog.Record{Path: "/storage/moved", Size: 1, Volume: "LTO002", Gen: 2})
	p := &plan.Plan{Generation: 2, Volumes: []*plan.Volume{{ID: "LTO001"}, {ID: "LTO002"}}}

	if alreadyWritten(cat, "LTO002", 2) {
		t.Error("LTO002 holds a record of generation 2 but generation 2 has not written it")
	}
	if pv := pickVolume(p, cat, ""); pv == nil || pv.ID != "LTO002" {
		t.Errorf("the next volume to write is %v, want LTO002", pv)
	}
}

// TestAPlanForAnOlderGenerationIsRefused: a generation-2 plan still ran after
// generation 3 was written, rewriting history.
func TestAPlanForAnOlderGenerationIsRefused(t *testing.T) {
	cat := catalogWith("aaaa", catalog.GenerationInfo{Gen: 2, Plan: "plan-2", Volumes: []string{"LTO002"}})
	cat.Add(&catalog.Record{Path: "/storage/a", Size: 1, Volume: "LTO003", Gen: 3})
	if err := checkPlanCatalog(&plan.Plan{Generation: 2, Archive: "aaaa", ID: "plan-2"}, cat, "/w"); err == nil {
		t.Error("a plan for generation 2 was accepted by a catalog at generation 3")
	}
	if err := checkPlanCatalog(&plan.Plan{Generation: 3, Archive: "aaaa", ID: "plan-3"}, cat, "/w"); err != nil {
		t.Errorf("the current generation's plan was refused: %v", err)
	}
}
