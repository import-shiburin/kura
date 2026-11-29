package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"kura/internal/catalog"
	"kura/internal/plan"
)

func stateOnlyFlags(name string, argv []string) stateFlags {
	fs := newFlagSet(name)
	var state stateFlags
	state.register(fs)
	parseFlags(fs, argv)
	return state
}

type atGenOptions struct {
	state stateFlags
	gen   int
}

func atGenFlags(argv []string) atGenOptions {
	fs := newFlagSet("at-gen")
	var o atGenOptions
	o.state.register(fs)
	fs.Parse(argv)
	if fs.NArg() != 1 {
		usageError(fs, errors.New("exactly one GENERATION is required"))
	}
	var err error
	if o.gen, err = parseGen(fs.Arg(0)); err != nil {
		usageError(fs, err)
	}
	return o
}

func runVolumes(state stateFlags) {
	cat := loadCatalog(state.open())

	if len(cat.Header.Volumes) == 0 {
		fmt.Println("no volumes recorded yet")
		return
	}
	inventory := append([]catalog.VolumeInfo(nil), cat.Header.Volumes...)
	sort.Slice(inventory, func(i, j int) bool { return inventory[i].ID < inventory[j].ID })

	fmt.Printf("\n=== VOLUMES (archive %s) ===\n", cat.Header.Archive)
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintf(w, "  VOLUME\tOBJECTS\tSIZE\tWRITTEN\tLAST VERIFIED\tLOST\n")
	due := dueForVerify(inventory, verifyEvery, time.Now())
	owed := make(map[string]bool, len(due))
	for _, id := range due {
		owed[id] = true
	}
	for _, v := range inventory {
		lost := 0
		for _, r := range cat.OnVolume(v.ID) {
			if r.IsLost() {
				lost++
			}
		}
		verified := v.LastVerified
		switch {
		case verified == "":
			verified = "never"
		case owed[v.ID]:
			verified += "  (overdue)"
		}
		lostCol := ""
		if lost > 0 {
			lostCol = fmt.Sprint(lost)
		}
		fmt.Fprintf(w, "  %s\t%d\t%s\t%s\t%s\t%s\n",
			v.ID, v.Objects, plan.FormatBytes(v.Bytes), orDash(v.Written), verified, lostCol)
	}
	w.Flush()

	if len(due) > 0 {
		// a scrub of everything is days, so the question is what to load next (DESIGN §8)
		fmt.Printf("\n  Most overdue first: %v\n", due)
		fmt.Printf("  kura verify -mount <where you loaded %s>\n", due[0])
	}
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

const verifyEvery = 180 * 24 * time.Hour

// dueForVerify is the volumes owed a scrub, most overdue first: never verified
// before verified too long ago. An unreadable date counts as never.
func dueForVerify(vols []catalog.VolumeInfo, window time.Duration, now time.Time) []string {
	type owed struct {
		id    string
		never bool
		since string // RFC3339 in UTC, as written, so it sorts as text
	}
	var due []owed
	for _, v := range vols {
		t, err := time.Parse(time.RFC3339, v.LastVerified)
		switch {
		case err != nil:
			due = append(due, owed{v.ID, true, v.Written})
		case now.Sub(t) > window:
			due = append(due, owed{v.ID, false, v.LastVerified})
		}
	}
	sort.SliceStable(due, func(i, j int) bool {
		if due[i].never != due[j].never {
			return due[i].never
		}
		return due[i].since < due[j].since
	})
	ids := make([]string, len(due))
	for i, d := range due {
		ids[i] = d.id
	}
	return ids
}

func runHistory(state stateFlags) {
	cat := loadCatalog(state.open())
	writeHistory(os.Stdout, cat)
}

func runAtGen(o atGenOptions) {
	cat := loadCatalog(o.state.open())
	gen, err := inCatalog(cat, o.gen)
	if err != nil {
		fatal(err)
	}
	// non-zero on holes, so a scripted restore check fails loudly (DESIGN §5.1)
	if writeStateAt(os.Stdout, cat, gen) > 0 {
		os.Exit(1)
	}
}

func writeHistory(w io.Writer, cat *catalog.Catalog) {
	latest := cat.MaxGen()
	if latest == 0 {
		fmt.Fprintf(w, "\n=== HISTORY ===\n  catalog is empty\n")
		return
	}
	dates := make(map[int]string, len(cat.Header.Timeline))
	volumes := make(map[int][]string, len(cat.Header.Timeline))
	for _, g := range cat.Header.Timeline {
		dates[g.Gen] = g.Written
		volumes[g.Gen] = g.Volumes
	}

	fmt.Fprintf(w, "\n=== HISTORY ===\n")
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "  GEN\tWRITTEN\tFILES\tSIZE\tADDED\tREMOVED\tLOST\tVOLUMES\n")
	for g := 1; g <= latest; g++ {
		state := cat.At(g)
		var bytes, added, removed, lost int64
		for _, r := range state {
			bytes += r.Size
			if r.Gen == g {
				added++
			}
			if r.IsLost() {
				lost++
			}
		}
		for _, r := range cat.Records {
			if r.DeletedGen == g {
				removed++
			}
		}
		when := orDash(dates[g])
		fmt.Fprintf(tw, "  %d\t%s\t%d\t%s\t+%d\t-%d\t%d\t%s\n",
			g, when, len(state), plan.FormatBytes(bytes), added, removed, lost, strings.Join(volumes[g], " "))
	}
	tw.Flush()
	fmt.Fprintf(w, "  Any row above is restorable except for its LOST column: deleted data\n")
	fmt.Fprintf(w, "  was never reclaimed, but damaged or reclaimed volumes take history with them.\n")
	fmt.Fprintf(w, "  A split file missing a fragment is not restorable either; kura at-gen counts those.\n")
}

// writeStateAt lists the volumes a restore of gen needs and returns how many
// objects it cannot produce: a short tree must never pass for a smaller
// archive (DESIGN §5.1).
func writeStateAt(w io.Writer, cat *catalog.Catalog, gen int) int64 {
	state := cat.At(gen)
	if len(state) == 0 {
		fmt.Fprintf(w, "\n=== STATE AT GENERATION %d ===\n  nothing recorded at that generation\n", gen)
		return 0
	}

	type tally struct {
		files, lostFiles int
		bytes, lostBytes int64
	}
	byVolume := make(map[string]tally)
	var total, lostBytes, incompleteBytes int64
	var lostFiles, incompleteFiles int64

	for _, r := range state {
		total += r.Size
		switch {
		case r.IsLost():
			lostFiles++
			lostBytes += r.Size
		case !r.Complete():
			incompleteFiles++
			incompleteBytes += r.Size
		}
		// a split file counts on each volume with its fragments' bytes there
		for _, v := range r.Volumes() {
			n := r.Size
			if len(r.Parts) > 0 {
				n = 0
				for _, p := range r.Parts {
					if p.Volume == v {
						n += p.Length
					}
				}
			}
			e := byVolume[v]
			e.files++
			e.bytes += n
			if r.IsLost() || !r.Complete() {
				e.lostFiles++
				e.lostBytes += n
			}
			byVolume[v] = e
		}
	}

	fmt.Fprintf(w, "\n=== STATE AT GENERATION %d ===\n", gen)
	fmt.Fprintf(w, "  %d files, %s\n\n", len(state), plan.FormatBytes(total))
	ids := make([]string, 0, len(byVolume))
	for id := range byVolume {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "  VOLUME\tFILES\tSIZE\tUNAVAILABLE\n")
	for _, id := range ids {
		e := byVolume[id]
		unavailable := ""
		if e.lostFiles > 0 {
			unavailable = fmt.Sprintf("%d (%s)", e.lostFiles, plan.FormatBytes(e.lostBytes))
		}
		fmt.Fprintf(tw, "  %s\t%d\t%s\t%s\n", id, e.files, plan.FormatBytes(e.bytes), unavailable)
	}
	tw.Flush()

	missing := lostFiles + incompleteFiles
	if missing == 0 {
		fmt.Fprintf(w, "\n  Mount %s to reconstruct this state.\n", count(int64(len(ids)), "volume"))
		return 0
	}
	if lostFiles > 0 {
		fmt.Fprintf(w, "\n  %s (%s) UNAVAILABLE: unreadable on their media.\n",
			count(lostFiles, "object"), plan.FormatBytes(lostBytes))
	}
	if incompleteFiles > 0 {
		fmt.Fprintf(w, "\n  %s (%s) INCOMPLETE: split across volumes, with a fragment that was never stored.\n",
			count(incompleteFiles, "file"), plan.FormatBytes(incompleteBytes))
	}
	fmt.Fprintf(w, "  A restore of this generation will be incomplete. The remaining %s\n",
		count(int64(len(state))-missing, "object"))
	fmt.Fprintf(w, "  are still on the %s above.\n", count(int64(len(ids)), "volume"))
	return missing
}

// parseGen refuses 0: the state before anything was written has no tree.
func parseGen(s string) (int, error) {
	g, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return 0, fmt.Errorf("generation %q is not a number", s)
	}
	if g < 1 {
		return 0, fmt.Errorf("generation must be 1 or greater, got %d", g)
	}
	return g, nil
}

// inCatalog takes 0 as the newest and refuses one past it, which at-gen would
// print as the newest state under the number asked for.
func inCatalog(cat *catalog.Catalog, gen int) (int, error) {
	newest := cat.MaxGen()
	switch {
	case newest == 0:
		return 0, errors.New("the catalog is empty; no generation has been written")
	case gen == 0:
		return newest, nil
	case gen > newest:
		return 0, fmt.Errorf("generation %d has not been written; the newest is %d", gen, newest)
	}
	return gen, nil
}
