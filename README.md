Yes, I know, this is currently a slop.

I will at some point do the whole code review, but can't sure when it will be.
Would appreciate any help (including just pointing out what I've missed) if you're interested.

---
# kura

An archiver for **offline, append-only media** (LTO tape, optical, or a shelf
of rotating disks) handled by a person on a schedule measured in weeks.

A *kura* (蔵) is the thick-walled storehouse a Japanese household kept apart from
the house: built to hold documents and valuables through fire, theft and time,
and opened deliberately rather than often. That is the relationship this tool
assumes you have with your media.

> **Status: early, but it works.** A full cycle runs: plan, write a volume at a
> time, verify, restore. Tape support is not built; the file backend is, and it
> is a real backend for an archive on rotating disks. Encryption is not built.

The model is a set of fixed-capacity volumes that are written once, never
reclaimed in place, mounted by hand, and left alone for weeks between handling.
After a baseline, a cycle writes only new content: moved and copied files cost a
catalog entry, not a rewrite. Space is never reclaimed, so every past state of
the tree stays restorable.

It is not for online targets (S3, rsync destinations, live repositories), where
[restic][], [borg][] and [rclone][] are better. And it corrects nothing: a volume
whose digests stop matching is a cartridge to copy while it still reads.

[restic]: https://restic.net
[borg]: https://borgbackup.readthedocs.io
[rclone]: https://rclone.org

## Using it

```sh
# Work out what has to be written and onto which volumes. Touches no drive.
kura plan -root /storage -exclude-from media.exclude

# Write one volume, then exit. Run it again with the next cartridge loaded.
kura write -mount /mnt/lto

# Read a volume back and check it against the digests written with it.
kura verify -mount /mnt/lto

# Which cartridge is most overdue a check?
kura volumes

# Put a past state back. One volume at a time; it says what is still to mount.
kura restore -mount /mnt/lto -into /restore -at-gen 7

# What was the archive at generation 7, and can all of it still be read?
kura at-gen 7    # exits non-zero if anything is lost
kura history
```

Every command handles one volume and exits, with state in the archive's workdir
(`/var/lib/kura/<archive-id>`, or the same under `$KURA_HOME`), so the drive can
sit powered off for weeks between cartridges. Nothing in the workdir is the
operator's to name; `-workdir` or `-archive` picks between archives when a host
holds more than one. kura's commands read their records from the workdir, and
nothing rebuilds one from the volumes yet, so back it up.

`-mount` is where the medium is mounted, the same path every time: mount the
medium yourself and point kura at it. A path that is not a mounted filesystem is
refused, because writing there would fill the host's disk and record a volume
that is on no medium. Which cartridge is loaded is read from the volume itself,
so the wrong one is refused, and a blank one becomes whatever volume the plan
asked for.

Scanning a ZFS snapshot works with `-root /storage/.zfs/snapshot/x=/storage`,
which records the files under the live path so their identity survives the
snapshot being renamed each cycle.

## What a volume looks like

Nothing about the layout needs this tool to read it back:

```
kura.archive.json                what archive this is
kura.volume.json                 which cartridge of it this one is
generations/g0001/catalog.000.jsonl.gz    the index, written twice per cycle
generations/g0001/catalog.001.jsonl.gz
data/storage/Movie/film.mkv      files large enough to be worth addressing
containers/g0001/storage/Docs.part001.tar    everything small, bundled for speed
```

Small files are bundled because the filesystem charges per file, not per byte.
The containers are ordinary tars.

## Documents

- [DESIGN.md](DESIGN.md): the settled decisions and why they went that way.
- [CLAUDE.md](CLAUDE.md): working context: measurements, conventions, state.
- [TESTING.md](TESTING.md): coverage and the end-to-end VM suite.

## Building

```sh
go test ./...
CGO_ENABLED=0 go build ./cmd/kura
```

Standard library only, so the binary is static and copies onto a backup host
with nothing to install alongside it.
