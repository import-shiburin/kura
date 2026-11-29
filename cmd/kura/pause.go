package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"kura/internal/archive"
	"kura/internal/plan"
	"kura/internal/workdir"
)

type pauseOptions struct {
	state stateFlags
	clear bool
}

func pauseFlags(argv []string) pauseOptions {
	fs := newFlagSet("pause")
	var o pauseOptions
	o.state.register(fs)
	fs.BoolVar(&o.clear, "clear", false, "withdraw a request instead of making one")
	parseFlags(fs, argv)
	return o
}

func runPause(o pauseOptions) {
	wd := o.state.open()
	path := wd.Pause()

	if o.clear {
		switch err := os.Remove(path); {
		case err == nil:
			fmt.Printf("withdrawn; any write in %s runs on\n", wd)
		case os.IsNotExist(err):
			fmt.Printf("nothing to withdraw: no pause was requested in %s\n", wd)
		default:
			fatal(err)
		}
		reportPaused(wd, o.state.selector(wd))
		return
	}

	body := fmt.Sprintf("requested %s\n", time.Now().UTC().Format(time.RFC3339))
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		fatal(err)
	}
	fmt.Printf("asked the write in %s to stop at the next object boundary.\n", wd)
	fmt.Printf("  With no write running, the next one clears the request.\n")
	reportPaused(wd, o.state.selector(wd))
}

func reportPaused(wd workdir.Dir, selector string) {
	cp, err := archive.ReadCheckpointHeader(wd.Resume())
	if err != nil || cp == nil {
		return
	}
	fmt.Printf("\n  %s is paused at generation %d: %s placed, %d of its entries still to go, as of %s\n",
		cp.Volume, cp.Generation, count(int64(cp.Count), "object"), cp.Remaining, cp.Paused)
	fmt.Printf("  Resume it by loading that cartridge and running kura write -mount <where you loaded it>%s -volume %s.\n", selector, cp.Volume)
}

// pauseWatcher turns a signal at the terminal, or kura pause for a write with
// no terminal, into the one predicate the writer polls.
type pauseWatcher struct {
	flag  string // the workdir's PAUSE file
	asked atomic.Bool

	mu      sync.Mutex
	current string // the object in flight, so a pause can say what it waits for
	size    int64
}

// watchPause clears a request left by an earlier run: today's write stopping
// on its first object for yesterday's request would be a trap.
func watchPause(wd workdir.Dir) *pauseWatcher {
	p := &pauseWatcher{flag: wd.Pause()}
	switch err := os.Remove(p.flag); {
	case err == nil:
		fmt.Fprintf(os.Stderr, "clearing a pause request left over from an earlier run\n")
	case !errors.Is(err, fs.ErrNotExist):
		fatal(err)
	}

	ch := make(chan os.Signal, 2)
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP) // a dropped session too: a clean stop beats dying dirty
	go func() {
		for sig := range ch {
			if p.asked.Load() {
				fmt.Fprintf(os.Stderr, "\nsecond %s: stopping now; the next run reads back what this one placed\n", sig)
				os.Exit(1)
			}
			p.request(sig.String(), true)
		}
	}()
	return p
}

func (p *pauseWatcher) Asked() bool {
	if p.asked.Load() {
		return true
	}
	if _, err := os.Stat(p.flag); err != nil {
		return false
	}
	os.Remove(p.flag) // consumed, so nothing later takes an honoured request for an outstanding one
	p.request("kura pause", false)
	return true
}

// request acknowledges the first stop request, naming the object in flight:
// for a 10 GiB file the stop is minutes away, and a quiet run would look hung.
func (p *pauseWatcher) request(reason string, bySignal bool) {
	if p.asked.Swap(true) {
		return
	}
	again := ""
	if bySignal {
		again = "; press Ctrl-C again to stop now"
	}
	fmt.Fprintf(os.Stderr, "\n%s: pausing after %s%s\n", reason, p.inFlight(), again)
}

func (p *pauseWatcher) Starting(name string, size int64) {
	p.mu.Lock()
	p.current, p.size = name, size
	p.mu.Unlock()
}

func (p *pauseWatcher) inFlight() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.current == "" {
		return "the object in flight"
	}
	return fmt.Sprintf("%s (%s)", p.current, plan.FormatBytes(p.size))
}

// cancelOnSignal is all verify and restore need: they write nothing a stop
// could leave half done, and check the context between objects.
func cancelOnSignal() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan os.Signal, 2)
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		sig := <-ch
		fmt.Fprintf(os.Stderr, "\n%s: stopping after the object in flight; nothing is left half written\n", sig)
		cancel()
	}()
	return ctx
}
