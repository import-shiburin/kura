package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"kura/internal/archive"
	"kura/internal/catalog"
	"kura/internal/plan"
	"kura/internal/workdir"
)

type writeOptions struct {
	state stateFlags
	drive driveFlags
	quiet bool
}

func writeFlags(argv []string) writeOptions {
	var o writeOptions
	fs := newFlagSet("write")
	o.state.register(fs)
	o.drive.register(fs, "which volume of the plan to write; default is the first one not yet written")
	fs.BoolVar(&o.quiet, "quiet", false, "suppress per-object progress")
	o.drive.parse(fs, argv)
	if o.drive.mount == "" {
		usageError(fs, errors.New("-mount is required"))
	}
	return o
}

func runWrite(o writeOptions) {
	wd := o.state.open()
	defer lock(wd).Close()
	p, err := loadPlan(wd.Plan())
	if err != nil {
		fatal(err)
	}
	cat := loadCatalog(wd)
	if err := checkPlanCatalog(p, cat, wd.Path); err != nil {
		fatal(err)
	}

	pv := pickVolume(p, cat, o.drive.volume)
	if pv == nil { // a cycle that only removed or moved files is still a generation
		n := applyGeneration(cat, p)
		if n.deleted+n.reused+n.refreshed > 0 {
			cat.Header.Generation = max(cat.Header.Generation, p.Generation)
			cat.Header.RecordGeneration(p.Generation, "", p.ID)
			if err := catalog.Write(wd.Catalog(), cat.Header, cat.Records); err != nil {
				fatal(err)
			}
		}
		n.report(os.Stdout, p.Generation)
		if len(p.Volumes) > 0 {
			fmt.Println("every volume in this plan has already been written; nothing to do")
		} else {
			fmt.Printf("generation %d needed no cartridge; what it recorded goes onto the media with the next volume written\n", p.Generation)
		}
		return
	}

	vol := o.drive.open(pv.Capacity + pv.Reserved) // held to what the plan packed it for
	defer vol.Close()
	if err := ensureArchiveID(cat, p, wd.Catalog()); err != nil {
		fatal(err)
	}

	// Whether it applies is archive.Write's call: only it knows which cartridge is loaded.
	resume, err := archive.LoadCheckpoint(wd.Resume())
	if err != nil { // the slow way still works: distrust is the safe direction (DESIGN §11.1)
		fmt.Fprintf(os.Stderr, "warning: ignoring the paused write recorded in %s: %v\n", wd.Resume(), err)
		fmt.Fprintf(os.Stderr, "  This volume will be read back to find out what is on it, which is slower but no less safe.\n")
		resume = nil
	}
	pause := watchPause(wd)

	// before Write, so the copies this volume carries say what went away and what moved
	settled := applyGeneration(cat, p)

	opt := archive.Options{
		Archive:    cat.Header.Archive,
		Plan:       p.ID,
		Generation: p.Generation,
		StageDir:   wd.Stage(),
		Resume:     resume,
		Pause:      pause.Asked,
		OnStart:    pause.Starting,
		OnObject: func(name string, size int64) {
			if !o.quiet {
				fmt.Fprintf(os.Stderr, "  %s  %s\n", plan.FormatBytes(size), name)
			}
		},
		OnProblem: func(path string, err error) {
			fmt.Fprintf(os.Stderr, "  ! %s: %v\n", path, err)
		},
	}
	fmt.Fprintf(os.Stderr, "writing %s, generation %d ...\n", pv.ID, p.Generation)
	started := time.Now()
	res, err := archive.Write(context.Background(), vol, pv, cat, opt)
	if err != nil {
		fatal(err)
	}
	elapsed := time.Since(started)

	if res.Checkpoint != nil { // nothing goes into the catalog until the volume is done (DESIGN §11.1)
		if err := archive.SaveCheckpoint(wd.Resume(), res.Checkpoint); err != nil {
			fatal(err)
		}
		resumeWith := "kura write -mount " + o.drive.mount + o.state.selector(wd)
		if o.drive.volume != "" {
			resumeWith += " -volume " + o.drive.volume
		}
		reportWrite(res, elapsed, wd)
		fmt.Printf("\n  %s is flushed and safe to eject, and the host can be switched off.\n", res.Volume)
		fmt.Printf("  What this run placed is written down in %s, so resuming does not read it back.\n", wd.Resume())
		fmt.Printf("  Resume with: %s\n", resumeWith)
		if err := vol.Close(); err != nil { // os.Exit skips the deferred one
			fmt.Fprintf(os.Stderr, "warning: %s is written and recorded, but the drive did not release it: %v\n", res.Volume, err)
		}
		os.Exit(1)
	}

	if err := catalog.Write(wd.Catalog(), cat.Header, cat.Records); err != nil { // the copy the next command reads
		fatal(err)
	}
	if resume.Describes(cat.Header.Archive, p.ID, p.Generation, res.Volume) { // another volume's pause stays
		if err := archive.RemoveCheckpoint(wd.Resume()); err != nil {
			fatal(err)
		}
	}
	reportWrite(res, elapsed, wd)
	settled.report(os.Stdout, p.Generation)
	if len(res.Problems) > 0 {
		os.Exit(1)
	}
}

// checkPlanCatalog matches lineage and cycle, not a fingerprint of the catalog
// file, which write rewrites after every volume (DESIGN §10.2).
func checkPlanCatalog(p *plan.Plan, cat *catalog.Catalog, path string) error {
	if cat.Header.Archive != "" && p.Archive != cat.Header.Archive {
		return fmt.Errorf("this plan was made against archive %s, but %s is archive %s; "+
			"they are not the same archive, so run kura plan in the workdir you mean to write",
			p.Archive, path, cat.Header.Archive)
	}
	if newest := cat.MaxGen(); p.Generation < newest {
		return fmt.Errorf("this plan is for generation %d, but %s is at generation %d already; "+
			"run kura plan for a new one", p.Generation, path, newest)
	}

	for _, g := range cat.Header.Timeline {
		if g.Gen != p.Generation || g.Plan == p.ID {
			continue
		}
		wrote := "that generation"
		if len(g.Volumes) > 0 {
			wrote = strings.Join(g.Volumes, ", ")
		}
		return fmt.Errorf("generation %d of %s was started by a different plan; "+
			"finish it with the plan that wrote %s, or run kura plan again for a new generation",
			p.Generation, path, wrote)
	}
	return nil
}

// ensureArchiveID gives a catalog that lost its ID the plan's, before the first
// object: Reconcile stamps the medium early (DESIGN §3.1), and refuses a
// foreign cartridge against the ID this adopts.
func ensureArchiveID(cat *catalog.Catalog, p *plan.Plan, catalogPath string) error {
	if cat.Header.Archive != "" {
		return nil
	}
	cat.Header.Archive = p.Archive
	fmt.Fprintf(os.Stderr, "adopting archive %s from the plan; the catalog did not name one\n", p.Archive)
	return catalog.Write(catalogPath, cat.Header, cat.Records)
}

// settled counts what a generation records without writing a byte.
type settled struct{ deleted, reused, refreshed int }

func (s settled) report(w io.Writer, gen int) {
	if s.deleted > 0 {
		fmt.Fprintf(w, "  %s recorded as deleted at generation %d; the bytes stay on the volumes that hold them\n",
			count(int64(s.deleted), "path"), gen)
	}
	if s.reused > 0 {
		fmt.Fprintf(w, "  %s recorded against bytes already on media; nothing was written for them\n",
			count(int64(s.reused), "moved or copied path"))
	}
	if s.refreshed > 0 {
		fmt.Fprintf(w, "  %s took new stat data after reading identical; the next cycle settles them without opening them\n",
			count(int64(s.refreshed), "path"))
	}
}

// applyGeneration runs for every volume of a generation and on reruns, so each
// step is idempotent.
func applyGeneration(cat *catalog.Catalog, p *plan.Plan) settled {
	s := settled{
		deleted: cat.Tombstone(p.Deleted, p.Generation),
		reused:  cat.AddNew(p.Reused...),
	}
	for _, r := range p.Refreshed {
		if cat.Restat(r.Path, p.Generation, r.Stat) {
			s.refreshed++
		}
	}
	return s
}

func pickVolume(p *plan.Plan, cat *catalog.Catalog, want string) *plan.Volume {
	for _, pv := range p.Volumes {
		if want != "" {
			if pv.ID == want {
				return pv
			}
			continue
		}
		if !alreadyWritten(cat, pv.ID, p.Generation) {
			return pv
		}
	}
	if want != "" {
		fatal(fmt.Errorf("the plan has no volume %q", want))
	}
	return nil
}

// alreadyWritten asks the timeline, not the records: a cartridge whose files all
// failed has none, and a moved file has one on an older cartridge.
func alreadyWritten(cat *catalog.Catalog, id string, gen int) bool {
	for _, g := range cat.Header.Timeline {
		if g.Gen == gen && slices.Contains(g.Volumes, id) {
			return true
		}
	}
	return false
}

func reportWrite(res *archive.Result, elapsed time.Duration, wd workdir.Dir) {
	title := "WROTE"
	if res.Checkpoint != nil {
		title = "PAUSED"
	}
	fmt.Printf("\n=== %s %s ===\n", title, res.Volume)
	fmt.Printf("  %s in %d objects and %d containers, covering %d files\n",
		plan.FormatBytes(res.Bytes), res.Objects, res.Containers, len(res.Records))
	fmt.Printf("  %s at %s\n", elapsed.Round(time.Millisecond), rate(res.Bytes, elapsed))
	if res.Adopted > 0 {
		fmt.Printf("  %d objects came from a pause and were taken as written, without being read back\n", res.Adopted)
	}
	if res.Resumed > 0 {
		fmt.Printf("  %d objects were already present from an interrupted run and were read back rather than rewritten\n", res.Resumed)
	}
	for _, note := range res.ResumeNotes {
		fmt.Printf("  ! %s\n", note)
	}
	if res.Checkpoint != nil {
		fmt.Printf("  %d of this volume's entries are still to go.\n", res.Checkpoint.Remaining)
		return
	}
	if len(res.Problems) > 0 {
		fmt.Printf("\n  %s could not be written and are NOT recorded, so the next cycle will try again:\n",
			count(int64(len(res.Problems)), "file"))
		for _, p := range res.Problems {
			fmt.Printf("    %s: %v\n", p.Path, p.Err)
		}
	}
	fmt.Printf("\n  Catalog updated: %s. The volume carries its own copy.\n", wd.Catalog())
}

func rate(bytes int64, d time.Duration) string {
	return plan.FormatBytes(int64(float64(bytes)/max(d.Seconds(), 0.001))) + "/s"
}

func loadPlan(path string) (*plan.Plan, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	p := new(plan.Plan)
	if err := json.Unmarshal(b, p); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if p.Format != plan.Format {
		return nil, fmt.Errorf("%s is format %q, this build writes %q", path, p.Format, plan.Format)
	}
	if p.Generation < 1 || p.Archive == "" || p.ID == "" {
		return nil, fmt.Errorf("%s names no generation, archive or plan ID", path)
	}
	return p, nil
}
