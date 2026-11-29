package archive

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"kura/internal/catalog"
	"kura/internal/plan"
	"kura/internal/volume"
	"kura/internal/workdir"
)

// pauseAfter stops at poll n+1: the writer polls before each entry, then before
// each container.
func pauseAfter(n int) func() bool {
	seen := 0
	return func() bool {
		seen++
		return seen > n
	}
}

// pauseAfterFirstContainer stops once a container has landed, which no poll
// count can say.
func pauseAfterFirstContainer() (func() bool, func(string, int64)) {
	placed := false
	return func() bool { return placed },
		func(name string, _ int64) {
			if strings.HasPrefix(name, containerPrefix) {
				placed = true
			}
		}
}

func planTwoVolumes(t *testing.T, f *fixture, maxGroup int64) *plan.Plan {
	t.Helper()
	f.group = maxGroup
	p := f.plan()
	if len(p.Volumes) < 2 {
		t.Fatalf("this test needs two volumes; the plan has %d", len(p.Volumes))
	}
	return p
}

// blindVolume fails every read of a data object, so a resume that reads the
// medium back shows.
type blindVolume struct {
	volume.Volume
	reads int
}

func (b *blindVolume) Get(ctx context.Context, name string) (io.ReadCloser, error) {
	if strings.HasPrefix(name, dataPrefix) || strings.HasPrefix(name, containerPrefix) {
		b.reads++
		return nil, fmt.Errorf("%s was read back, but a pause had already recorded it", name)
	}
	return b.Volume.Get(ctx, name)
}

type unflushable struct{ volume.Volume }

func (unflushable) Sync(ctx context.Context) error { return errors.New("the drive did not flush") }

func pausedWrite(t *testing.T, f *fixture, pv *plan.Volume, opt Options) *Result {
	t.Helper()
	res := f.writeVolume(pv, opt)
	if res.Checkpoint == nil {
		t.Fatalf("the write of %s ran to the end; this test needs it to stop part way", pv.ID)
	}
	return res
}

// TestAPauseCommitsNothingToEitherCatalog is DESIGN §11.1.
func TestAPauseCommitsNothingToEitherCatalog(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: 1})
	f.write(map[string]int{"a.bin": 300 << 10, "b.bin": 300 << 10, "c.bin": 300 << 10, "d.bin": 300 << 10})
	p := f.plan()
	pv := p.Volumes[0]

	res := pausedWrite(t, f, pv, Options{Generation: p.Generation, Pause: pauseAfter(2)})

	if len(f.cat.Records) != 0 {
		t.Errorf("a paused write put %d records in the catalog before the cartridge's own index lists them",
			len(f.cat.Records))
	}
	for _, g := range f.cat.Header.Timeline {
		if g.Gen == p.Generation && slices.Contains(g.Volumes, pv.ID) {
			t.Errorf("%s reads as written at generation %d after a pause, so the resume would be sent to the next volume", pv.ID, p.Generation)
		}
	}

	vol, done := f.mount(pv.ID)
	defer done()
	objs, err := vol.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range objs {
		if isGenerationObject(o.Name) && strings.Contains(o.Name, "catalog") {
			t.Errorf("a paused write left %s on the medium; the volume now indexes only half a cycle", o.Name)
		}
	}
	if len(res.Checkpoint.Objects) == 0 {
		t.Error("the checkpoint vouches for nothing, so the resume has to read the whole volume back")
	}
	if res.Checkpoint.Remaining <= 0 {
		t.Errorf("the pause says %d entries are left; it stopped part way, so some must be", res.Checkpoint.Remaining)
	}
}

func TestAPauseThatCouldNotFlushLeavesNoCheckpoint(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: 1})
	f.write(map[string]int{"a.bin": 300 << 10, "b.bin": 300 << 10, "c.bin": 300 << 10})
	p := f.plan()
	pv := p.Volumes[0]

	vol, done := f.mount(pv.ID)
	defer done()
	res, err := Write(context.Background(), unflushable{vol}, pv, f.cat, Options{
		Archive: f.cat.Header.Archive, Generation: p.Generation, Pause: pauseAfter(1),
	})
	if err == nil {
		t.Fatalf("a pause whose flush failed returned a result (checkpoint=%v) instead of an error", res.Checkpoint != nil)
	}
	if res != nil {
		t.Errorf("a failed flush still produced a result to persist: %+v", res)
	}
}

func TestAResumedPauseDoesNotReadTheMediumAgain(t *testing.T) {
	f := newFixture(t, 8<<20, plan.Layout{TarBelow: 1 << 16})
	f.write(map[string]int{
		"big/one.bin": 400 << 10, "big/two.bin": 400 << 10,
		"small/a.txt": 900, "small/b.txt": 900, "small/c.txt": 900,
	})
	p := f.plan()
	pv := p.Volumes[0]

	first := pausedWrite(t, f, pv, Options{Generation: p.Generation, Pause: pauseAfter(2)})
	vouched := len(first.Checkpoint.Objects)
	if vouched == 0 {
		t.Fatal("the pause vouched for nothing; there is no trust to test")
	}

	vol, done := f.mount(pv.ID)
	defer done()
	blind := &blindVolume{Volume: vol}
	res, err := Write(context.Background(), blind, pv, f.cat, Options{
		Archive: f.cat.Header.Archive, Generation: p.Generation, Resume: first.Checkpoint,
	})
	if err != nil {
		t.Fatalf("resuming a pause read the medium back: %v", err)
	}
	if blind.reads != 0 {
		t.Errorf("the resume read %d objects back; a pause had already recorded them", blind.reads)
	}
	if res.Adopted != vouched {
		t.Errorf("adopted %d of the %d objects the pause vouched for", res.Adopted, vouched)
	}
	if res.Resumed != 0 {
		t.Errorf("%d objects went the crash path even though the pause vouched for them", res.Resumed)
	}
	if res.Checkpoint != nil {
		t.Error("the resumed write reported itself paused with nothing asking it to stop")
	}

	if got := len(res.Records); got != 5 {
		t.Errorf("the finished volume covers %d files, want 5", got)
	}
	vres, err := Verify(context.Background(), vol, f.cat, false)
	if err != nil {
		t.Fatal(err)
	}
	if vres.Failed() {
		t.Errorf("a volume finished from a pause does not verify: %v", vres.Findings)
	}
}

func TestASecondPauseHandsOnWhatTheFirstVouchedFor(t *testing.T) {
	f := newFixture(t, 8<<20, plan.Layout{TarBelow: 1})
	f.write(map[string]int{
		"a.bin": 200 << 10, "b.bin": 200 << 10, "c.bin": 200 << 10,
		"d.bin": 200 << 10, "e.bin": 200 << 10, "g.bin": 200 << 10,
	})
	p := f.plan()
	pv := p.Volumes[0]

	first := pausedWrite(t, f, pv, Options{Generation: p.Generation, Pause: pauseAfter(2)})
	second := pausedWrite(t, f, pv, Options{Generation: p.Generation, Pause: pauseAfter(4), Resume: first.Checkpoint})

	if len(second.Checkpoint.Objects) <= len(first.Checkpoint.Objects) {
		t.Fatalf("the second pause vouches for %d objects, the first for %d: the inheritance was dropped",
			len(second.Checkpoint.Objects), len(first.Checkpoint.Objects))
	}
	for _, was := range first.Checkpoint.Objects {
		if !slices.ContainsFunc(second.Checkpoint.Objects, func(pl Placed) bool { return pl.Object == was.Object }) {
			t.Errorf("%s was vouched for by the first pause and is missing from the second", was.Object)
		}
	}

	vol, done := f.mount(pv.ID)
	defer done()
	blind := &blindVolume{Volume: vol}
	res, err := Write(context.Background(), blind, pv, f.cat, Options{
		Archive: f.cat.Header.Archive, Generation: p.Generation, Resume: second.Checkpoint,
	})
	if err != nil {
		t.Fatalf("finishing after two pauses: %v", err)
	}
	if blind.reads != 0 {
		t.Errorf("%d objects were read back after two pauses had recorded them", blind.reads)
	}
	if len(res.Records) != 6 {
		t.Errorf("the finished volume covers %d files, want 6", len(res.Records))
	}
}

func TestAPauseIsNotTrustedForAnotherVolume(t *testing.T) {
	f := newFixture(t, 700<<10, plan.Layout{TarBelow: 1})
	f.write(map[string]int{
		"one/a.bin": 200 << 10, "one/b.bin": 200 << 10,
		"two/c.bin": 200 << 10, "two/d.bin": 200 << 10,
	})
	p := planTwoVolumes(t, f, 500<<10)
	first := pausedWrite(t, f, p.Volumes[0], Options{Generation: p.Generation, Pause: pauseAfter(1)})

	res := f.writeVolume(p.Volumes[1], Options{Generation: p.Generation, Resume: first.Checkpoint})
	if res.Adopted != 0 {
		t.Errorf("%d objects were adopted from a pause belonging to %s while writing %s",
			res.Adopted, first.Checkpoint.Volume, res.Volume)
	}
	if !mentions(res.ResumeNotes, "leaving it alone") {
		t.Errorf("the other volume's pause was passed over in silence; notes were %q", res.ResumeNotes)
	}
}

// TestAPauseIsNotTrustedAfterTheSourceChanged is the first hazard resume-trust.nix
// names, which a re-read of the medium cannot see.
func TestAPauseIsNotTrustedAfterTheSourceChanged(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: 1})
	f.write(map[string]int{"a.bin": 300 << 10, "b.bin": 300 << 10, "c.bin": 300 << 10})
	p := f.plan()
	pv := p.Volumes[0]

	first := pausedWrite(t, f, pv, Options{Generation: p.Generation, Pause: pauseAfter(2)})
	edited := first.Checkpoint.Objects[0].Sources[0].Path
	rewriteInPlace(t, edited, true) // mtime put back: ctime is the only trace

	res := f.writeVolume(pv, Options{Generation: p.Generation, Resume: first.Checkpoint})
	if res.Adopted >= len(first.Checkpoint.Objects) {
		t.Errorf("adopted %d of %d objects; the edited source should have cost one of them",
			res.Adopted, len(first.Checkpoint.Objects))
	}
	if !mentions(res.ResumeNotes, filepath.Base(edited)) {
		t.Errorf("the edit to %s was not reported; notes were %q", edited, res.ResumeNotes)
	}
	if !reportedAsProblem(res, edited) {
		t.Errorf("%s was refused but not reported; the next cycle is never told to write it: %+v",
			edited, res.Problems)
	}
	if recordFor(res, edited) != nil {
		t.Errorf("%s was recorded from an object the resume refused to vouch for", edited)
	}

	next := f.plan() // passes no Taken, so the cartridge it names is not asserted
	found := false
	for _, nv := range next.Volumes {
		for i := range nv.Entries {
			if nv.Entries[i].Path == edited {
				found = true
			}
		}
	}
	if !found {
		t.Errorf("%s is in no volume of the next cycle; the refusal lost the file", edited)
	}
}

// TestAPauseIsNotTrustedWhenTheMediumDisagreesOnLength: the refusal was noted
// twice, once when the checkpoint was loaded and again when an entry met it.
func TestAPauseIsNotTrustedWhenTheMediumDisagreesOnLength(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: 1})
	f.write(map[string]int{"a.bin": 300 << 10, "b.bin": 300 << 10, "c.bin": 300 << 10})
	p := f.plan()
	pv := p.Volumes[0]

	first := pausedWrite(t, f, pv, Options{Generation: p.Generation, Pause: pauseAfter(2)})
	victim := first.Checkpoint.Objects[0]
	first.Checkpoint.Objects[0].Stored = victim.Stored - 1

	res := f.writeVolume(pv, Options{Generation: p.Generation, Resume: first.Checkpoint})
	if n := countMentions(res.ResumeNotes, "the pause recorded"); n != 1 {
		t.Errorf("a length the medium disagrees with produced %d notes, want exactly 1: %q",
			n, res.ResumeNotes)
	}
	if len(res.Problems) == 0 {
		t.Error("an object the medium and the checkpoint disagree about was passed over without a report")
	}
	for _, rec := range res.Records {
		if rec.Object == victim.Object {
			t.Errorf("%s was recorded despite the disagreement about its length", victim.Object)
		}
	}
}

func TestAPausedContainerIsAdoptedWholeOrNotAtAll(t *testing.T) {
	f := newFixture(t, 8<<20, plan.Layout{TarBelow: 1 << 16})
	f.write(map[string]int{
		"docs/a.txt": 800, "docs/b.txt": 800, "docs/c.txt": 800,
		"notes/d.txt": 800, "notes/e.txt": 800,
		"big.bin": 400 << 10,
	})
	f.group = 2500 // docs/ and notes/ in two containers, with a boundary between them to stop at
	p := f.plan()
	pv := p.Volumes[0]

	stop, watch := pauseAfterFirstContainer()
	first := pausedWrite(t, f, pv, Options{Generation: p.Generation, Pause: stop, OnObject: watch})
	var container *Placed
	for i := range first.Checkpoint.Objects {
		if strings.HasPrefix(first.Checkpoint.Objects[i].Object, containerPrefix) {
			container = &first.Checkpoint.Objects[i]
		}
	}
	if container == nil {
		t.Fatal("the pause placed no container; this test needs one")
	}
	if len(container.Records) != len(container.Sources) {
		t.Errorf("the container vouches for %d records with %d source stamps; every member needs one",
			len(container.Records), len(container.Sources))
	}

	container.Records = container.Records[:len(container.Records)-1] // the pause knew less than the plan

	res := f.writeVolume(pv, Options{Generation: p.Generation, Resume: first.Checkpoint})
	if !mentions(res.ResumeNotes, "the plan puts in it") {
		t.Errorf("a container the pause knew less about was adopted anyway; notes were %q", res.ResumeNotes)
	}
}

func TestCheckpointRoundTripsThroughTheWorkdir(t *testing.T) {
	for _, name := range []string{workdir.ResumeName, "resume.jsonl"} { // the suffix selects gzip
		t.Run(name, func(t *testing.T) { checkpointRoundTrip(t, name) })
	}
}

func checkpointRoundTrip(t *testing.T, name string) {
	dir := t.TempDir()
	path := filepath.Join(dir, name)

	got, err := LoadCheckpoint(path)
	if err != nil || got != nil {
		t.Fatalf("a workdir with no pause in it gave (%v, %v), want (nil, nil)", got, err)
	}

	want := &Checkpoint{
		Archive: "arch", Plan: "plan-1", Generation: 3, Volume: "V0002", Paused: "now",
		Objects: []Placed{{
			Object:  "data/a.bin",
			Stored:  7,
			Records: []*catalog.Record{{Path: "/src/a.bin", Size: 7}},
			Sources: []Source{{Path: "/src/a.bin", Size: 7, CTime: 12, Inode: 34}},
		}},
		Problems: []checkpointProblem{{Path: "/src/gone", Err: "no such file"}},
	}
	if err := SaveCheckpoint(path, want); err != nil {
		t.Fatal(err)
	}
	got, err = LoadCheckpoint(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Volume != want.Volume || got.Generation != want.Generation || got.Plan != want.Plan {
		t.Errorf("the cycle it belongs to did not survive the round trip: %+v", got)
	}
	if len(got.Objects) != 1 || got.Objects[0].Sources[0].CTime != 12 {
		t.Errorf("the source stamp did not survive, so the resume has nothing to check: %+v", got.Objects)
	}
	if len(got.Problems) != 1 || got.Problems[0].Path != "/src/gone" {
		t.Errorf("the problem list did not survive: %+v", got.Problems)
	}

	// by hand: SaveCheckpoint stamps the current format
	writeRaw(t, path, `{"_format":"kura-resume-99","volume":"V0002"}`+"\n")
	if _, err := LoadCheckpoint(path); err == nil {
		t.Error("a checkpoint from a build this one does not understand was loaded anyway")
	}

	if err := RemoveCheckpoint(path); err != nil {
		t.Fatal(err)
	}
	if err := RemoveCheckpoint(path); err != nil {
		t.Errorf("removing a checkpoint that is already gone failed: %v", err)
	}
}

func TestDescribesRefusesEveryCrossedPair(t *testing.T) {
	cp := &Checkpoint{Archive: "A", Plan: "P", Generation: 2, Volume: "V1"}
	cases := []struct {
		name                    string
		archive, plan, volumeID string
		gen                     int
		want                    bool
	}{
		{"the pair it was made from", "A", "P", "V1", 2, true},
		{"another archive", "B", "P", "V1", 2, false},
		{"another plan, same generation", "A", "Q", "V1", 2, false},
		{"another generation", "A", "P", "V1", 3, false},
		{"another volume", "A", "P", "V2", 2, false},
	}
	for _, c := range cases {
		if got := cp.Describes(c.archive, c.plan, c.gen, c.volumeID); got != c.want {
			t.Errorf("%s: Describes = %v, want %v", c.name, got, c.want)
		}
	}
	if (*Checkpoint)(nil).Describes("A", "P", 2, "V1") {
		t.Error("a workdir with no pause in it claimed to describe a volume")
	}
}

func mentions(notes []string, substr string) bool { return countMentions(notes, substr) > 0 }

func countMentions(notes []string, substr string) int {
	n := 0
	for _, note := range notes {
		if strings.Contains(note, substr) {
			n++
		}
	}
	return n
}

func TestAStoppedVerifyIsNotAVerdict(t *testing.T) {
	f := newFixture(t, 8<<20, plan.Layout{TarBelow: 1 << 16})
	f.write(map[string]int{
		"a.bin": 300 << 10, "b.bin": 300 << 10, "c.bin": 300 << 10,
		"docs/x.txt": 900, "docs/y.txt": 900,
	})
	p := f.plan()
	f.writeAll(p)

	vol, done := f.mount(p.Volumes[0].ID)
	defer done()

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // stopped before Verify starts: the earliest boundary there is
	res, err := Verify(ctx, vol, f.cat, true)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Stopped {
		t.Fatal("a cancelled scrub ran to the end")
	}
	if len(res.Unclaimed) != 0 {
		t.Errorf("a scrub that stopped early called %d objects unaccounted for: %v",
			len(res.Unclaimed), res.Unclaimed)
	}
	if got := f.cat.Header.Volume(res.Volume).LastVerified; got != "" {
		t.Errorf("LastVerified was stamped as %q by a scrub that read %d objects", got, res.Checked)
	}

	full, err := Verify(context.Background(), vol, f.cat, true)
	if err != nil {
		t.Fatal(err)
	}
	if full.Stopped || full.Failed() {
		t.Errorf("the volume does not verify after a stopped scrub: stopped=%v findings=%v",
			full.Stopped, full.Findings)
	}
	if f.cat.Header.Volume(res.Volume).LastVerified == "" {
		t.Error("a complete scrub after a stopped one did not stamp LastVerified")
	}
}

func TestAStoppedRestoreIsNotOK(t *testing.T) {
	f := newFixture(t, 8<<20, plan.Layout{TarBelow: 1 << 16})
	f.write(map[string]int{"a.bin": 300 << 10, "b.bin": 300 << 10, "docs/x.txt": 900})
	p := f.plan()
	f.writeAll(p)

	vol, done := f.mount(p.Volumes[0].ID)
	defer done()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	dest := filepath.Join(t.TempDir(), "into")
	res, err := Restore(ctx, vol, f.cat, p.Generation, dest, true)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Stopped {
		t.Fatal("a cancelled restore ran to the end")
	}
	if res.OK() {
		t.Error("a restore that stopped part way reported itself complete")
	}
}

// TestAResumedVolumeReportsWhatTheCartridgeHolds: the inventory counted only what
// the last run wrote, so a volume finished from a pause listed a single object.
func TestAResumedVolumeReportsWhatTheCartridgeHolds(t *testing.T) {
	f := newFixture(t, 8<<20, plan.Layout{TarBelow: 1})
	f.write(map[string]int{
		"a.bin": 200 << 10, "b.bin": 200 << 10, "c.bin": 200 << 10,
		"d.bin": 200 << 10, "e.bin": 200 << 10, "g.bin": 200 << 10,
	})
	p := f.plan()
	pv := p.Volumes[0]

	straight := newFixture(t, 8<<20, plan.Layout{TarBelow: 1})
	straight.src, straight.shelf = f.src, filepath.Join(t.TempDir(), "shelf")
	sp := straight.plan()
	straight.writeAll(sp)
	wantObjects := straight.cat.Header.Volume(sp.Volumes[0].ID).Objects
	wantBytes := straight.cat.Header.Volume(sp.Volumes[0].ID).Bytes

	first := pausedWrite(t, f, pv, Options{Generation: p.Generation, Pause: pauseAfter(3)})
	res := f.writeVolume(pv, Options{Generation: p.Generation, Resume: first.Checkpoint})
	if res.Adopted == 0 {
		t.Fatal("nothing was adopted, so this proves nothing about carried bytes")
	}

	got := f.cat.Header.Volume(res.Volume)
	if got.Objects != wantObjects {
		t.Errorf("the inventory lists %d objects on %s; writing the same volume in one go lists %d",
			got.Objects, res.Volume, wantObjects)
	}
	if got.Bytes != wantBytes {
		t.Errorf("the inventory lists %d bytes on %s; writing the same volume in one go lists %d",
			got.Bytes, res.Volume, wantBytes)
	}
	if res.Bytes >= wantBytes {
		t.Errorf("the resumed run claims to have written %d of the volume's %d bytes; "+
			"the adopted objects were counted into its throughput", res.Bytes, wantBytes)
	}
}

// TestAPausedFragmentIsAdoptedAndChecked builds its checkpoint by hand: a volume
// one fragment fills is one entry, with no boundary inside it to pause at.
func TestAPausedFragmentIsAdoptedAndChecked(t *testing.T) {
	f, p, path := splitFixture(t)
	pv := p.Volumes[0]

	res := f.writeVolume(pv, Options{Generation: p.Generation, Pause: func() bool { return true }})
	if res.Checkpoint == nil || res.Checkpoint.Remaining != len(pv.Entries) {
		t.Fatalf("a stop before the first entry wrote something: checkpoint=%+v of %d entries", res.Checkpoint, len(pv.Entries))
	}
	if len(res.Checkpoint.Objects) != 0 {
		t.Errorf("a pause that placed nothing vouched for %d objects", len(res.Checkpoint.Objects))
	}
	if len(f.cat.Records) != 0 {
		t.Errorf("a pause that placed nothing still put %d records in the catalog", len(f.cat.Records))
	}

	placed := placeWithoutCatalog(t, f, pv, p.Generation)
	rec := placed.Records[0]
	if len(rec.Parts) != 1 {
		t.Fatalf("the fragment's record carries %d parts, want 1", len(rec.Parts))
	}
	part := rec.Parts[0]
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	cp := &Checkpoint{
		Format: resumeFormat, Archive: f.cat.Header.Archive,
		Generation: p.Generation, Volume: pv.ID,
		Objects: []Placed{{
			Object:  part.Object,
			Stored:  part.Length,
			Records: []*catalog.Record{rec},
			Sources: []Source{sourceOf(path, info)},
		}},
	}

	res = f.writeVolume(pv, Options{Generation: p.Generation, Resume: cp})
	if res.Adopted != 1 {
		t.Errorf("the fragment was not adopted (adopted=%d, notes=%q)", res.Adopted, res.ResumeNotes)
	}
	if res.Resumed != 0 {
		t.Errorf("%d fragments were read back although the checkpoint vouched for them", res.Resumed)
	}

	if err := os.Truncate(filepath.Join(f.shelf, pv.ID, filepath.FromSlash(part.Object)), part.Length-1); err != nil {
		t.Fatal(err)
	}
	vol, done := f.mount(pv.ID)
	defer done()
	scratch := catalog.New()
	scratch.Header.Archive = f.cat.Header.Archive
	res, err = Write(context.Background(), vol, pv, scratch, Options{
		Archive: f.cat.Header.Archive, Generation: p.Generation, Resume: cp,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Adopted != 0 {
		t.Error("a truncated fragment was adopted")
	}
	if !mentions(res.ResumeNotes, "the pause recorded") {
		t.Errorf("the damaged fragment was not named; notes were %q", res.ResumeNotes)
	}
	if !reportedAsProblem(res, path) {
		t.Errorf("the damaged fragment's file was not reported: %+v", res.Problems)
	}
}

func TestACrashResumedContainerWithAMissingSourceIsNotVouchedFor(t *testing.T) {
	f := newFixture(t, 8<<20, plan.Layout{TarBelow: 1 << 16})
	f.write(map[string]int{
		"docs/a.txt": 800, "docs/b.txt": 800, "docs/c.txt": 800,
		"notes/d.txt": 800, "notes/e.txt": 800,
	})
	f.group = 2500
	p := f.plan()
	pv := p.Volumes[0]

	placeWithoutCatalog(t, f, pv, p.Generation)
	if err := os.Remove(filepath.Join(f.src, "docs", "b.txt")); err != nil {
		t.Fatal(err)
	}

	res := pausedWrite(t, f, pv, Options{Generation: p.Generation, Pause: pauseAfter(6)})
	for _, pl := range res.Checkpoint.Objects {
		if strings.Contains(pl.Object, "docs") {
			t.Errorf("a container read back from a crash, one of whose sources has gone, was vouched for: %s",
				pl.Object)
		}
	}
	if !reportedAsProblem(res, filepath.Join(f.src, "docs", "b.txt")) {
		t.Errorf("the member whose source vanished was not reported: %+v", res.Problems)
	}
}

// TestAFileThatKeepsFailingIsNamedOnce: a pause drops its Result, so a file it
// could not read rides in the checkpoint, to be named once however often it fails.
func TestAFileThatKeepsFailingIsNamedOnce(t *testing.T) {
	f := newFixture(t, 4<<20, plan.Layout{TarBelow: 1})
	f.write(map[string]int{
		"aa-gone.bin": 300 << 10, "b.bin": 300 << 10, "c.bin": 300 << 10,
		"d.bin": 300 << 10, "e.bin": 300 << 10, "g.bin": 300 << 10,
	})
	p := f.plan()
	pv := p.Volumes[0]
	gone := filepath.Join(f.src, "aa-gone.bin") // sorts first, so the first pause has met it
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}

	first := pausedWrite(t, f, pv, Options{Generation: p.Generation, Pause: pauseAfter(3)})
	if len(first.Checkpoint.Problems) == 0 {
		t.Fatal("the pause recorded no problems; the missing file was lost from the report")
	}
	second := pausedWrite(t, f, pv, Options{Generation: p.Generation, Pause: pauseAfter(5), Resume: first.Checkpoint})

	res := f.writeVolume(pv, Options{Generation: p.Generation, Resume: second.Checkpoint})
	seen := 0
	for _, pr := range res.Problems {
		if pr.Path == gone {
			seen++
		}
	}
	if seen != 1 {
		t.Errorf("%s is named %d times after two pauses; the summary's count is wrong with it: %+v",
			gone, seen, res.Problems)
	}
	if recordFor(res, gone) != nil {
		t.Error("a file that was never written is recorded as stored")
	}
}

// writeRaw writes what SaveCheckpoint will not.
func writeRaw(t *testing.T, path, body string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var w io.Writer = f
	if strings.HasSuffix(path, ".gz") {
		gz := gzip.NewWriter(f)
		defer gz.Close()
		w = gz
	}
	if _, err := io.WriteString(w, body); err != nil {
		t.Fatal(err)
	}
}

// TestATruncatedCheckpointIsRefusedRatherThanBelievedInPart: a checkpoint that
// lost its tail has its middle in doubt too, and the crash path still works.
func TestATruncatedCheckpointIsRefusedRatherThanBelievedInPart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, workdir.ResumeName)
	cp := &Checkpoint{
		Archive: "arch", Generation: 1, Volume: "V0001", Paused: "now",
		Objects: []Placed{
			{Object: "data/a.bin", Stored: 1, Records: []*catalog.Record{{Path: "/a.bin"}}},
			{Object: "data/b.bin", Stored: 2, Records: []*catalog.Record{{Path: "/b.bin"}}},
			{Object: "data/c.bin", Stored: 3, Records: []*catalog.Record{{Path: "/c.bin"}}},
		},
	}
	if err := SaveCheckpoint(path, cp); err != nil {
		t.Fatal(err)
	}
	writeRawCheckpoint(t, path, cp, cp.Objects[:2]) // the header intact, a line missing

	if _, err := LoadCheckpoint(path); err == nil {
		t.Error("a truncated checkpoint was believed as far as it went")
	} else if !strings.Contains(err.Error(), "truncated") {
		t.Errorf("the error does not say what is wrong: %v", err)
	}

	hdr, err := ReadCheckpointHeader(path)
	if err != nil {
		t.Fatalf("the header of a truncated checkpoint did not read: %v", err)
	}
	if hdr.Volume != "V0001" || hdr.Count != 3 {
		t.Errorf("the header came back as %+v", hdr)
	}
	if len(hdr.Objects) != 0 {
		t.Errorf("the header read decoded %d objects; it is meant to read one line", len(hdr.Objects))
	}
}

func writeRawCheckpoint(t *testing.T, path string, hdr *Checkpoint, objs []Placed) {
	t.Helper()
	var sb strings.Builder
	enc := json.NewEncoder(&sb)
	if err := enc.Encode(hdr); err != nil {
		t.Fatal(err)
	}
	for i := range objs {
		if err := enc.Encode(&objs[i]); err != nil {
			t.Fatal(err)
		}
	}
	writeRaw(t, path, sb.String())
}

// TestABlankCartridgeCannotTakeOverAPausedVolume: a blank loaded by mistake on
// resume was stamped as the paused volume, leaving two cartridges with one ID.
func TestABlankCartridgeCannotTakeOverAPausedVolume(t *testing.T) {
	f := newFixture(t, 8<<20, plan.Layout{TarBelow: 1 << 16})
	f.write(map[string]int{"big/one.bin": 400 << 10, "big/two.bin": 400 << 10, "small/a.txt": 900})
	p := f.plan()
	pv := p.Volumes[0]
	first := pausedWrite(t, f, pv, Options{Generation: p.Generation, Pause: pauseAfter(1)})

	ctx := context.Background()
	vol, done := f.mount("blank")
	defer done()
	_, err := Write(ctx, vol, pv, f.cat, Options{
		Archive: f.cat.Header.Archive, Generation: p.Generation, Resume: first.Checkpoint,
	})
	if err == nil {
		t.Fatalf("a blank cartridge was written as %s, which a pause left part-written on another one", pv.ID)
	}
	if id, err := VolumeIDOn(ctx, vol); err != nil || id != "" {
		t.Errorf("the refused blank was stamped %q anyway (%v)", id, err)
	}
}

func TestAPausedContainerIsAdoptedWithoutBeingReadBack(t *testing.T) {
	f := newFixture(t, 8<<20, plan.Layout{TarBelow: 1 << 16})
	f.write(map[string]int{"docs/a.txt": 800, "docs/b.txt": 800, "notes/d.txt": 800, "big.bin": 400 << 10})
	f.group = 1700
	p := f.plan()
	pv := p.Volumes[0]
	stop, watch := pauseAfterFirstContainer()
	first := pausedWrite(t, f, pv, Options{Generation: p.Generation, Pause: stop, OnObject: watch})
	var members []*catalog.Record
	for _, pl := range first.Checkpoint.Objects {
		if strings.HasPrefix(pl.Object, containerPrefix) {
			members = pl.Records
		}
	}
	if len(members) == 0 {
		t.Fatal("the pause placed no container; this test needs one")
	}

	res := f.writeVolume(pv, Options{Generation: p.Generation, Resume: first.Checkpoint})
	if res.Adopted != len(first.Checkpoint.Objects) || res.Resumed != 0 || len(res.ResumeNotes) != 0 {
		t.Errorf("adopted %d and read back %d of the %d objects the pause vouched for; notes %q",
			res.Adopted, res.Resumed, len(first.Checkpoint.Objects), res.ResumeNotes)
	}
	for _, m := range members {
		if recordFor(res, m.Path) == nil {
			t.Errorf("%s, in the adopted container, was not recorded", m.Path)
		}
	}
}
