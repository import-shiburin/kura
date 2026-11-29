{
  writeShellApplication,
  coreutils,
  gawk,
  go,
  jq,
}:

writeShellApplication {
  name = "covcheck";
  runtimeInputs = [
    coreutils
    gawk
    go
    jq
  ];
  text = ''
    usage() {
      cat >&2 <<'EOF'
    usage: covcheck merge OUTDIR COUNTERDIR...
           covcheck report PROFILE
           covcheck uncovered PROFILE [N]
           covcheck gate|ratchet PROFILE [FLOORS]
    EOF
      exit 1
    }

    tally() {
      awk 'NR > 1 {
          p = $1; sub(/\/[^\/]*$/, "", p)
          t[p] += $2; T += $2
          if ($3 > 0) { c[p] += $2; C += $2 }
        }
        END {
          if (!T) { print "covcheck: no coverage blocks in " ARGV[1] > "/dev/stderr"; exit 1 }
          PROCINFO["sorted_in"] = "@ind_str_asc"
          for (p in t) print p, c[p] + 0, t[p]
          print "total", C + 0, T
        }' "$1"
    }

    report() {
      tally "$1" | awk '
        { n[NR] = $1; c[NR] = $2; t[NR] = $3; if (length($1) > w) w = length($1) }
        END { for (i = 1; i <= NR; i++) printf "%-*s  %5d/%-5d %7.2f%%\n", w, n[i], c[i], t[i], 100 * c[i] / t[i] }'
    }

    uncovered() {
      awk 'NR > 1 && $3 == 0 { split($1, f, ":"); split(f[2], p, /[.,]/); print $2, f[1], p[1], p[2] }' "$1" |
        LC_ALL=C sort -k1,1nr -k2,2 -k3,3n -k4,4n |
        awk -v n="$2" '!n || NR <= n { printf "%4d  %s:%d:%d\n", $1, $2, $3, $4 }'
    }

    gate() {
      local fails
      fails=$(tally "$1" | jq -nrR --slurpfile floors "$2" '
        (reduce (inputs | split(" ")) as [$k, $c, $t] ({}; .[$k] = 100 * ($c | tonumber) / ($t | tonumber))) as $got
        | $floors[0] | .packages + {total} | to_entries[]
        | select(($got[.key] // -1) < .value - 1e-9)
        | "coverage: \(.key) is \(if $got[.key] then "\($got[.key] * 100 | round / 100)%" else "absent from the profile" end), floor is \(.value)%"')
      [ -z "$fails" ] || { echo "$fails" >&2; exit 1; }
    }

    ratchet() {
      tally "$1" | jq -nR --slurpfile floors "$2" '
        reduce (inputs | split(" ")) as [$k, $c, $t] ($floors[0];
          (($c | tonumber) * 1000 / ($t | tonumber) + 1e-9 | floor / 10) as $v
          | if $k == "total" then .total = ([.total, $v] | max)
            else .packages[$k] = ([.packages[$k] // 0, $v] | max) end)' >"$2.new"
      mv "$2.new" "$2"
    }

    merge() {
      local out=$1
      shift
      mkdir -p "$out"
      go tool covdata textfmt -i="$(IFS=,; echo "$*")" -o="$out/merged.profile"
      go tool cover -html="$out/merged.profile" -o="$out/coverage.html"
      uncovered "$out/merged.profile" 0 >"$out/uncovered.txt"
      report "$out/merged.profile" | tee "$out/report.txt"
    }

    unset GOROOT # an exported one pairs this go with another toolchain's compiler
    [ $# -ge 2 ] || usage
    cmd=$1
    shift
    case $cmd in
    merge) [ $# -ge 2 ] || usage; merge "$@" ;;
    report) report "$1" ;;
    uncovered) uncovered "$1" "''${2:-0}" ;;
    gate | ratchet) "$cmd" "$1" "''${2:-.covcheck.json}" ;;
    *) usage ;;
    esac
  '';
}
