# Testing

Two halves that share one number.

**Coverage** is measured with the Go toolchain and held to a per-package
contract by `covcheck`. **End-to-end** tests are NixOS VMs, one per scenario,
each booting a machine with real block devices standing in for cartridges.

They are not separate pipelines. The instrumented binary the VMs run emits the
same raw counter format `go test -cover` emits, so one `go tool covdata`
invocation unions them into a single profile.

```
go test -cover ──┐
                 ├─→ raw covdata counters ─→ merged.profile ─→ report / gate / html
kura -cover in ──┘
   a NixOS VM
```

`make help` lists every target. The ones that matter: `make cover` (unit
coverage, reported, never gated), `make cover-todo` (the biggest uncovered blocks,
worst first: what to write next), `make e2e` and `make e2e-1 S=bitrot`, and
`make cover-all`, which builds `.#coverage`: every scenario, merged with the unit
tests and gated, leaving `merged.profile`, `coverage.html`, `report.txt` and
`uncovered.txt`.

---

## Coverage

### The contract

`.covcheck.json` holds a floor per package plus one for the module. Floors, not
targets: a build fails when a package drops below its number, or is missing from
the profile. Per package rather than one total, because a single number lets a
well-tested package pay for a neglected one and says nothing about where to work.

`covcheck` is a short script in `nix/covcheck.nix` (`report`, `uncovered`, `gate`,
`ratchet`, `merge`). The ratchet only ever raises a floor. If coverage genuinely
has to fall (a package deleted, a feature cut), the floor is edited by hand and
the diff carries the argument.

The floors describe the **whole** suite: unit tests plus every scenario. Ratchet
only from a merge of both (`make cover-ratchet`); a merge missing a scenario
would quietly redefine what the contract measures. While a scenario fails,
merge unit counters with the scenarios that do build **from a single source
tree**: counters from two revisions of one package accumulate rather than merge,
and the inflated denominator reads as a collapse that is not there.

The gate is a script outside the Go module, so `go list -deps ./...` stays
standard library only and tooling stays out of the denominator.

### Pinning the denominator

`-coverpkg=kura/...` spans the module, so a test in one package credits the code
it drives in another; without it every package flatters itself by measuring only
its own files. A package linked into no test binary does not appear in that pod
at all, but the instrumented CLI binary links everything, so its pod pins the
full denominator whenever e2e coverage is in the merge.

---

## End-to-end

### What a VM buys

Everything in `internal/` is already tested in-process, and those tests are
faster and more precise than a VM will ever be. The scenarios exist for the
things a temp directory cannot produce:

| | |
|---|---|
| **Real capacity** | A cartridge is a block device with a filesystem on it. When a plan over-promises, the refusal comes from the kernel, not from kura's own arithmetic. |
| **Real swaps** | Every `kura write` starts, writes one volume, and exits before the next cartridge is mounted. That is the contract the whole tool exists for, and it is only meaningful across processes. |
| **Real ctime** | DESIGN §6 turns on ctime being nanoseconds while mtime is seconds. That is ext4's behaviour, not a mock's. |
| **Real crashes** | The power is cut from inside the guest once the write has placed objects, and the volume must not have been recorded. `Put` deliberately does not fsync, so what survives is the medium's business, and the archive still has to converge. |
| **os.Exit paths** | Every argument error, every refusal, every `fatal()` ends the process. No in-process test survives one. They are most of `cmd/kura`. |

Two lessons the suite taught. Unit tests of a reading half against hand-written
records cannot notice that no producer exists: deletions were tombstoned by
nothing until a real cycle ran end to end. And a harness that hands over the
answer passes over any implementation: mounting each cartridge at its own path
let the wrong-cartridge check agree with itself, which is why every cartridge
now mounts at one fixed `/mnt/lto`.

### Adding a scenario

Drop a file in `nix/e2e/scenarios/`. Nothing else is edited, not the flake,
not CI, not a registry. The directory is read at evaluation time and each file
becomes `checks.<system>.e2e-<name>`.

```nix
# nix/e2e/scenarios/my-thing.nix
{ lib, pkgs }:

{
  description = "one line, printed at the top of the log";

  cartridges = [ 192 192 ];   # MB per slot; each gets a qemu serial
  memorySize = 2048;          # optional
  diskSize = 6144;            # optional

  script = ''
    machine.start()
    machine.wait_for_unit("multi-user.target")

    with subtest("it does the thing"):
        make_source(machine, spec="tiny=100,small=40", seed=1)
        kura(machine, "plan", "-root", STORAGE, "-workdir", WORKDIR,
             "-capacity", "48MB")
        volumes = plan_volumes(machine)
        blank(machine, 1)
        write_volume(machine, 1)
        assert_contains(verify_volume(machine, 1, "-volume", volumes[0]), "Clean.")
  '';
}
```

Coverage collection is appended automatically. `nix/e2e/prelude.py`, prepended
to every scenario, holds the helpers; `kura(..., fails=True)` asserts a failure
and returns the output to check, since exit codes say only zero or not.
`nix/e2e/mktree.py` builds deterministic trees whose sizes straddle the 1 MB tar
threshold.

### What the driver does to your script

- **Every command runs under `set -euo pipefail`.** `find a b | wc -l` fails
  outright when `b` does not exist yet, which is the normal state while a write
  is in progress. Guard with `|| true`, or use `count_files()`.
- **The script is type-checked.** `re.search(...).group(1)` is rejected, because
  `search` can return `None`. Put the parse in a prelude helper that handles it.
- **The script is linted.** An import in the prelude that no scenario uses fails
  every scenario, since the prelude and the scenario are checked as one file.

Anything that has to happen *during* a write runs inside the guest: the driver
polls about once a second, and a write here finishes in less. The `freeze`
helper stops the writer with `SIGSTOP` once it has placed objects, which is how
a kill, a power cut and a pause are all made to land mid-volume.

### Cartridges

Slots are addressed by qemu serial (`/dev/disk/by-id/virtio-kura-slot-N`), never
by kernel device order, and every cartridge mounts at the same `/mnt/lto`: a
drive is one path, so kura has to tell which volume it holds from the medium.

### Scaling and debugging

Each scenario is its own derivation: Nix runs them in parallel up to `max-jobs`,
caches the unchanged, and attributes a failure to one scenario. CI builds the
same named checks as a matrix. `make e2e-shell S=bitrot` boots one interactively,
with a Python REPL holding `machine` and every prelude helper.

`make e2e-list` lists the scenarios; each file's header and `description` say
what it proves.
