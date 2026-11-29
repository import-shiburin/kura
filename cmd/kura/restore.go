package main

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"text/tabwriter"

	"kura/internal/archive"
	"kura/internal/plan"
)

type restoreOptions struct {
	state    stateFlags
	drive    driveFlags
	into     string
	noVerify bool
	atGen    int
}

func restoreFlags(argv []string) restoreOptions {
	var o restoreOptions
	fs := newFlagSet("restore")
	o.state.register(fs)
	o.drive.register(fs, "refuse to run unless the loaded volume is this one")
	fs.StringVar(&o.into, "into", "", "directory to restore into (required)")
	fs.BoolVar(&o.noVerify, "no-verify", false, "write what reads back even when its digest disagrees, to salvage damaged files")
	fs.Func("at-gen", "generation to reconstruct; default is the newest", func(s string) (err error) {
		o.atGen, err = parseGen(s)
		return err
	})
	o.drive.parse(fs, argv)
	if o.drive.mount == "" || o.into == "" {
		usageError(fs, errors.New("-mount and -into are both required"))
	}
	return o
}

func runRestore(o restoreOptions) {
	cat := loadCatalog(o.state.open())
	gen, err := inCatalog(cat, o.atGen)
	if err != nil {
		fatal(err)
	}
	vol := o.drive.open(0)
	defer vol.Close()
	ctx := cancelOnSignal()

	fmt.Fprintf(os.Stderr, "restoring generation %d from %s into %s ...\n", gen, loadedVolume(ctx, vol, o.drive.volume), o.into)
	res, err := archive.Restore(ctx, vol, cat, gen, o.into, !o.noVerify)
	if err != nil {
		fatal(err)
	}

	fmt.Printf("\n=== RESTORE %s, generation %d ===\n", res.Volume, gen)
	fmt.Printf("  %s produced, %s\n", count(int64(res.Restored), "file"), plan.FormatBytes(res.Bytes))
	for _, f := range res.Metadata {
		fmt.Printf("\n  warning: %s on this volume does not read back (%v).\n", f.Path, f.Err)
		fmt.Printf("  Its volume header still names this archive, so the restore went ahead.\n")
	}

	if len(res.Elsewhere) > 0 {
		ids := make([]string, 0, len(res.Elsewhere))
		for id := range res.Elsewhere {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		fmt.Printf("\n  Still to mount:\n")
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		for _, id := range ids {
			fmt.Fprintf(w, "    %s\t%s\n", id, count(int64(res.Elsewhere[id]), "file"))
		}
		w.Flush()
	}
	if len(res.Incomplete) > 0 {
		fmt.Printf("\n  %s span volumes and are only partly written; they keep a %s\n",
			count(int64(len(res.Incomplete)), "file"), archive.PartialSuffix)
		fmt.Printf("  suffix until the volumes holding the rest have been restored:\n")
		for _, p := range res.Incomplete {
			fmt.Printf("    %s\n", p)
		}
	}
	if len(res.Lost) > 0 {
		fmt.Printf("\n  %s CANNOT be produced: the catalog already records them as lost.\n",
			count(int64(len(res.Lost)), "file"))
		for _, p := range res.Lost {
			fmt.Printf("    %s\n", p)
		}
	}
	if len(res.Failed) > 0 {
		fmt.Printf("\n  %s FAILED:\n", count(int64(len(res.Failed)), "file"))
		for _, f := range res.Failed {
			fmt.Printf("    %s\n      via %s: %v\n", f.Path, f.Object, f.Err)
		}
	}
	if res.Stopped {
		fmt.Printf("\n  STOPPED on request: every file produced is whole, the tree is not. Run kura restore again.\n")
		os.Exit(1)
	}
	if !res.OK() {
		fmt.Printf("\n  This restore is incomplete. Nothing above was silently skipped.\n")
		os.Exit(1)
	}
	if len(res.Elsewhere) == 0 && len(res.Incomplete) == 0 {
		fmt.Printf("\n  Generation %d is complete in %s.\n", gen, o.into)
	}
}
