#!/usr/bin/env python3
"""Deterministic source trees for the e2e suite, shaped like the real archive (CLAUDE.md)."""

import argparse
import hashlib
import json
import os
import random
import sys
import tarfile

# tiny and small are tarred, medium and large are not; small's top 48 KiB too, the threshold being 10^6 B
BUCKETS = {
    "tiny": (1, 1023),
    "small": (1024, 1048575),
    "medium": (1048576, 8 * 1024 * 1024),
    "large": (32 * 1024 * 1024, 64 * 1024 * 1024),  # forces splits and volume turnover
}

CHUNK = 1 << 20  # part of every seed's bytes: changing it changes them

# picked by index rather than drawn from the generator, so every seed's bytes stay what they were
MODES = (0o644, 0o600, 0o640, 0o755, 0o444)
EPOCH = 1_500_000_000
STEP = 86_399  # a day less a second, so the date and the time of day both vary


def parse_spec(spec):
    out = {}
    for part in spec.split(","):
        part = part.strip()
        if not part:
            continue
        name, _, count = part.partition("=")
        if name not in BUCKETS:
            sys.exit(f"mktree: unknown bucket {name!r}; have {', '.join(BUCKETS)}")
        out[name] = int(count)
    return out


def write_file(path, size, rng):
    with open(path, "wb") as f:
        left = size
        while left:
            n = min(left, CHUNK)
            f.write(rng.randbytes(n))
            left -= n


def layout(index):
    return os.path.join(f"d{index // 64:03d}", f"s{index // 8 % 8:02d}")


def cmd_gen(args):
    rng = random.Random(args.seed)
    spec = parse_spec(args.spec)

    os.makedirs(args.root, exist_ok=True)
    total = 0
    index = 0

    for bucket in sorted(spec):
        lo, hi = BUCKETS[bucket]
        for i in range(spec[bucket]):
            size = rng.randint(lo, hi)
            path = os.path.join(args.root, layout(index), f"{bucket}-{i:05d}.bin")
            os.makedirs(os.path.dirname(path), exist_ok=True)
            write_file(path, size, rng)
            os.chmod(path, MODES[index % len(MODES)])
            os.utime(path, (EPOCH + index * STEP, EPOCH + index * STEP))
            total += size
            index += 1

    print(f"files={index} bytes={total}")


def cmd_mutate(args):
    root = args.root
    rng = random.Random(args.seed)

    existing = []
    for dirpath, _, names in os.walk(root):
        for n in sorted(names):
            existing.append(os.path.join(dirpath, n))
    existing.sort()

    if not existing and (args.modify or args.delete):
        sys.exit("mktree: nothing to mutate")

    picked = rng.sample(existing, min(args.modify + args.delete, len(existing)))
    modified, deleted, added = [], [], []

    for path in picked[: args.modify]:
        st = os.stat(path)
        write_file(path, st.st_size, rng)  # same size: a check on size alone misses it
        if args.preserve_mtime:
            os.utime(path, ns=(st.st_atime_ns, st.st_mtime_ns))  # leaves ctime the only signal (DESIGN §6)
        modified.append(os.path.relpath(path, root))

    for path in picked[args.modify : args.modify + args.delete]:
        os.remove(path)
        deleted.append(os.path.relpath(path, root))

    for i in range(args.add):
        lo, hi = BUCKETS[args.add_bucket]
        rel = os.path.join("added", f"{args.seed}-{i:04d}.bin")
        path = os.path.join(root, rel)
        os.makedirs(os.path.dirname(path), exist_ok=True)
        write_file(path, rng.randint(lo, hi), rng)
        added.append(rel)

    print(json.dumps({"modified": modified, "deleted": deleted, "added": added}, sort_keys=True))


def cmd_manifest(args):
    out = []
    for dirpath, _, names in os.walk(args.root):
        for n in sorted(names):
            path = os.path.join(dirpath, n)
            h = hashlib.sha256()
            with open(path, "rb") as f:
                while True:
                    buf = f.read(CHUNK)
                    if not buf:
                        break
                    h.update(buf)
            st = os.stat(path)
            out.append(
                {
                    "path": os.path.relpath(path, args.root),
                    "size": st.st_size,
                    "sha256": h.hexdigest(),
                    "mode": oct(st.st_mode & 0o7777),
                    "mtime": st.st_mtime_ns // 10**9,  # kura records whole seconds (DESIGN §6)
                }
            )
    out.sort(key=lambda e: e["path"])
    json.dump(out, sys.stdout, indent=1, sort_keys=True)
    sys.stdout.write("\n")


def cmd_corrupt_member(args):
    """Flip a byte in the biggest member's data, never in a header or padding, and print its name."""
    with tarfile.open(args.path) as tf:
        members = [m for m in tf.getmembers() if m.isfile() and m.size > 16]
        if not members:
            sys.exit(f"mktree: {args.path} has no member big enough to damage")
        target = max(members, key=lambda m: m.size)
        offset = target.offset_data + target.size // 2

    with open(args.path, "r+b") as f:
        f.seek(offset)
        b = f.read(1)
        f.seek(offset)
        f.write(bytes([b[0] ^ 0xFF]))

    print(target.name)


def main():
    ap = argparse.ArgumentParser(description=__doc__)
    sub = ap.add_subparsers(dest="cmd", required=True)

    g = sub.add_parser("gen", help="create a tree")
    g.add_argument("root")
    g.add_argument("--seed", type=int, default=1)
    g.add_argument("--spec", default="tiny=120,small=60,medium=6,large=1")
    g.set_defaults(func=cmd_gen)

    m = sub.add_parser("mutate", help="change a tree between cycles")
    m.add_argument("root")
    m.add_argument("--seed", type=int, default=2)
    m.add_argument("--modify", type=int, default=0)
    m.add_argument("--delete", type=int, default=0)
    m.add_argument("--add", type=int, default=0)
    m.add_argument("--add-bucket", default="small", choices=sorted(BUCKETS))
    m.add_argument(
        "--preserve-mtime",
        action="store_true",
        help="rewrite content but restore mtime, leaving ctime as the only signal",
    )
    m.set_defaults(func=cmd_mutate)

    n = sub.add_parser("manifest", help="digest a tree")
    n.add_argument("root")
    n.set_defaults(func=cmd_manifest)

    cm = sub.add_parser("corrupt-member", help="flip a byte inside one tar member")
    cm.add_argument("path")
    cm.set_defaults(func=cmd_corrupt_member)

    args = ap.parse_args()
    args.func(args)


if __name__ == "__main__":
    main()
