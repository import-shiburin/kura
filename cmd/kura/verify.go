package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"kura/internal/archive"
	"kura/internal/catalog"
	"kura/internal/plan"
	"kura/internal/volume"
)

type verifyOptions struct {
	state  stateFlags
	drive  driveFlags
	noMark bool
}

func verifyFlags(argv []string) verifyOptions {
	var o verifyOptions
	fs := newFlagSet("verify")
	o.state.register(fs)
	o.drive.register(fs, "refuse to run unless the loaded volume is this one")
	fs.BoolVar(&o.noMark, "no-mark", false, "report failures without recording them in the catalog")
	o.drive.parse(fs, argv)
	if o.drive.mount == "" {
		usageError(fs, errors.New("-mount is required"))
	}
	return o
}

func runVerify(o verifyOptions) {
	wd := o.state.open()
	defer lock(wd).Close()
	cat := loadCatalog(wd)
	vol := o.drive.open(0)
	defer vol.Close()
	ctx := cancelOnSignal()

	fmt.Fprintf(os.Stderr, "verifying %s ...\n", loadedVolume(ctx, vol, o.drive.volume))
	started := time.Now()
	res, err := archive.Verify(ctx, vol, cat, !o.noMark)
	if err != nil {
		fatal(err)
	}
	elapsed := time.Since(started)

	if !o.noMark {
		if err := catalog.Write(wd.Catalog(), cat.Header, cat.Records); err != nil {
			fatal(err)
		}
	}

	fmt.Printf("\n=== VERIFY %s ===\n", res.Volume)
	fmt.Printf("  %s checked, %s\n", count(int64(res.Checked), "object"), plan.FormatBytes(res.Bytes))
	if res.Bytes > 0 { // a slowing drive is the earliest warning there is, as a series (DESIGN §8.1)
		fmt.Printf("  %s at %s/s; record this, the trend is the signal\n",
			elapsed.Round(time.Millisecond), plan.FormatBytes(int64(float64(res.Bytes)/max(elapsed.Seconds(), 0.001))))
	}
	if len(res.Unclaimed) > 0 {
		fmt.Printf("\n  %s on the volume that no record accounts for:\n", count(int64(len(res.Unclaimed)), "object"))
		for _, n := range res.Unclaimed {
			fmt.Printf("    %s\n", n)
		}
		fmt.Printf("  Left alone: the catalog lost track of a write, which is worth looking at.\n")
	}
	if len(res.Superseded) > 0 {
		fmt.Printf("\n  %s left by an earlier write of the same generation, superseded and not checked:\n",
			count(int64(len(res.Superseded)), "catalog object"))
		for _, n := range res.Superseded {
			fmt.Printf("    %s\n", n)
		}
	}
	if len(res.Recovered) > 0 {
		fmt.Printf("\n  %s marked lost read back as recorded, and are no longer marked:\n", count(int64(len(res.Recovered)), "file"))
		for _, p := range res.Recovered {
			fmt.Printf("    %s\n", p)
		}
	}
	if res.Stopped {
		fmt.Printf("\n  STOPPED before the whole volume was read, so this is not a verdict on %s.\n", res.Volume)
		if res.Failed() {
			fmt.Printf("\n  What it did read found %s:\n", count(int64(len(res.Findings)+len(res.Metadata)), "problem"))
			for _, f := range append(res.Findings, res.Metadata...) {
				fmt.Printf("    %s\n      via %s: %v\n", f.Path, f.Object, f.Err)
			}
			if len(res.Findings) > 0 && !o.noMark {
				fmt.Printf("  Files whose objects failed are marked lost in the catalog, so the next plan re-sources them.\n")
			}
		}
		os.Exit(1)
	}
	if !res.Failed() {
		fmt.Printf("\n  Clean.\n")
		return
	}

	if len(res.Metadata) > 0 {
		fmt.Printf("\n  %s of the volume's own bookkeeping did not read back:\n", count(int64(len(res.Metadata)), "object"))
		for _, f := range res.Metadata {
			fmt.Printf("    %s: %v\n", f.Path, f.Err)
		}
		fmt.Printf("  No file depends on these, so nothing was marked lost; the cartridge is worth migrating.\n")
	}
	if len(res.Findings) > 0 {
		fmt.Printf("\n  %s FAILED to read back as recorded:\n", count(int64(len(res.Findings)), "object"))
		for _, f := range res.Findings {
			fmt.Printf("    %s\n      via %s: %v\n", f.Path, f.Object, f.Err)
		}
		if !o.noMark {
			fmt.Printf("\n  Marked lost in the catalog, so the next plan re-sources them; kura at-gen shows\n")
			fmt.Printf("  what history this costs. Try another drive first: one may read what another cannot.\n")
		}
	}
	os.Exit(1)
}

func loadedVolume(ctx context.Context, vol volume.Volume, want string) string {
	id, err := archive.VolumeIDOn(ctx, vol)
	if err != nil {
		fatal(err)
	}
	switch {
	case id == "": // past here a blank drive surfaces as a header error
		fatal(fmt.Errorf("the loaded volume is blank; there is nothing on it to read"))
	case want != "" && id != want:
		fatal(fmt.Errorf("the drive holds volume %s but -volume asked for %s", id, want))
	}
	return id
}
