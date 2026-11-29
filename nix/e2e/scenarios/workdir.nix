# DESIGN §10.2, §10.3. The one route left to a crossed plan and catalog is a plan.json copied in by hand.
#
# Slots: 1-3 the first archive's opening cycle, 4-5 a second archive over the same tree, 6 the first
# archive's second cycle.
{ lib, pkgs }:

{
  description = "a cycle runs with nothing named, and a plan refuses another archive";

  cartridges = [
    128
    128
    128
    128
    128
    128
  ];
  memorySize = 1024;

  script = ''
    machine.start()
    machine.wait_for_unit("multi-user.target")

    # the default root rather than the prelude's named workdir: naming nothing is what is under test
    ROOT = "/var/lib/kura"
    OTHER = "/var/lib/kura/second"
    CARRIED = "/tmp/carried-plan.json"
    RIVAL = "/tmp/rival-plan.json"

    def archive_dirs():
        out = machine.succeed(f"ls -1 {ROOT} 2>/dev/null || true").split()
        return sorted(d for d in out if len(d) == 32 and all(c in "0123456789abcdef" for c in d))

    with subtest("a first plan invents the archive and its workdir"):
        make_source(machine, spec="tiny=100,small=40,medium=4", seed=31)
        out = kura(machine, "plan", "-root", STORAGE, "-capacity", "16MB", "-max-group", "8MB")

        dirs = archive_dirs()
        assert len(dirs) == 1, f"expected one archive under {ROOT}, got {dirs}"
        main = f"{ROOT}/{dirs[0]}"
        assert_contains(out, f"plan written to {main}/plan.json", "the plan lands in the workdir")
        machine.succeed(f"test -d {main}/stage")

        p = read_json(machine, f"{main}/plan.json")
        assert p.get("archive") == dirs[0], f"plan names archive {p.get('archive')!r}, wanted {dirs[0]}"
        assert p.get("id"), "the plan has no ID, so nothing identifies the cycle it starts"
        first_plan_id = p["id"]

        volumes = [v["id"] for v in p["volumes"]]
        assert 2 <= len(volumes) <= 3, f"slots 1-3 are reserved for this cycle, plan wants {volumes}"

    with subtest("the whole cycle runs with only -mount"):
        for slot in range(1, len(volumes) + 1):
            blank(machine, slot)
            mount = load(machine, slot)
            out = kura(machine, "write", "-mount", mount, "-quiet")
            unload(machine)
            assert_contains(out, "=== WROTE", f"volume in slot {slot}")
        machine.succeed(f"test -f {main}/catalog.jsonl.gz")

    with subtest("the reads find it too, with nothing named"):
        assert_contains(kura(machine, "volumes"), volumes[0], "inventory")
        assert_contains(kura(machine, "history"), "GEN", "timeline")
        assert_contains(kura(machine, "at-gen", "1"), "files", "state at generation 1")

    with subtest("the cycle is recorded under the plan that wrote it"):
        entries = [g for g in catalog_header(machine, f"{main}/catalog.jsonl.gz")["timeline"] if g["gen"] == 1]
        assert len(entries) == 1, f"expected one generation-1 entry, got {entries}"
        assert entries[0]["plan"] == first_plan_id, (
            f"generation 1 is recorded under plan {entries[0]['plan']!r}, not {first_plan_id!r}"
        )

    with subtest("re-planning a part-written cycle is refused"):
        # enough new data for two volumes: a one-volume cycle is never part written
        make_source(machine, spec="tiny=40,small=20,medium=4", seed=77, root=f"{STORAGE}/more")
        kura(machine, "plan", "-root", STORAGE, "-capacity", "16MB", "-max-group", "8MB")
        next_volumes = [v["id"] for v in read_json(machine, f"{main}/plan.json")["volumes"]]
        assert len(next_volumes) >= 2, f"this subtest needs a multi-volume cycle, got {next_volumes}"

        blank(machine, 6)
        mount = load(machine, 6)
        kura(machine, "write", "-mount", mount, "-quiet")
        unload(machine)

        out = kura(machine, "plan", "-root", STORAGE, "-capacity", "16MB", "-max-group", "8MB", fails=True)
        assert_contains(out, "only part written", "re-plan over a live cycle")
        assert_contains(out, "-force", "the way out is offered")

    with subtest("-force gets through, because sometimes that is what is meant"):
        out = kura(machine, "plan", "-root", STORAGE, "-capacity", "16MB", "-max-group", "8MB", "-force")
        assert_contains(out, "plan written", "forced re-plan")

    with subtest("a plan that cannot be read is refused, not taken for no cycle at all"):
        # regression: a plan killed part way left a stub that switched off the refusal above
        machine.succeed(f"cp {main}/plan.json /tmp/plan.good && truncate -s 100 {main}/plan.json")
        out = kura(machine, "plan", "-root", STORAGE, "-capacity", "16MB", "-max-group", "8MB", fails=True)
        assert_contains(out, "cannot tell whether the current cycle is part written", "a truncated plan")
        assert_contains(out, "-force", "the way out is offered")
        machine.succeed(f"cp /tmp/plan.good {main}/plan.json")

    with subtest("a second command is refused while one holds the workdir"):
        # regression: two commands at once each saved what they had loaded, erasing the other's record
        start_background(machine, f"flock -o {main}/lock sleep 600", "/tmp/holder.pid", "/tmp/holder.log")
        wait_for(machine, f"! flock -n {main}/lock true")
        out = kura(machine, "plan", "-root", STORAGE, "-capacity", "16MB", "-max-group", "8MB", "-dry-run", fails=True)
        assert_contains(out, "another kura command is using", "a held workdir")
        machine.succeed("kill $(cat /tmp/holder.pid)")
        wait_for(machine, f"flock -n {main}/lock true")

    with subtest("a plan nothing has been written from is replaced freely"):
        kura(machine, "plan", "-root", STORAGE, "-workdir", OTHER, "-capacity", "16MB", "-max-group", "8MB", "-prefix", "OTH")
        machine.succeed(f"cp {OTHER}/plan.json {RIVAL}")
        kura(machine, "plan", "-root", STORAGE, "-workdir", OTHER, "-capacity", "16MB", "-max-group", "8MB", "-prefix", "OTH")

        rival = read_json(machine, RIVAL)
        started = read_json(machine, f"{OTHER}/plan.json")
        assert rival["generation"] == started["generation"], (
            f"the rival plan is generation {rival['generation']}, the started one {started['generation']}"
        )
        assert rival["id"] != started["id"], "two plan runs produced the same ID"
        assert rival.get("archive") and rival["archive"] == started["archive"], (
            f"both plans were made in one workdir, so both name its archive: {rival.get('archive')!r}, {started.get('archive')!r}"
        )

    with subtest("two archives under the root refuse to be guessed between"):
        blank(machine, 4)
        mount = load(machine, 4)
        kura(machine, "write", "-workdir", OTHER, "-mount", mount, "-quiet")
        unload(machine)

        second = catalog_header(machine, f"{OTHER}/catalog.jsonl.gz")["archive"]
        machine.succeed(f"mv {OTHER} {ROOT}/{second}")
        assert len(archive_dirs()) == 2, f"expected two archives, got {archive_dirs()}"

        out = kura(machine, "volumes", fails=True)
        assert_contains(out, "holds 2 archives", "ambiguous root")
        for d in archive_dirs():
            assert_contains(out, d, "both candidates named")
        assert_contains(out, "-archive", "the way out is offered")

    with subtest("a second plan for a cycle already started is refused"):
        # the rival has the same archive and generation; only its ID differs
        own = f"{ROOT}/{second}/plan.json"
        machine.succeed(f"cp {own} /tmp/plan.own && cp {RIVAL} {own}")
        out = kura(machine, "write", "-archive", second, "-mount", "/mnt/lto", fails=True)
        machine.succeed(f"cp /tmp/plan.own {own}")
        assert_contains(out, "was started by a different plan", "a second plan for the cycle")

    with subtest("-archive picks between them, and asserts when a path is also given"):
        assert_contains(kura(machine, "volumes", "-archive", second), second, "selected by archive")

        out = kura(machine, "volumes", "-workdir", main, "-archive", second, fails=True)
        assert_contains(out, "holds archive", "mismatched assertion")
        assert_contains(out, second, "mismatched assertion names what was asked for")

    with subtest("a moved workdir still works"):
        # moved under the root a moment ago, and nothing in it names the path it had
        moved = read_json(machine, f"{ROOT}/{second}/plan.json")
        assert len(moved["volumes"]) >= 2, (
            f"the second archive needs a volume left to write, got {[v['id'] for v in moved['volumes']]}"
        )

        blank(machine, 5)
        mount = load(machine, 5)
        out = kura(machine, "write", "-archive", second, "-mount", mount, "-quiet")
        unload(machine)
        assert_contains(out, "=== WROTE", "a moved workdir still writes")

    with subtest("a plan carried in from another archive is refused"):
        # every plan names its archive from the start, so the main archive's will do
        machine.succeed(f"cp {main}/plan.json {CARRIED}")
        carried = read_json(machine, CARRIED)
        assert carried.get("archive") and carried["archive"] != second, (
            f"the carried plan names archive {carried.get('archive')!r}; this proves nothing without a different one"
        )

        own = f"{ROOT}/{second}/plan.json"
        machine.succeed(f"cp {own} /tmp/plan.own && cp {CARRIED} {own}")
        out = kura(machine, "write", "-archive", second, "-mount", "/mnt/lto", fails=True)
        machine.succeed(f"cp /tmp/plan.own {own}")
        assert_contains(out, "was made against archive", "crossed archives")
        assert_contains(out, "not the same archive", "crossed archives")
  '';
}
