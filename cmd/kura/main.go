package main

import (
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"

	"kura/internal/archive"
	"kura/internal/catalog"
	"kura/internal/plan"
	"kura/internal/volume"
	"kura/internal/workdir"
)

var Version = "dev" // -ldflags "-X main.Version=..."

type command struct {
	name, summary, help string
	run                 func(args []string)
}

var commands []command

func init() { // an initializer would loop through newFlagSet, which reads the table
	commands = []command{
		{name: "plan", summary: "work out which files go on which volume, and write a plan", help: `
  kura plan -root /storage -exclude-from media.exclude

Scans the roots and packs what the archive lacks into volumes, leaving the plan
in the workdir for kura write. The first run creates the archive.
`, run: func(a []string) { runPlan(planFlags(a)) }},
		{name: "write", summary: "place one volume's share of a plan, then exit", help: `
  kura write -mount /mnt/lto

Writes one volume and exits; run it again with the next cartridge loaded. A
wrong cartridge is refused, and a blank one becomes the volume the plan asks for.

Ctrl-C, SIGTERM, SIGHUP or kura pause stop it after the object in flight, and
the host can then be switched off; the next run resumes the same volume.
`, run: func(a []string) { runWrite(writeFlags(a)) }},
		{name: "pause", summary: "ask the write in progress to stop at the next object", help: `
  kura pause           # ask
  kura pause -clear    # withdraw the request

Ctrl-C for a write with no terminal: it stops after the object in flight, and
the next kura write resumes the same volume.
`, run: func(a []string) { runPause(pauseFlags(a)) }},
		{name: "verify", summary: "read one volume back and check it against its digests", help: `
  kura verify -mount /mnt/lto

Reads back every object on the loaded volume against its digest. Failed files
are marked lost, so the next plan writes them again; nothing is repaired.
`, run: func(a []string) { runVerify(verifyFlags(a)) }},
		{name: "restore", summary: "write out what one volume holds, for a given generation", help: `
  kura restore -mount /mnt/lto -into /restore

Restores the part of a generation on the loaded volume and names the volumes
still to load; run it again with each.
`, run: func(a []string) { runRestore(restoreFlags(a)) }},
		{name: "volumes", summary: "the inventory: what exists, and what is overdue a check",
			run: func(a []string) { runVolumes(stateOnlyFlags("volumes", a)) }},
		{name: "history", summary: "print the generation timeline from the catalog",
			run: func(a []string) { runHistory(stateOnlyFlags("history", a)) }},
		{name: "at-gen", summary: "the volumes one generation needs, and what of it cannot be restored", help: `
  kura at-gen [flags] GENERATION
`, run: func(a []string) { runAtGen(atGenFlags(a)) }},
		{name: "version", summary: "print the version", run: func([]string) { fmt.Println("kura", Version) }},
	}
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	name := os.Args[1]
	switch name {
	case "help", "-h", "-help", "--help":
		usage()
		return
	case "-version", "--version":
		name = "version"
	}
	for _, c := range commands {
		if c.name == name {
			c.run(os.Args[2:])
			return
		}
	}
	fmt.Fprintf(os.Stderr, "error: unknown command %q\n\n", os.Args[1])
	usage()
	os.Exit(2)
}

func usage() {
	fmt.Fprintf(os.Stderr, "kura %s - plan, write, verify and restore an offline archive\n\nUsage:\n  kura <command> [flags]\n\nCommands:\n", Version)
	for _, c := range commands {
		fmt.Fprintf(os.Stderr, "  %-9s %s\n", c.name, c.summary)
	}
	fmt.Fprintf(os.Stderr, `
Run "kura <command> -h" for a command's flags.

A cycle is plan once, then write once per cartridge:

  kura plan  -root /storage
  kura write -mount /mnt/lto

State lives in the archive's workdir under %s; -workdir or
-archive picks one when a host holds several.
`, workdir.Root())
}

func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	for _, c := range commands {
		if c.name == name {
			fs.Usage = func() {
				fmt.Fprintf(os.Stderr, "kura %s - %s\n%s\nFlags:\n", c.name, c.summary, c.help)
				fs.PrintDefaults()
			}
		}
	}
	return fs
}

// parseFlags refuses leftovers: parsing stops at the first non-flag, silently
// dropping every flag after it.
func parseFlags(fs *flag.FlagSet, argv []string) {
	fs.Parse(argv)
	if fs.NArg() > 0 {
		usageError(fs, fmt.Errorf("unexpected argument %q", fs.Arg(0)))
	}
}

func usageError(fs *flag.FlagSet, err error) {
	fmt.Fprintln(os.Stderr, "error:", err)
	fs.Usage()
	os.Exit(2)
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(1)
}

// sizeValue is a byte count flag: plain, decimal (media capacities are quoted
// in 10^n) or binary.
type sizeValue struct{ n *int64 }

func (s sizeValue) String() string {
	if s.n == nil {
		return ""
	}
	return plan.FormatBytes(*s.n)
}

func (s sizeValue) Set(v string) (err error) {
	*s.n, err = parseSize(v)
	return err
}

// hiddenAnyDir lets -mount be an ordinary directory, for tests. Never
// registered, so no -h offers an operator the way past the unmounted-cartridge
// check (DESIGN §10.1).
const hiddenAnyDir = "allow-any-dir"

// takeHiddenFlag strips an unregistered boolean flag out of argv.
func takeHiddenFlag(argv []string, name string) ([]string, bool) {
	kept := make([]string, 0, len(argv))
	set := false
	for _, arg := range argv {
		body, ok := strings.CutPrefix(arg, "--")
		if !ok {
			body, ok = strings.CutPrefix(arg, "-")
		}
		if !ok {
			kept = append(kept, arg)
			continue
		}
		switch key, value, hasValue := strings.Cut(body, "="); {
		case key != name:
			kept = append(kept, arg)
		case !hasValue:
			set = true
		default: // consumed even when false: passed on, it is an undefined flag
			b, err := strconv.ParseBool(value)
			set = err == nil && b
		}
	}
	return kept, set
}

// driveFlags say where the medium is: a mount point, never a device (DESIGN §10.1).
type driveFlags struct {
	mount, volume string
	allowAnyDir   bool
}

func (d *driveFlags) register(fs *flag.FlagSet, volumeUsage string) {
	fs.StringVar(&d.mount, "mount", "", "where the loaded volume is mounted (required)")
	fs.StringVar(&d.volume, "volume", "", volumeUsage)
}

func (d *driveFlags) parse(fs *flag.FlagSet, argv []string) {
	argv, d.allowAnyDir = takeHiddenFlag(argv, hiddenAnyDir)
	parseFlags(fs, argv)
}

func (d *driveFlags) open(capacity int64) *volume.Dir {
	if err := requireMountPoint(d.mount, d.allowAnyDir); err != nil {
		fatal(err)
	}
	vol, err := volume.Open(d.mount, capacity)
	if err != nil {
		fatal(err)
	}
	return vol
}

// stateFlags name an archive, never a file of kura's (DESIGN §10.3).
type stateFlags struct {
	dir     string
	archive string
}

func (s *stateFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&s.dir, "workdir", "", fmt.Sprintf(
		"this archive's local state; default is the one archive under %s", workdir.Root()))
	fs.StringVar(&s.archive, "archive", "", "refuse to act on any archive but this one")
}

// open resolves an existing workdir: every command but plan needs one.
func (s *stateFlags) open() workdir.Dir {
	d, err := workdir.Resolve(s.dir, s.archive)
	if err != nil {
		fatal(err)
	}
	return d
}

// locate also names the workdir a first cycle will make, under a fresh ID; it
// creates nothing (DESIGN §10.3).
func (s *stateFlags) locate() (wd workdir.Dir, minted string, fresh bool) {
	id := archive.NewArchiveID() // unused when an existing workdir matches
	d, fresh, err := workdir.Locate(s.dir, s.archive, id)
	if err != nil {
		fatal(err)
	}
	return d, id, fresh
}

// selector is how this run was pointed at its workdir, for the next command.
func (s *stateFlags) selector(wd workdir.Dir) string {
	switch {
	case s.dir != "":
		return " -workdir " + wd.Path
	case s.archive != "":
		return " -archive " + s.archive
	}
	return ""
}

func lock(wd workdir.Dir) *os.File {
	f, err := wd.Lock()
	if err != nil {
		fatal(err)
	}
	return f
}

func loadCatalog(wd workdir.Dir) *catalog.Catalog {
	cat, err := catalog.Load(wd.Catalog())
	if err != nil {
		fatal(err)
	}
	return cat
}

func count(n int64, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}
