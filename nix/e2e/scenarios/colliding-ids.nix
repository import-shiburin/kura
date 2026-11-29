# Volume IDs count up from LTO001 in every archive, skipping only what that archive's own catalog
# lists as written, so a second archive on the host names LTO001 too.
#
# Slots 1-3: archive A's first generation. 4: A's second. 5: archive B. 6-7: spares.
{ lib, pkgs }:

{
  description = "colliding volume IDs cannot lose data or hijack an archive";

  cartridges = [
    128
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

    SECOND = "/var/lib/kura/second"
    THIRD = "/var/lib/kura/third"

    def written_ids(workdir):
        return [v["id"] for v in catalog_header(machine, catalog_path(workdir)).get("volumes", [])]

    with subtest("archive A writes its first generation with the defaults"):
        make_source(machine, spec="tiny=60,small=30,medium=3", seed=61)
        kura(
            machine, "plan",
            "-root", STORAGE, "-workdir", WORKDIR,
            "-capacity", "16MB", "-max-group", "8MB",
        )
        gen1 = plan_volumes(machine)
        assert 2 <= len(gen1) <= 3, f"slots 1-3 are reserved for this cycle, plan wants {gen1}"
        for slot, vid in enumerate(gen1, start=1):
            blank(machine, slot)
            write_volume(machine, slot)
        assert sorted(written_ids(WORKDIR)) == sorted(gen1), written_ids(WORKDIR)

    with subtest("a second cycle allocates volume IDs the archive has not used"):
        # edit a file the first cartridge holds: a plan reusing that cartridge's ID would find its name taken
        mount = load(machine, 1)
        held = machine.succeed(f"find {mount}/data -name 'medium-*' | sort | sed -n 1p").strip()
        assert held, "the first cartridge holds no medium-sized file"
        edited = "/" + os.path.relpath(held, f"{mount}/data")
        unload(machine)
        rewrite_in_place(machine, edited)
        kura(
            machine, "plan",
            "-root", STORAGE, "-workdir", WORKDIR,
            "-capacity", "16MB", "-max-group", "8MB",
        )
        gen2 = plan_volumes(machine)
        assert gen2, "generation 2 has nothing to write"
        clash = sorted(set(gen2) & set(written_ids(WORKDIR)))
        assert not clash, (
            f"generation 2 plans to write {clash}, which the catalog already lists as written: "
            f"two cartridges would answer to one ID"
        )

    with subtest("the generation-1 cartridge in the drive cannot swallow the edit"):
        # a refusal and a real write are both fine; the restore decides
        mount = load(machine, 1)
        status, out = kura_status(machine, "write", "-workdir", WORKDIR, "-mount", mount, "-quiet")
        unload(machine)
        machine.log(f"write onto the gen-1 cartridge: status {status}\n{out}")
        last = write_until_done(machine, len(gen1) + 1)

        # a failed restore means a record points at bytes that are not on the cartridge carrying its ID
        failures = []
        for s in range(1, last + 1):
            mount = load(machine, s)
            machine.succeed("mkdir -p /tmp/restore-gen2")
            status, out = kura_status(
                machine, "restore", "-workdir", WORKDIR, "-mount", mount, "-into", "/tmp/restore-gen2",
            )
            unload(machine)
            if status != 0:
                failures.append(f"slot {s}:\n{out}")
        assert not failures, (
            "restoring generation 2 failed on a cartridge the catalog vouches for:\n" + "\n".join(failures)
        )
        assert_trees_identical(machine, STORAGE, restored_path("/tmp/restore-gen2"))

    with subtest("archive B writes its first cartridge, also LTO001"):
        blank(machine, 5)
        kura(
            machine, "plan",
            "-root", STORAGE, "-workdir", SECOND,
            "-capacity", "16MB", "-max-group", "8MB",
        )
        write_volume(machine, 5, "-quiet", workdir=SECOND)
        b_archive = catalog_header(machine, catalog_path(SECOND))["archive"]
        assert written_ids(SECOND)[0] == gen1[0], (
            f"this scenario needs both archives to name their first cartridge alike, "
            f"got {written_ids(SECOND)} and {gen1}"
        )

    with subtest("a new archive's first write refuses another archive's cartridge"):
        # C has written nothing, but its plan has minted its archive ID
        kura(
            machine, "plan",
            "-root", STORAGE, "-workdir", THIRD,
            "-capacity", "16MB", "-max-group", "8MB",
        )
        mount = load(machine, 5)
        before = count_files(machine, f"{mount}/data", f"{mount}/containers")
        out = kura(machine, "write", "-workdir", THIRD, "-mount", mount, "-quiet", fails=True)
        after = count_files(machine, f"{mount}/data", f"{mount}/containers")
        unload(machine)
        assert_contains(out, "belongs to another archive", "the refusal")
        assert after == before, f"archive C placed {after - before} objects on archive B's cartridge"
        c_archive = catalog_header(machine, catalog_path(THIRD)).get("archive")
        assert c_archive != b_archive, "archive C adopted archive B's identity"

    with subtest("verify refuses another archive's cartridge"):
        out = verify_volume(machine, 5, fails=True)
        assert_contains(out, "belongs to another archive", "the refusal")
        # nothing of A's was marked lost: at-gen fails on any hole
        kura(machine, "at-gen", "-workdir", WORKDIR, "1")
        kura(machine, "at-gen", "-workdir", WORKDIR, "2")

    with subtest("restore refuses another archive's cartridge"):
        out = restore_volume(machine, 5, "/tmp/foreign", fails=True)
        assert_contains(out, "belongs to another archive", "the refusal")
        assert count_files(machine, "/tmp/foreign") == 0, "a refused restore still produced files"
  '';
}
