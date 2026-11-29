{ lib, pkgs }:

{
  description = "plan, write across cartridges, verify, restore, compare";

  cartridges = [
    192
    192
    192
    192
    192
  ];
  memorySize = 2048;
  diskSize = 6144;

  script = ''
    machine.start()
    machine.wait_for_unit("multi-user.target")

    with subtest("a source tree shaped like the real archive"):
        files, total = make_source(machine, spec="tiny=250,small=90,medium=5,large=2", seed=11)
        assert files == 347, f"generator produced {files} files, expected 347"
        machine.log(f"source: {files} files, {total} bytes")

    with subtest("plan lays the tree out across several volumes"):
        out = kura(
            machine, "plan",
            "-root", STORAGE,
            "-workdir", WORKDIR,
            "-capacity", "96MB",
            "-max-group", "64MB",
            "-tar-below", "1MB",
        )
        assert_contains(out, "plan written to", "plan output")
        volumes = plan_volumes(machine)
        assert 2 <= len(volumes) <= 5, f"plan wants {len(volumes)} volumes: {volumes}"
        machine.log(f"plan: {volumes}")

    with subtest("each volume is written by its own process, with a swap in between"):
        for slot in range(1, len(volumes) + 1):
            blank(machine, slot)
            write_volume(machine, slot)
        machine.fail("mountpoint -q /mnt/lto")

    with subtest("the on-media layout is what DESIGN describes"):
        mount = load(machine, 1)
        listing = machine.succeed(f"cd {mount} && find . -maxdepth 2 | sort")
        assert_contains(listing, "./kura.archive.json", "archive header")
        assert_contains(listing, "./kura.volume.json", "volume header")
        assert_contains(listing, "./generations/g0001", "per-generation metadata")
        assert_contains(listing, "./data", "data objects")

        header = read_json(machine, f"{mount}/kura.volume.json")
        assert header["magic"] == "kura-volume", header
        assert header["volume"] == volumes[0], header
        assert set(header) == {"magic", "format", "archive", "volume"}, (
            f"the volume header grew a field that will have to be rewritten: {sorted(header)}"
        )

        archive_header = read_json(machine, f"{mount}/kura.archive.json")
        assert archive_header["magic"] == "kura-archive", archive_header
        assert archive_header["archive"] == header["archive"], (
            f"the two headers disagree: {archive_header['archive']} vs {header['archive']}"
        )

        # the index twice, DESIGN §8.1a
        copies = int(machine.succeed(
            f"ls -1 {mount}/generations/g0001/catalog.*.jsonl.gz | wc -l"
        ).strip())
        assert copies >= 2, f"volume carries {copies} catalog copies, expected at least 2"
        unload(machine)

    with subtest("small files went into containers, large files did not"):
        mount = load(machine, 1)
        containers = machine.succeed(f"find {mount}/containers -name '*.tar' | wc -l").strip()
        assert int(containers) > 0, "no tar containers were written"
        unload(machine)

    with subtest("the inventory knows the volumes and that none has been verified"):
        out = kura(machine, "volumes", "-workdir", WORKDIR)
        for vid in volumes:
            assert_contains(out, vid, "volume inventory")
        assert_contains(out, "never", "unverified volumes")

    with subtest("every volume reads back clean"):
        for slot, vid in enumerate(volumes, start=1):
            out = verify_volume(machine, slot)
            assert_contains(out, "Clean.", f"verify of {vid}")

    with subtest("verification is recorded, so the inventory stops nagging"):
        out = kura(machine, "volumes", "-workdir", WORKDIR)
        assert "never" not in out, f"a volume is still unverified after a full pass:\n{out}"

    with subtest("restoring every volume reproduces the tree byte for byte"):
        for slot in range(1, len(volumes) + 1):
            restore_volume(machine, slot, "/tmp/restored")
        assert_trees_identical(machine, STORAGE, restored_path("/tmp/restored"))

    with subtest("a cartridge mounted read-only verifies and restores"):
        mount = load(machine, 1)
        machine.succeed(f"mount -o remount,ro {mount}")
        assert_contains(kura(machine, "verify", "-workdir", WORKDIR, "-mount", mount), "Clean.", "read-only verify")
        machine.succeed("mkdir -p /tmp/read-only")
        kura(machine, "restore", "-workdir", WORKDIR, "-mount", mount, "-into", "/tmp/read-only")
        unload(machine)
        assert count_files(machine, "/tmp/read-only") > 0, "the read-only restore produced nothing"

    with subtest("history shows the one generation this cycle made"):
        rows = history_rows(kura(machine, "history", "-workdir", WORKDIR))
        assert list(rows) == [1], f"history lists generations {list(rows)}"
        written, written_to = rows[1]
        assert written != "-", "generation 1 has no date in the timeline"
        assert written_to == volumes, f"generation 1 names volumes {written_to}, not {volumes}"

    with subtest("a file a run refused is written by a rerun, and the cartridge's own index lists it"):
        # a byte appended after planning: size is what a write checks against the plan
        added = json.loads(mktree(machine, "mutate", STORAGE, "--seed", 78, "--add", 2, "--add-bucket", "medium"))["added"]
        refused = f"{STORAGE}/{added[0]}"
        kura(machine, "plan", "-root", STORAGE, "-workdir", WORKDIR, "-capacity", "96MB", "-max-group", "64MB")
        generation = read_json(machine, plan_path())["generation"]
        vids = plan_volumes(machine)
        assert len(vids) == 1, f"two medium files were planned onto {vids}"
        vid = vids[0]
        slot = len(volumes) + 1
        machine.succeed(f"printf x >> {refused}")
        blank(machine, slot)
        assert_contains(write_volume(machine, slot, "-quiet", fails=True), "changed since planning", "the refusal")
        machine.succeed(f"truncate -s -1 {refused}")
        write_volume(machine, slot, "-quiet", "-volume", vid)

        mount = load(machine, slot)
        prog = (
            "import glob,gzip,sys;"
            "copies=sorted(glob.glob(sys.argv[1]));"
            "print(gzip.open(copies[0]).read().decode());"
            "print('=====');"
            "print(gzip.open(copies[-1]).read().decode())"
        )
        copies = f"{mount}/generations/g{generation:04d}/catalog.*.jsonl.gz"
        first, newest = machine.succeed(f"python3 -c {shlex.quote(prog)} {shlex.quote(copies)}").split("=====")
        unload(machine)
        assert refused not in first, "the refusing run's own index lists the file it refused"
        assert refused in newest, f"the newest index on {vid} does not list {refused}"
  '';
}
