package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"kura/internal/archive"
	"kura/internal/catalog"
	"kura/internal/plan"
	"kura/internal/workdir"
)

func TestAPauseRequestIsConsumedByTheRunThatHonoursIt(t *testing.T) {
	dir := t.TempDir()
	flag := filepath.Join(dir, workdir.PauseName)
	w := &pauseWatcher{flag: flag}

	if w.Asked() {
		t.Fatal("a write with no request against it asked to stop")
	}
	if err := os.WriteFile(flag, []byte("requested\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !w.Asked() {
		t.Fatal("the request was not noticed")
	}
	if _, err := os.Stat(flag); !os.IsNotExist(err) {
		t.Errorf("the request outlived the run that honoured it (%v); the next run would take it for a stale one", err)
	}
	if !w.Asked() {
		t.Error("the request was forgotten as soon as it was read")
	}
}

func TestAStalePauseRequestIsClearedRatherThanHonoured(t *testing.T) {
	dir := t.TempDir()
	wd := workdir.At(dir)
	if err := os.WriteFile(wd.Pause(), []byte("yesterday\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	w := watchPause(wd)
	if _, err := os.Stat(wd.Pause()); !os.IsNotExist(err) {
		t.Errorf("a stale request survived startup (%v)", err)
	}
	if w.Asked() {
		t.Error("a write stopped on its first object because of an earlier run's request")
	}
}

func TestAPauseNamesWhatItIsWaitingFor(t *testing.T) {
	w := &pauseWatcher{}
	if got := w.inFlight(); got != "the object in flight" {
		t.Errorf("before anything is placed the wait is described as %q", got)
	}
	w.Starting("data/srv/big.bin", 11<<30)
	got := w.inFlight()
	if got != "data/srv/big.bin (11.81 GB)" {
		t.Errorf("the wait is described as %q, which does not say how long it will be", got)
	}
}

// TestAPausedVolumeCountsAsAPartWrittenCycle: a plan paused on its first volume
// could be replaced, abandoning the cartridge.
func TestAPausedVolumeCountsAsAPartWrittenCycle(t *testing.T) {
	mk := func(t *testing.T, withPause bool) (*plan.Plan, []string) {
		t.Helper()
		dir := t.TempDir()
		wd := workdir.At(dir)
		p := &plan.Plan{
			Format: plan.Format, Archive: "arch", Generation: 4, ID: "plan-4",
			Volumes: []*plan.Volume{{ID: "LTO001"}, {ID: "LTO002"}},
		}
		b, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(wd.Plan(), b, 0o644); err != nil {
			t.Fatal(err)
		}
		if withPause {
			cp := &archive.Checkpoint{
				Archive: "arch", Plan: "plan-4", Generation: 4, Volume: "LTO001",
			}
			if err := archive.SaveCheckpoint(wd.Resume(), cp); err != nil {
				t.Fatal(err)
			}
		}
		cat := catalog.New()
		cat.Header.Archive = "arch"
		prev, left, err := unfinishedCycle(wd, cat)
		if err != nil {
			t.Fatal(err)
		}
		return prev, left
	}

	if prev, left := mk(t, false); prev != nil {
		t.Errorf("a cycle nothing has been written from was called part written (%v left)", left)
	}
	prev, left := mk(t, true)
	if prev == nil {
		t.Fatal("a paused first volume did not count as a part-written cycle; kura plan would abandon the cartridge")
	}
	if prev.Generation != 4 {
		t.Errorf("the unfinished cycle came back as generation %d", prev.Generation)
	}
	if len(left) != 2 {
		t.Errorf("%d volumes reported still to go, want both: %v", len(left), left)
	}
}

func TestASignalStopsTheRun(t *testing.T) {
	ctx := cancelOnSignal()
	if err := syscall.Kill(syscall.Getpid(), syscall.SIGHUP); err != nil {
		t.Skipf("cannot signal this process: %v", err)
	}
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("SIGHUP did not stop the run; a dropped session would still kill it dirty")
	}
}

func TestAnAbandonedPauseIsRetired(t *testing.T) {
	dir := t.TempDir()
	wd := workdir.At(dir)
	cp := &archive.Checkpoint{
		Archive: "arch", Plan: "plan-4", Generation: 4, Volume: "LTO007",
		Objects: []archive.Placed{{Object: "data/a.bin"}, {Object: "data/b.bin"}},
	}
	if err := archive.SaveCheckpoint(wd.Resume(), cp); err != nil {
		t.Fatal(err)
	}

	if err := retireAbandonedPause(wd, 4); err != nil {
		t.Fatal(err)
	}
	if got, _ := archive.LoadCheckpoint(wd.Resume()); got == nil {
		t.Fatal("planning the same generation threw away the pause it was meant to resume")
	}

	if err := retireAbandonedPause(wd, 5); err != nil {
		t.Fatal(err)
	}
	got, err := archive.LoadCheckpoint(wd.Resume())
	if err != nil {
		t.Fatal(err)
	}
	if got != nil {
		t.Error("an abandoned pause survived the plan that replaced its cycle")
	}
	if err := retireAbandonedPause(wd, 6); err != nil {
		t.Fatal(err)
	}
}
