# Working context

Read [DESIGN.md](DESIGN.md) before changing anything about the on-media format,
the catalog schema, or change detection. Those decisions were argued out and
several reversed at least once; the reasoning is recorded there so it does not
have to be rediscovered.

## Where this came from

It replaces shell scripts (`/mnt/data/Misc/watanabe-backup/*.sh`) that drove
`tar -M` across ~20 LTO-6 cartridges, holding one process open for days across
every swap. That is why **every command here handles one volume and exits**,
with state in the archive's workdir.

## Environment — the archive is not on this machine

Development happens here, under WSL on `/mnt/data`. The archive lives on a
different host (`Watanabe`), which is where `/storage` and the tape drive are.
**Nothing here can be run against real data**, and `/storage` does not exist
locally. The planner reaches the host as a static `linux/amd64` binary that gets
copied over and run there; that is why the standard-library-only rule is not
negotiable.

What *is* available locally, and is worth using before adding a measurement to
the design:

```
/mnt/data/Misc/watanabe-backup/planner/lists/*.files   202 MB, 13 volumes,
                                                       TSV: size, range, path
/mnt/data/Misc/watanabe-backup/planner/plan.json       478 MB, same data plus
                                                       hashes and item grouping
```

Those are the real 1.66 M paths and sizes from the 2026-09-02 scan. Every number
in the next section was computed from them with a few lines of Python, and any
new question about file distribution, tar overhead or packing behaviour can be
answered the same way without touching the host. Prefer the `lists` files —
they stream, and `plan.json` is 2.4× the size for fields you rarely need.

## The real archive

Every measurement below comes from the actual tree. Do not re-derive them;
do update them if the archive changes shape.

| | |
|---|---|
| Sources | `/storage`, `/storage_ssd` |
| Size | 31.24 TB, 1,656,854 files |
| Volumes needed | 13 LTO-6 (12 full + one at 62.3%) |
| Cartridges owned | ~20, so 7 spare |
| Stranded across 12 closed volumes | 756 kB — packing is not a problem |
| Cold scan | 34m50s · warm scan 1m40s |

### File size distribution — the fact that drives most decisions

| Bucket | Files | % files | Bytes | % bytes |
|---|---|---|---|---|
| < 1 KiB | 283,313 | 17.1% | 95.69 MB | 0.0% |
| 1 KiB – 1 MiB | 1,159,721 | 70.2% | 134.92 GB | 0.4% |
| 1 – 100 MiB | 189,710 | 11.5% | 4.08 TB | 13.1% |
| 100 MiB – 1 GiB | 17,429 | 1.1% | 3.30 TB | 10.6% |
| 1 – 10 GiB | 2,386 | 0.1% | 10.73 TB | 34.4% |
| > 10 GiB | 513 | 0.0% | 12.92 TB | 41.5% |

**87.3% of files hold 0.43% of the bytes.** That is why the tar threshold sits at
1 MB: it removes 1.44 M objects from the index while leaving every file that
carries meaningful data individually addressable. Tarring below 100 MB instead
would save ~12 min/volume and bury every photo in a container.

### Other measured facts

- Tar overhead on the sub-1MB set, measured against the header the writer
  builds (PAX) with a nanosecond mtime on every file: **2.59 GB**, members
  named by path or by ID alike, since the mtime alone gives each one an
  extended header. Whole-second mtimes would make it 1.17 GB with real paths
  and 1.11 GB with ID-named members. A manifest of random IDs costs **23 MB**.
- `-max-group` drives stranded space far more than the packing algorithm does:
  on a large-files-only tree, 200 GB groups strand 3.2% against 0.33% packing
  per file. On the real distribution it does not matter — the small-file tail
  tops every volume off.
- Hashing every file up front read 569 GB on the baseline, and bought nothing:
  the catalog's digests come from the writer, so `plan` has no such mode.
- Excluding regenerable trees drops **541,951 files (33% of the count) for
  147 GB (0.5% of bytes)** and does not change the volume count. The point is
  write time, not space. Largest: immich thumbnails (376,436 files / 72.65 GB,
  regenerable from originals) and monitoring PVs (164,341 files / 74.67 GB,
  live Loki/Tempo/Prometheus state that rewrites itself).
- Only 3–5 leaf directories need more than one tarball, all of them 2 parts.

## State

**Built.** A cycle runs end to end: plan, write one volume at a time, verify,
restore. Each package's tests and the VM scenarios cover it; see
[TESTING.md](TESTING.md).

| | |
|---|---|
| `internal/volume` | the backend seam, and a directory as a volume |
| `internal/workdir` | one directory per archive: layout, resolution, `-archive`, the pause's two files, the lock |
| `internal/catalog` | records, history queries, `Lost`, `Tombstone`, the cheap header read, atomic file writes |
| `internal/scan` | walk, exclusions, hashing, `Diff` |
| `internal/plan` | `Group`, `Layout`, `Pack` |
| `internal/archive` | `Write`, `Verify`, `Restore`, containers, both headers, volume identity, pause and resume |
| `cmd/kura` | one file per command |
| `nix/e2e/scenarios` | NixOS VMs: real cartridges, swaps, ENOSPC, power cuts, a pause across a reboot |

**A write can be stopped and picked up again.** Ctrl-C, SIGTERM, SIGHUP or
`kura pause` make it finish the object in flight, flush the volume, record what
it placed and exit; the host can then be switched off. The next `kura write`
resumes without reading back what the pause vouched for, while a run that died
reads the medium back. DESIGN §11.1.

**No command names kura's own files.** Each archive owns a workdir
(`/var/lib/kura/<archive-id>/`, or the same under `$KURA_HOME`; its files are in
`workdir.go`). `plan` creates it and everything after finds it; `-workdir` or
`-archive` picks between archives, and `-archive` is an assertion rather than a
lookup. `plan` mints the archive ID with the plan file, so a dry run or a refusal
leaves no archive behind. A workdir lost outright cannot be rebuilt yet:
`kura plan -archive <id>` keeps only the identity, so the workdir needs a backup.
`plan` refuses to replace a part-written cycle unless `-force`, and a plan or
checkpoint it cannot read counts as one. DESIGN §10.3.

`-mount` names the mount point, never the device; which cartridge is loaded comes
from its own `kura.volume.json`. DESIGN §10.1.

**Where each decision lives.**

- **`plan` decides the layout**: which files share a container, what each is
  called, and how many bytes that occupies. `Entries` is the authoritative list a
  writer reads back; deciding twice is how a plan and a writer drift apart.
- **`archive` executes it** and names data objects, which are pure functions of
  the path.
- Packing works in **stored** bytes, grouping in **source** bytes. `-max-group`
  is a locality decision about what a restore must mount together; capacity is
  not.

The on-media layout is DESIGN §3.1.

**Not started.** Encryption, the LTFS backend, `reclaim`, `repair`, `forget`,
`erase`, parity.

## Conventions

- **Standard library only.** The binary has to copy onto a backup host and run.
  A dependency needs an argument. Test tooling lives outside the module (the
  coverage gate is a script in `nix/covcheck.nix`, the VM suite is Nix), so
  `go list -deps ./...` stays empty of anything but the standard library.
- Tests carry the reasoning for anything non-obvious, in the test name and a
  comment. Several document a bug that was actually hit, such as
  `TestDeletionAfterRewriteStaysDeleted`, `TestCTimeCatchesContentChange…` and
  `TestWalkOverlappingRootsCountsOnce`. Do not "simplify" those away.
- `gofmt -w . && go vet ./... && go test ./...` before calling anything done.
- Comments explain *why*, not what, in one line where they can.
- **Coverage is a contract, not a report.** `.covcheck.json` holds a floor per
  package; `make cover-gate` enforces them and `covcheck ratchet` raises them.
  Floors only go up automatically; lowering one is a hand edit whose diff
  carries the argument.
- **Anything that only fails on real media gets an e2e scenario**, not a mock,
  one VM each in `nix/e2e/scenarios/`. See [TESTING.md](TESTING.md).
- **Exit codes are zero or not.** Callers read the error message; nothing
  branches on a specific code.

## Things that will bite

- **A bug here destroys data.** Anything that touches the write path or the
  catalog needs the failure case tested, not just the success.
- **`Put` is atomic, `Sync` is durable** (DESIGN §4). Do not "fix" this by adding
  a sync to `Put`: an fsync per object costs an hour or more per volume.
- **`Put` needs the size up front**, so a container is staged locally first;
  `-tar-max` bounds that staging file.
- **A volume must have room for its own index.** `PackOptions.MetadataReserve`
  holds it back, estimated as the larger of the catalog file and 122 B per
  record, since the file lacks the records this cycle adds.
- **Tar framing is not free.** `plan.tarMemberBytes` counts it for the header the
  writer builds (`plan.MemberHeader`); the estimate must never come in under the
  truth, or a volume the plan said would fit will not.
- **Overwriting an object name is an error**, not a replace: on media that never
  reclaims space, a repeated name means the catalog lost track of what it stored.
- **A plan and a catalog are one pair.** `write` checks lineage (archive) and
  cycle (plan ID) before the first object, never a fingerprint of the catalog
  file, which `write` rewrites after every volume. A hand-copied `plan.json` is
  the one route left to crossing them. DESIGN §10.2.
- **Nothing mutable goes at the root of a volume**: LTFS appends a modified file
  and strands the old blocks, so per-cycle data lives under `generations/gNNNN/`.
  DESIGN §3.1.
- **Object names are untrusted input.** `volume.resolve`'s lexical check and the
  `os.Root` every object goes through are both needed; any new backend needs both.
- **A name kura lengthens has to fit in 255 bytes.** Anything that appends to a
  name goes through `plan.FitName` (DESIGN §4.1).
- **`plan`, `write` and `verify` hold the workdir's lock**, since each saves state
  loaded hours earlier. A new command that saves state takes it too; `kura pause`
  must not, since it signals a write that holds it.
- **A volume's identity comes off the medium, never from the drive.**
  `volume.Volume` has no `ID()`; `Reconcile` checks a written cartridge against
  the plan and stamps a blank one. DESIGN §3.1.
- **`-mount` must be a real mount point**, checked against `/proc/self/mountinfo`.
  Tests pass the hidden `-allow-any-dir`. DESIGN §10.1.
- **A pause** syncs before it records the checkpoint, writes no catalog in either
  place, leaves nothing on the medium, and reports an object it can no longer
  vouch for instead of re-reading it. DESIGN §11.1.
- **A crash resume is checked against the source, never the medium alone**: a
  power cut leaves objects at full size and zero-filled, and they read back fine.
  An object that no longer matches is a reported problem; the next cycle writes
  the file to another cartridge.
- **A split file's pieces must all come from one version of it.** The first
  fragment's record, ctime included, is the stamp the rest are held to. A split
  record has no whole-file digest, so a suspect is settled against each
  fragment's own; one whose fragments do not cover the file is rewritten.
- **A catalog copy is never trusted by the name it occupies.** Each write takes a
  block of 100 copy numbers; the newest block is the index, and a superseded one
  is listed, not checked.
- **A volume is in service the moment a generation writes it, records or not.**
  The timeline says whether this generation wrote it, the inventory whether the
  ID is in service; `write` refuses to stamp a blank cartridge with one that is.
- **One cartridge cannot hold two versions of a path.** That fails the volume,
  not the file: a volume ID was reused across generations, so re-plan.
- **Never rely on mtime alone.** DESIGN §6.
- **We correct no errors.** DESIGN §8.1.

## Assumptions, not measurements

Everything in "The real archive" was measured. These were not, and each one has
a decision leaning on it. Confirm before treating any of them as settled — and
if one turns out wrong, follow the link to what has to move with it.

| Assumption | What rests on it | How to settle it |
|---|---|---|
| LTFS costs ~20–50 ms per file written | The 1 MB tar threshold. The *shape* of the curve is robust — it comes from the file-size distribution, not the constant — but the "12 min/volume" style figures do not | Time one small-file volume against one large-file volume of equal bytes |
| The drive answers SCSI `LOG SENSE` while LTFS holds the mount | Whether health can be sampled during a write, or only at mount and unmount | Try it; fall back to sampling at mount/unmount |
| Tape damage is a contiguous band across the medium | Whether parity must be striped across the tape or may sit in one region | Confirm the failure geometry before implementing parity at all |
| Read throughput degrades measurably on marginal media | Channel 3 of the degradation signals (DESIGN §8.1) | Needs a baseline first: collect MB/s per volume per scrub from the very first scrub, since a trend started late is worthless |
| LTO-6 usable capacity ≈ 2.5 TB | Planning arithmetic | Do not assume — LTFS reserves for the index partition. Read free space from the mounted filesystem, which also picks up compression gain |
| `/proc/self/mountinfo` reports LTFS as `fuse.ltfs` | How the LTFS backend is recognised without a `--backend` flag, and therefore which `Sync` runs (DESIGN §10.1) | `findmnt -o SOURCE,FSTYPE,MAJ:MIN /mnt/lto` against a mounted cartridge — one command, and it also says whether the source string happens to carry the device |
| LTFS flushes its index on demand, via the `ltfs.sync` virtual EA | `Volume.Sync` on tape, and with it the pause's promise that the host can be switched off (DESIGN §11.1). Without it the index only lands at unmount, so durability would require owning the mount — and a pause would have to write its checkpoint after the release rather than after the flush | Set the EA on a mounted cartridge and check the index generation moved. `syscall.Setxattr` is in the standard library, so the mechanism costs no dependency |
| `/sys/class/scsi_tape/*/device` and `/sys/class/scsi_generic/*/device` resolve to the same SCSI address | Finding the drive's sg node without asking the operator, which is what keeps `-device` an override rather than a required flag | Compare the two symlinks on the host. The `scsi_generic` half is confirmed; the tape half needs a drive attached |

## Working style

Several decisions in DESIGN.md reversed at least once during design, and the
reversals are recorded next to the conclusions on purpose. Reopening one is
fine; reopening it *without new information* wastes the record. Where a number
would settle an argument, compute it from the `lists` files rather than
reasoning about it — that is how the tar threshold, the exclusion set and the
grouping rule were all decided, and each time the measurement contradicted the
intuition.

## Open

- **Symlinks, hardlinks and specials are skipped by the scan and never
  recorded**, so a restore does not recreate them; a hardlinked duplicate's data
  is stored once, under its first path. No data is lost, but a restored tree is
  not yet faithful.
- **Every cycle starts fresh volumes.** `plan.Pack` packs into blank ones only:
  a partly-filled volume's free space has to be read from the mounted volume,
  and `plan` has no backend. That wastes the tail of every cartridge.
- **Startup reconciliation is partial** (DESIGN §11). Blank and foreign are
  handled, and a volume that is ahead stops with an error rather than being
  adopted. DB ahead and divergent are not detected at all.
- **Module path.** Currently the placeholder `kura`. Needs a real one before
  publishing: `go mod edit -module <path>` plus a find/replace on imports, on
  `-coverpkg=kura/...` in the Makefile, `flake.nix` and `nix/kura.nix`, and on
  `.covcheck.json`'s package keys.
- **Licence.** Apache-2.0 intended, for the patent grant; not yet added.
- **Retention horizon**, not needed until reclamation ships.
