package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"kura/internal/archive"
	"kura/internal/catalog"
	"kura/internal/plan"
	"kura/internal/scan"
	"kura/internal/workdir"
)

type planOptions struct {
	state    stateFlags
	roots    []scan.Root
	excluder *scan.Excluder

	capacity, headroom, maxGroup, splitMin, tarBelow, tarMax int64

	prefix string
	lists  string

	allowSplit, ignoreCTime, ignoreInode, force, allowEmpty, dryRun, quiet bool
}

func planFlags(argv []string) planOptions {
	flagSet := newFlagSet("plan")
	o := planOptions{capacity: 2.5e12, maxGroup: 200e9, splitMin: 100e9, tarBelow: 1e6, tarMax: 1e9}
	var patterns []string
	excludeVCS := flagSet.Bool("exclude-vcs", false, "exclude well-known version-control metadata, as if listed in an -exclude-from file")
	headroom := flagSet.String("headroom", "1%", "space held back on every volume; accepts a size or a percentage")
	flagSet.Var(sizeValue{&o.capacity}, "capacity", "capacity of a blank volume, before -headroom and the index reserve (LTO-6 native is 2.5TB)")
	flagSet.Var(sizeValue{&o.maxGroup}, "max-group", "largest subtree kept together on one volume")
	flagSet.Var(sizeValue{&o.splitMin}, "split-min", "smallest hole worth splitting a file into")
	flagSet.Var(sizeValue{&o.tarBelow}, "tar-below", "bundle files smaller than this into tar containers; 0 to store every file separately")
	flagSet.Var(sizeValue{&o.tarMax}, "tar-max", "largest amount of source data in one container")
	o.state.register(flagSet)
	flagSet.BoolVar(&o.allowSplit, "allow-split", false, "let a file span volumes to fill a hole nothing else fits")
	flagSet.BoolVar(&o.ignoreCTime, "ignore-ctime", false, "do not treat a ctime change as reason to verify a file")
	flagSet.BoolVar(&o.ignoreInode, "ignore-inode", false, "do not treat an inode change as reason to verify a file")
	flagSet.StringVar(&o.prefix, "prefix", "LTO", "volume ID prefix")
	flagSet.BoolVar(&o.dryRun, "dry-run", false, "report what a cycle would do and write nothing, not even the workdir")
	flagSet.BoolVar(&o.force, "force", false, "replace the workdir's plan even when its cycle is unfinished")
	flagSet.BoolVar(&o.allowEmpty, "allow-empty-root", false, "record files as deleted when the scan finds none of them under a root, or a mount point they were under has gone")
	flagSet.StringVar(&o.lists, "lists", "", "directory to write per-volume file lists into")
	flagSet.BoolVar(&o.quiet, "quiet", false, "suppress per-path warnings")
	flagSet.Func("root", "root to scan, repeatable; PATH or PATH=CANONICAL to record a snapshot under the live path", func(s string) error {
		r, err := scan.ParseRoot(s)
		if err != nil {
			return err
		}
		o.roots = append(o.roots, r)
		return nil
	})
	flagSet.Func("exclude-from", "file of exclusion patterns, one per line (repeatable; lists are combined)", func(path string) error {
		p, err := scan.LoadPatterns(path)
		if err != nil {
			return err
		}
		patterns = append(patterns, p...)
		return nil
	})
	parseFlags(flagSet, argv)

	if len(o.roots) == 0 {
		usageError(flagSet, errors.New("at least one -root is required"))
	}
	var err error
	if o.headroom, err = parseHeadroom(*headroom, o.capacity); err != nil {
		usageError(flagSet, fmt.Errorf("-headroom: %w", err))
	}
	if o.splitMin < 1 { // a 0-byte hole is cut into 0-byte fragments forever
		usageError(flagSet, fmt.Errorf("-split-min must be at least 1 byte, got %d", o.splitMin))
	}
	if *excludeVCS {
		patterns = append(patterns, scan.VCSPatterns...)
	}
	o.excluder = scan.NewExcluder(patterns)
	return o
}

func runPlan(o planOptions) {
	warned := 0
	onErr := func(path string, err error) {
		warned++
		if !o.quiet && warned <= 50 {
			fmt.Fprintf(os.Stderr, "warn: %s: %v\n", path, err)
		}
	}

	scanning := make([]string, len(o.roots))
	for i, r := range o.roots {
		scanning[i] = r.Scan
		if r.As != "" {
			fmt.Fprintf(os.Stderr, "reading %s, recording it as %s\n", r.Scan, r.As)
		}
	}
	// locked before the walk, a cold scan being 35 minutes; a first cycle's workdir waits for its plan
	wd, minted, fresh := o.state.locate()
	if !fresh {
		defer lock(wd).Close()
	}
	cat := loadCatalog(wd)
	prev, left, err := unfinishedCycle(wd, cat)
	switch {
	case o.force:
	case err != nil:
		fatal(fmt.Errorf("cannot tell whether the current cycle is part written: %w\n"+
			"  pass -force to replace it anyway", err))
	case prev != nil:
		fatal(fmt.Errorf("generation %d is only part written: %s still to go (%s)\n"+
			"  finish it with kura write, or pass -force to abandon it and plan a new generation",
			prev.Generation, count(int64(len(left)), "volume"), strings.Join(left, ", ")))
	}
	if len(cat.Records) == 0 {
		fmt.Fprintf(os.Stderr, "note: %s holds nothing yet; treating this as generation %d\n", wd, cat.MaxGen()+1)
	}
	remembered, err := readSourceMounts(wd.SourceMounts())
	if err != nil {
		fatal(err)
	}
	if lost, err := lostMounts(o.roots, remembered, o.excluder); err != nil {
		fatal(err)
	} else if len(lost) > 0 && !o.allowEmpty {
		fatal(fmt.Errorf("%s\n  The next write would record everything the archive holds under it as deleted. Mount it\n"+
			"  and plan again, or pass -allow-empty-root if it really is gone", strings.Join(lost, "\n  ")))
	}

	fmt.Fprintf(os.Stderr, "scanning %s ...\n", strings.Join(scanning, " "))
	started := time.Now()
	files, stats, err := scan.Walk(o.roots, o.excluder, onErr)
	if err != nil {
		fatal(err)
	}
	mounts, err := mountsUnder(o.roots, files)
	if err != nil {
		fatal(err)
	}
	fmt.Fprintf(os.Stderr, "scanned %d files (%s) in %s\n",
		stats.Files, plan.FormatBytes(stats.Bytes), time.Since(started).Round(time.Millisecond))

	delta := scan.Diff(files, cat, scan.Options{
		IgnoreCTime: o.ignoreCTime,
		IgnoreInode: o.ignoreInode,
	}, onErr)
	toWrite := delta.ToWrite()

	// before grouping: container names carry it, so later cycles cannot collide
	gen := cat.MaxGen() + 1
	lay := plan.Layout{
		Generation:   gen,
		TarBelow:     o.tarBelow,
		MaxContainer: o.tarMax,
	}
	items := plan.Group(toWrite, o.maxGroup, lay)

	p, err := plan.Pack(items, plan.PackOptions{
		Capacity:        o.capacity,
		Headroom:        o.headroom,
		AllowSplit:      o.allowSplit,
		SplitMin:        o.splitMin,
		NamePrefix:      o.prefix,
		Taken:           inventory(cat),
		MetadataReserve: metadataReserve(wd.Catalog(), len(cat.Records)+len(toWrite)),
	})
	if err != nil {
		fatal(err)
	}
	p.Generation = gen
	p.Created = time.Now().UTC().Format(time.RFC3339)
	p.ID = archive.NewArchiveID() // 16 random bytes too; the archive goes in below (DESIGN §10.2)
	p.Finalize(delta)

	writeReport(os.Stdout, p, delta, stats)
	topDirs(toWrite, o.roots, 2, 15, os.Stdout) // depth below the root, rows shown
	if warned > 50 {
		fmt.Fprintf(os.Stderr, "\n(%d more warnings suppressed)\n", warned-50)
	}

	if gone := emptiedRoots(o.roots, cat, delta); len(gone) > 0 && !o.allowEmpty {
		fatal(fmt.Errorf("%s\n  The next write would record them all as deleted: check the mounts and the -root list,\n"+
			"  or pass -allow-empty-root if they really are gone", strings.Join(gone, "\n  ")))
	}
	if missed := p.Unplaced(toWrite); len(missed) > 0 {
		fatal(unplacedError(missed))
	}

	if o.dryRun {
		fmt.Printf("\nno plan written (-dry-run)\n")
		return
	}

	if err := wd.Create(); err != nil {
		fatal(err)
	}
	if fresh {
		defer lock(wd).Close()
		if wd.Started() { // made by another plan during this one's scan
			fatal(fmt.Errorf("another kura plan started %s while this one was scanning; plan again", wd))
		}
	}
	if err := mintArchiveID(wd, cat, o.state.archive, minted); err != nil {
		fatal(err)
	}
	p.Archive = cat.Header.Archive

	if err := retireAbandonedPause(wd, p.Generation); err != nil {
		fatal(err)
	}
	if err := writeJSON(wd.Plan(), p); err != nil {
		fatal(err)
	}
	if err := writeJSON(wd.SourceMounts(), mounts); err != nil {
		fatal(err)
	}
	fmt.Printf("\nplan written to %s\n", wd.Plan())
	fmt.Printf("next: kura write -mount <where you loaded a cartridge>%s\n", o.state.selector(wd))
	if o.lists != "" {
		if err := writeLists(p, o.lists); err != nil {
			fatal(err)
		}
		fmt.Printf("per-volume file lists written to %s/\n", o.lists)
	}
}

// mintArchiveID: a workdir the operator named carries no ID in its name (DESIGN §10.3).
func mintArchiveID(wd workdir.Dir, cat *catalog.Catalog, asserted, minted string) error {
	if cat.Header.Archive != "" {
		return nil
	}
	switch {
	case wd.Archive() != "":
		cat.Header.Archive = wd.Archive()
	case asserted != "":
		cat.Header.Archive = asserted
	default:
		cat.Header.Archive = minted
	}
	return catalog.Write(wd.Catalog(), cat.Header, cat.Records)
}

// emptiedRoots names each root under which the scan found none of the files the
// archive holds there, and files under no root at all: what an unmounted source
// looks like, with no error from the walk.
func emptiedRoots(roots []scan.Root, cat *catalog.Catalog, d *scan.Delta) []string {
	rootOf := func(path string) string {
		r, _ := nearestRoot(roots, path)
		return r.Canonical()
	}
	gone := make(map[string]bool, len(d.Deleted))
	for _, rec := range d.Deleted {
		gone[rec.Path] = true
	}
	found := make(map[string]int)
	for _, r := range d.Reused {
		found[rootOf(r.From.Path)]++
	}
	held := make(map[string]int)
	example := make(map[string]string)
	for _, rec := range cat.LiveRecords() {
		root := rootOf(rec.Path)
		held[root]++
		if !gone[rec.Path] {
			found[root]++
		}
		if example[root] == "" {
			example[root] = rec.Path
		}
	}
	var out []string
	for root, n := range held {
		switch {
		case found[root] > 0:
		case root == "":
			out = append(out, fmt.Sprintf("the archive holds %s under no -root given, such as %s",
				count(int64(n), "file"), example[root]))
		default:
			out = append(out, fmt.Sprintf("the scan found none of the %s the archive holds under %s",
				count(int64(n), "file"), root))
		}
	}
	sort.Strings(out)
	return out
}

// lostMounts names each mount point the last plan found files under that is not
// one now. emptiedRoots misses a child mount failing under a root with other
// files, and a service writing into the bare mount point hides it from any test
// of the directory.
func lostMounts(roots []scan.Root, remembered []string, ex *scan.Excluder) ([]string, error) {
	type check struct{ name, at, resolved string }
	var checks []check
	for _, name := range remembered {
		r, ok := nearestRoot(roots, name)
		if !ok || name == r.Canonical() || excludedBelow(ex, name, r.Canonical()) {
			continue
		}
		at := filepath.Join(r.Scan, strings.TrimPrefix(name, r.Canonical()))
		resolved, _ := filepath.EvalSymlinks(at) // a path that is gone resolves to "", where nothing is mounted
		checks = append(checks, check{name, at, resolved})
	}
	if len(checks) == 0 {
		return nil, nil
	}
	// Read after resolving, since resolving a path is what triggers an automount.
	mounted, err := readMounts()
	if err != nil {
		return nil, fmt.Errorf("cannot tell whether the mount points under the roots are mounted: %w", err)
	}
	points := make(map[string]bool, len(mounted))
	for _, m := range mounted {
		points[m.point] = true
	}
	var lost []string
	for _, c := range checks {
		switch {
		case points[c.resolved]:
		case c.at == c.name:
			lost = append(lost, fmt.Sprintf("%s was a mount point at the last plan and is not one now", c.name))
		default:
			lost = append(lost, fmt.Sprintf("%s was a mount point at the last plan, and %s is not one", c.name, c.at))
		}
	}
	return lost, nil
}

// mountsUnder is every mount point below a root that the scan found files under,
// by its catalog path.
func mountsUnder(roots []scan.Root, files []*scan.File) ([]string, error) {
	mounted, err := readMounts()
	if err != nil {
		return nil, fmt.Errorf("cannot list the mount points under the roots: %w", err)
	}
	below := make(map[string]bool)
	for _, r := range roots {
		at, err := filepath.EvalSymlinks(r.Scan)
		if err != nil {
			return nil, err
		}
		for _, m := range mounted {
			if under(m.point, at) {
				below[filepath.Join(r.Canonical(), strings.TrimPrefix(m.point, at))] = true
			}
		}
	}
	held := make(map[string]bool)
	for _, f := range files {
		if !f.IsRegular() {
			continue
		}
		for i := strings.LastIndexByte(f.Path, '/'); i > 0; i = strings.LastIndexByte(f.Path[:i], '/') {
			if below[f.Path[:i]] {
				held[f.Path[:i]] = true
			}
		}
	}
	out := make([]string, 0, len(held))
	for m := range held {
		out = append(out, m)
	}
	sort.Strings(out)
	return out, nil
}

// nearestRoot is the root a scan reads path through when roots nest.
func nearestRoot(roots []scan.Root, path string) (scan.Root, bool) {
	var best scan.Root
	found := false
	for _, r := range roots {
		c := r.Canonical()
		if (path == c || under(path, c)) && (!found || len(c) > len(best.Canonical())) {
			best, found = r, true
		}
	}
	return best, found
}

func excludedBelow(ex *scan.Excluder, path, root string) bool {
	for p := path; p != root && p != "/"; p = filepath.Dir(p) {
		if ex.Match(p) {
			return true
		}
	}
	return false
}

func readSourceMounts(path string) ([]string, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var mounts []string
	if err := json.Unmarshal(b, &mounts); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return mounts, nil
}

// unplacedError: a plan written anyway is a cycle kura write finishes without them.
func unplacedError(missed []*scan.File) error {
	var size int64
	var shown []string
	for i, f := range missed {
		size += f.Size
		if i < 5 {
			shown = append(shown, f.Path)
		}
	}
	if len(missed) > len(shown) {
		shown = append(shown, fmt.Sprintf("and %d more", len(missed)-len(shown)))
	}
	return fmt.Errorf("%s (%s) would be left out of this cycle, so no plan was written:\n  %s",
		count(int64(len(missed)), "file"), plan.FormatBytes(size), strings.Join(shown, "\n  "))
}

// inventory is every cartridge the archive has, so no new one is named after one.
func inventory(cat *catalog.Catalog) []string {
	out := make([]string, 0, len(cat.Header.Volumes))
	for _, v := range cat.Header.Volumes {
		out = append(out, v.ID)
	}
	return out
}

// unfinishedCycle is the workdir's plan if it is part written (DESIGN §10.3).
func unfinishedCycle(wd workdir.Dir, cat *catalog.Catalog) (*plan.Plan, []string, error) {
	prev, err := loadPlan(wd.Plan())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	// A paused volume has put nothing in the catalog and still counts as started:
	// replacing a plan paused on its first volume would abandon a cartridge (DESIGN §11.1).
	cp, err := archive.ReadCheckpointHeader(wd.Resume())
	if err != nil {
		return nil, nil, err
	}
	paused := ""
	if cp != nil && cp.Generation == prev.Generation {
		paused = cp.Volume
	}

	var left []string
	written := 0
	for _, pv := range prev.Volumes {
		if alreadyWritten(cat, pv.ID, prev.Generation) {
			written++
			continue
		}
		if pv.ID == paused {
			written++
		}
		left = append(left, pv.ID)
	}
	if written == 0 || len(left) == 0 {
		return nil, nil, nil
	}
	return prev, left, nil
}

// retireAbandonedPause drops a checkpoint from a replaced cycle, which can never
// resume and would be reported on every write.
func retireAbandonedPause(wd workdir.Dir, gen int) error {
	cp, err := archive.ReadCheckpointHeader(wd.Resume())
	if err != nil || cp == nil || cp.Generation == gen {
		return err
	}
	if err := archive.RemoveCheckpoint(wd.Resume()); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr,
		"note: %s was paused part way through generation %d, and that cycle is now abandoned.\n"+
			"  %s of its own are on that cartridge with nothing indexing them, and the space\n"+
			"  cannot be reclaimed. The files themselves were never recorded, so this plan writes them again.\n",
		cp.Volume, cp.Generation, count(int64(cp.Count), "object"))
	return nil
}

// writeJSON replaces path whole or not at all: a plan cut short could no longer
// refuse to abandon its cycle.
func writeJSON(path string, v any) error {
	return catalog.WriteFile(path, func(w io.Writer) error {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(v)
	})
}

// writeLists emits each volume's entries as tab-separated size, byte range and
// path, the lists/*.files format; a whole file's range is "-".
func writeLists(p *plan.Plan, dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, v := range p.Volumes {
		var b strings.Builder
		fmt.Fprintf(&b, "# volume %s\tused %s\tfree %s\n# size\trange\tpath\n", v.ID, plan.FormatBytes(v.Used), plan.FormatBytes(v.Free()))
		for _, e := range v.Entries {
			rng := "-"
			if e.Split() {
				rng = fmt.Sprintf("%d:%d/part%d-of-%d", e.Offset, e.Offset+e.Size, e.Part, e.OfParts)
			}
			fmt.Fprintf(&b, "%d\t%s\t%s\n", e.Size, rng, e.Path)
		}
		if err := os.WriteFile(filepath.Join(dir, v.ID+".files"), []byte(b.String()), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// metadataReserve: the catalog file lacks this cycle's records, so a per-record estimate is the floor.
func metadataReserve(catalogPath string, records int) int64 {
	size := int64(records) * 122 // gzipped bytes a record, the top of 115–122 measured over the real archive's paths
	if fi, err := os.Stat(catalogPath); err == nil {
		size = max(size, fi.Size())
	}
	return (size*archive.CatalogCopies)*3/2 + (1 << 20) // half again as slack: running short fails a write mid-cartridge
}

func pct(part, whole int64) string {
	if whole == 0 {
		return "  0.0%"
	}
	return fmt.Sprintf("%5.1f%%", 100*float64(part)/float64(whole))
}

func writeReport(w io.Writer, p *plan.Plan, d *scan.Delta, stats *scan.Stats) {
	fmt.Fprintf(w, "\n=== SCAN ===\n")
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "  regular files\t%d\t%s\n", stats.Files, plan.FormatBytes(stats.Bytes))
	fmt.Fprintf(tw, "  directories\t%d\t\n", stats.Dirs)
	fmt.Fprintf(tw, "  symlinks\t%d\t\n", stats.Symlinks)
	fmt.Fprintf(tw, "  hardlinked dupes\t%d\t(data stored once)\n", stats.HardLinks)
	fmt.Fprintf(tw, "  excluded\t%d\t\n", stats.Excluded)
	fmt.Fprintf(tw, "  unreadable\t%d\t\n", stats.Errors)
	tw.Flush()
	for _, r := range stats.SkippedRoots {
		fmt.Fprintf(w, "  ! root %s skipped: already covered by another root\n", r)
	}

	fmt.Fprintf(w, "\n=== DELTA vs CATALOG (generation %d) ===\n", p.Generation-1)
	tw = tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "  unchanged\t%d\t%s\t%s of scan\n", d.UnchangedFiles, plan.FormatBytes(d.UnchangedBytes), pct(d.UnchangedBytes, stats.Bytes))
	fmt.Fprintf(tw, "  new\t%d\t%s\t%s of scan\n", len(d.New), plan.FormatBytes(d.NewBytes), pct(d.NewBytes, stats.Bytes))
	fmt.Fprintf(tw, "  modified\t%d\t%s\t%s of scan\n", len(d.Modified), plan.FormatBytes(d.ModifiedBytes), pct(d.ModifiedBytes, stats.Bytes))
	fmt.Fprintf(tw, "  already written\t%d\t%s\tmoved, copied, or re-added\n", len(d.Reused), plan.FormatBytes(d.ReusedBytes))
	fmt.Fprintf(tw, "  deleted\t%d\t%s\ttombstoned, data retained\n", len(d.Deleted), plan.FormatBytes(d.DeletedBytes))
	tw.Flush()
	if d.HashedFiles > 0 {
		fmt.Fprintf(w, "  (opened %d files to check moves, copies and ctime or inode changes, reading %s)\n", d.HashedFiles, plan.FormatBytes(d.HashedBytes))
	}
	if d.ReplacingLost > 0 { // damage, not activity: the visible effect of DESIGN §5.1's self-healing
		fmt.Fprintf(w, "  %d of those rewrites are replacing copies recorded as lost,\n", d.ReplacingLost)
		fmt.Fprintf(w, "      not files that changed. Check the volumes they were on.\n")
	}
	if d.Incomplete > 0 {
		fmt.Fprintf(w, "  %d of those rewrites are split files that were only partly stored,\n", d.Incomplete)
		fmt.Fprintf(w, "      not files that changed.\n")
	}
	if d.Unknown > 0 { // otherwise a silent non-deletion
		fmt.Fprintf(w, "  %s could not be read, so nothing under them was treated as deleted.\n",
			count(d.Unknown, "path"))
		fmt.Fprintf(w, "      Fix the access and re-plan if anything under them really has gone away.\n")
	}
	if d.Suspect > 0 {
		fmt.Fprintf(w, "  %d files had a ctime or inode mismatch despite matching size and mtime:\n", d.Suspect)
		fmt.Fprintf(w, "      %d genuinely changed (an mtime-only check would have missed these)\n", d.CaughtByCTime)
		fmt.Fprintf(w, "      %d verified identical, metadata refreshed, nothing rewritten\n", int64(len(d.Refreshed)))
		if d.Unverifiable > 0 {
			fmt.Fprintf(w, "      %d had no stored digest to check against or could not be read, rewritten to be safe\n", d.Unverifiable)
		}
	}

	var items, capacity, reserved, unused int64
	split := make(map[string]bool)
	for _, v := range p.Volumes {
		items += int64(len(v.Items))
		capacity += v.Capacity
		reserved += v.Reserved
		unused += v.Free()
		for _, sp := range v.Splits {
			split[sp.Path] = true
		}
	}
	fmt.Fprintf(w, "\n=== TO WRITE ===\n")
	fmt.Fprintf(w, "  %s in %d files, grouped into %d items\n", plan.FormatBytes(d.WriteBytes()), len(d.New)+len(d.Modified), items)
	if d.ReusedBytes > 0 {
		fmt.Fprintf(w, "  %s avoided; those bytes are already written\n", plan.FormatBytes(d.ReusedBytes))
	}

	fmt.Fprintf(w, "\n=== VOLUMES ===\n")
	tw = tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "  VOLUME\tUSED\tFREE\tFILL\tITEMS\tSPLIT\n")
	for _, v := range p.Volumes {
		fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%d\t%d\n",
			v.ID, plan.FormatBytes(v.Used), plan.FormatBytes(v.Free()),
			pct(v.Used, v.Capacity), len(v.Items), len(v.Splits))
	}
	tw.Flush()

	fmt.Fprintf(w, "\n=== FILL EFFICIENCY ===\n")
	tw = tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "  volumes\t%d\t\n", len(p.Volumes))
	fmt.Fprintf(tw, "  usable capacity\t%s\t\n", plan.FormatBytes(capacity))
	fmt.Fprintf(tw, "  held for headroom and index\t%s\t%s of raw\n", plan.FormatBytes(reserved), pct(reserved, capacity+reserved))
	fmt.Fprintf(tw, "  written\t%s\t%s of usable\n", plan.FormatBytes(d.WriteBytes()), pct(d.WriteBytes(), capacity))
	fmt.Fprintf(tw, "  left unused\t%s\t%s of usable\n", plan.FormatBytes(unused), pct(unused, capacity))
	if len(p.Volumes) > 0 {
		fmt.Fprintf(tw, "  unused per volume\t%s\t\n", plan.FormatBytes(unused/int64(len(p.Volumes))))
	}
	fmt.Fprintf(tw, "  files split\t%d\t\n", len(split))
	fmt.Fprintf(tw, "  volumes saved by splitting\t%d\t\n", p.SavedBySplit)
	tw.Flush()

	if len(p.Volumes) > 1 { // the last volume is expected to be part empty
		var closed, closedCap int64
		for _, v := range p.Volumes[:len(p.Volumes)-1] {
			closed += v.Free()
			closedCap += v.Capacity
		}
		fmt.Fprintf(w, "\n  Excluding the final volume: %s stranded across %d volumes, %s.\n",
			plan.FormatBytes(closed), len(p.Volumes)-1, pct(closed, closedCap))
	}
}

// topDirs counts depth from the scan root, so /storage and /mnt/backups/storage
// group at the same level.
func topDirs(files []*scan.File, roots []scan.Root, depth, n int, w io.Writer) {
	if len(files) == 0 {
		return
	}
	byDir := make(map[string]int64)
	counts := make(map[string]int64)
	for _, f := range files {
		byDir[groupKey(f.Path, roots, depth)] += f.Size
		counts[groupKey(f.Path, roots, depth)]++
	}
	keys := make([]string, 0, len(byDir))
	for k := range byDir {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return byDir[keys[i]] > byDir[keys[j]] })
	if len(keys) > n {
		keys = keys[:n]
	}

	fmt.Fprintf(w, "\n=== LARGEST IN WRITE SET (%d levels below the root) ===\n", depth)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for _, k := range keys {
		fmt.Fprintf(tw, "  %s\t%s\t%d files\n", k, plan.FormatBytes(byDir[k]), counts[k])
	}
	tw.Flush()
}

// groupKey truncates a path to depth components below its root.
func groupKey(path string, roots []scan.Root, depth int) string {
	r, _ := nearestRoot(roots, path)
	root := strings.TrimSuffix(r.Canonical(), "/")
	rest := strings.TrimPrefix(strings.TrimPrefix(path, root), "/")
	parts := strings.Split(rest, "/")
	parts = parts[:len(parts)-1] // by directory: a shallow file is reported under its parent
	if len(parts) > depth {
		parts = parts[:depth]
	}
	if len(parts) == 0 {
		return root + "/"
	}
	return root + "/" + strings.Join(parts, "/")
}

// parseHeadroom accepts a size or a percentage of capacity, under 100%.
func parseHeadroom(s string, capacity int64) (int64, error) {
	num, ok := strings.CutSuffix(s, "%")
	if !ok {
		return parseSize(s)
	}
	v, err := strconv.ParseFloat(num, 64)
	if err != nil {
		return 0, err
	}
	if !(v >= 0 && v < 100) { // written so that NaN fails it too
		return 0, fmt.Errorf("%q must be at least 0%% and under 100%%", s)
	}
	return int64(float64(capacity) * v / 100), nil
}

// parseSize takes decimal (GB = 10^9, as capacities are quoted) and binary (GiB) suffixes.
func parseSize(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("empty size")
	}
	i := 0
	for i < len(s) && (s[i] >= '0' && s[i] <= '9' || s[i] == '.') {
		i++
	}
	v, err := strconv.ParseFloat(s[:i], 64)
	if err != nil {
		return 0, fmt.Errorf("bad number in %q", s)
	}
	var mult float64
	switch strings.ToUpper(strings.TrimSpace(s[i:])) {
	case "", "B":
		mult = 1
	case "K", "KB":
		mult = 1e3
	case "M", "MB":
		mult = 1e6
	case "G", "GB":
		mult = 1e9
	case "T", "TB":
		mult = 1e12
	case "KIB":
		mult = 1 << 10
	case "MIB":
		mult = 1 << 20
	case "GIB":
		mult = 1 << 30
	case "TIB":
		mult = 1 << 40
	default:
		return 0, fmt.Errorf("unknown unit in %q", s)
	}
	n := v * mult
	if n >= 1<<63 {
		return 0, fmt.Errorf("%q is too large", s)
	}
	return int64(n), nil
}
