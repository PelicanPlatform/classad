#!/usr/bin/env bash
# Run one shard of the db module's tests, under the race detector.
#
# This is collections/shard-test.sh adapted to db: the same packing, the same table format, the same
# three alarms. Read that script's header for the reasoning behind each piece; what follows is only
# what is different here.
#
# WHY SHARD AT ALL: the module is four packages, but `db` itself is all of the cost -- capi has no tests
# and replicate and scriptagg take about a second each -- so there is one test binary that matters and
# `go test -p` has nothing to overlap. Unlike collections, almost nothing in it calls t.Parallel()
# (six of its test files), so one runner's cores do not help either: the suite runs a test at a time.
# Sharding by test name is the only way to put more than one core on it.
#
# WHY THE TABLE READS AS SECONDS: collections' table records a parallel test's wall time, which includes
# everything that overlapped it, so a shard there runs at about 0.59x of what it carries. Here tests run
# one at a time, and the recorded durations add up to the package's elapsed time (859.8s of tests in an
# 895.4s package run when the table was seeded). So a shard's estimate is a real prediction -- of how
# long it takes on a host as fast as the one that recorded the table. The seed came from a local run on
# an Apple-silicon laptop; GitHub's hosts ran the same suite at 0.8-0.9x of that on a fast one and 1.6-1.7x
# on a slow one (the whole package took 725-1460s on main over the two weeks before this script).
#
# REFRESHING THE TABLE: each shard prints every test's duration on a "shard-duration:" line (in a
# collapsed log group). From a green run of the workflow, with all shards on the same commit:
#   gh run view <run-id> --repo PelicanPlatform/classad --log \
#     | grep '^db shard' | sed -n 's/.*shard-duration: //p' | LC_ALL=C sort -k2,2 > shard-durations.txt
# The grep keeps the collections shards' lines out: the two suites print the same marker. Refresh it
# when a shard warns that too many tests are unrecorded, or that it ran over budget. A shard that FAILED
# contributes only the tests that finished, so refresh from a run where every shard is green.
#
# Usage: SHARD=<0-based index> SHARDS=<count> ./shard-test.sh [extra go test flags...]
#        SHARD_LIST_ONLY=1 ... prints the partition and exits without running anything.
#        SHARD_TIMEOUT, SHARD_WEIGHT_BUDGET, SHARD_BUDGET, SHARD_STALE_PCT override the four settings
#        below; the defaults are what CI uses.
#
# Bash 3.2 compatible (macOS ships 3.2): no mapfile, no associative arrays.
set -euo pipefail

SHARD="${SHARD:?SHARD (0-based shard index) must be set}"
SHARDS="${SHARDS:?SHARDS (total shard count) must be set}"

if [ "$SHARD" -lt 0 ] || [ "$SHARD" -ge "$SHARDS" ]; then
	echo "SHARD=$SHARD is out of range for SHARDS=$SHARDS" >&2
	exit 2
fi

here=$(cd "$(dirname "$0")" && pwd)
DURATIONS="$here/shard-durations.txt"
# Deadlock detection for the test binary, not a budget: what turns a wedged test into a goroutine dump.
# It must clear the SLOWEST runner the pool can hand us -- see the note where it is passed to go test.
SHARD_TIMEOUT="${SHARD_TIMEOUT:-25m}"

# GROWTH ALARM, in recorded seconds per shard. Does not move with runner speed: it is how much of the
# suite each shard has been given, so it says "add shards" on a green run instead of waiting to fail one.
# 400s is where a shard stops having the headroom it was sized for: at the 1.7x of the slowest hosts seen
# so far, plus ~2 minutes of building, it is ~13 minutes, half the timeout. Four shards carry ~218s each
# today, so the suite can nearly double again before this fires -- which it did in the four weeks before
# this script existed.
SHARD_WEIGHT_BUDGET="${SHARD_WEIGHT_BUDGET:-400}"

# NEAR-MISS ALARM, in real elapsed seconds: a run that got this close to SHARD_TIMEOUT still passed, but
# only just, and the next one may not. 70% of the timeout.
SHARD_BUDGET="${SHARD_BUDGET:-1050}"

# Warn when this percentage of the listed tests has no recorded duration: past it the packing is guesswork.
SHARD_STALE_PCT="${SHARD_STALE_PCT:-5}"

# warn prints a GitHub Actions warning annotation (shown on the run summary) or, locally, a plain line.
warn() {
	if [ -n "${GITHUB_ACTIONS:-}" ]; then
		echo "::warning title=db shard $SHARD/$SHARDS::$*"
	else
		echo "WARNING: $*" >&2
	fi
}

# Every test/fuzz/example in the module, deduplicated across packages and in a stable order, so all shards
# compute the same partition. A name in two packages lands in one shard and runs in both -- -run applies
# the same regex to every package -- which keeps the partition total.
listed=$(go test -list '.*' ./... 2>/dev/null | grep -E '^(Test|Fuzz|Example)' | LC_ALL=C sort -u)
if [ -z "$listed" ]; then
	echo "no tests listed: the module did not build, or -list found nothing" >&2
	exit 1
fi
listed_total=$(printf '%s\n' "$listed" | wc -l | tr -d ' ')

if [ ! -f "$DURATIONS" ]; then
	warn "$DURATIONS is missing: every test costs the same, so the shards are balanced by count only"
	DURATIONS=/dev/null
fi

# Mean of the recorded costs: what an unrecorded test is charged (collections/shard-test.sh explains why
# the mean and not a small constant). Falls back to 1 when the table is missing or empty, which makes
# every test cost the same and so balances by count.
DEFAULT_COST=$(awk '
	!/^#/ && NF >= 2 { s += $1; n++ }
	END { printf "%.2f", (n > 0 ? s / n : 1) }
' "$DURATIONS")

# Floor on any test's cost, half the table's one-decimal resolution, so tests recorded at 0.0s still
# accumulate and are spread by count rather than all handed to whichever shard looks lightest.
MIN_COST=0.05

# "cost name" for every listed test, slowest first, ties broken by name so every shard sorts the same.
costed=$(printf '%s\n' "$listed" | awk -v table="$DURATIONS" -v def="$DEFAULT_COST" -v floor="$MIN_COST" '
	BEGIN { while ((getline line < table) > 0) if (line !~ /^#/ && split(line, f, " ") >= 2) cost[f[2]] = f[1] }
	{
		c = ($1 in cost) ? cost[$1] : def
		print (c < floor ? floor : c), $1
	}
' | LC_ALL=C sort -k1,1nr -k2,2)
unrecorded=$(printf '%s\n' "$listed" | awk -v table="$DURATIONS" '
	BEGIN { while ((getline line < table) > 0) if (line !~ /^#/ && split(line, f, " ") >= 2) known[f[2]] = 1 }
	!($1 in known) { n++ }
	END { print n + 0 }
')

# Longest-processing-time packing: each test goes to the currently lightest shard (lowest index on a
# tie). Every shard runs the same computation on the same input, so they agree on the partition.
# Output: "shard cost name", one line per test.
assigned=$(printf '%s\n' "$costed" | awk -v n="$SHARDS" '
	BEGIN { for (i = 0; i < n; i++) load[i] = 0 }
	{
		best = 0
		for (i = 1; i < n; i++) if (load[i] < load[best]) best = i
		load[best] += $1
		print best, $1, $2
	}
')

# Verify rather than assume: every listed test assigned exactly once, to a shard that exists. A test
# landing in no shard would silently stop running while CI stayed green.
assigned_names=$(printf '%s\n' "$assigned" | awk -v n="$SHARDS" '$1 >= 0 && $1 < n { print $3 }' | LC_ALL=C sort)
if [ "$assigned_names" != "$listed" ]; then
	echo "shard partition does not match the test list ($listed_total listed, $(printf '%s\n' "$assigned" | wc -l | tr -d ' ') assigned): refusing to run a partition that may drop or duplicate tests" >&2
	exit 1
fi

mine=$(printf '%s\n' "$assigned" | awk -v s="$SHARD" '$1 == s { print $3 }')
count=$(printf '%s\n' "$mine" | grep -c . || true)
if [ "$count" -eq 0 ]; then
	echo "shard $SHARD/$SHARDS is empty: more shards than tests?" >&2
	exit 1
fi
# Per-shard "count/estimated seconds", e.g. "212/598s 213/601s ...".
summary=$(printf '%s\n' "$assigned" | awk -v n="$SHARDS" '
	{ c[$1]++; l[$1] += $2 }
	END { for (i = 0; i < n; i++) printf "%d/%.0fs ", c[i], l[i] }
')
estimate=$(printf '%s\n' "$assigned" | awk -v s="$SHARD" '$1 == s { l += $2 } END { printf "%.0f", l }')
heaviest=$(printf '%s\n' "$assigned" | awk -v n="$SHARDS" '
	{ l[$1] += $2 }
	END { m = 0; for (i = 0; i < n; i++) if (l[i] > m) m = l[i]; printf "%.0f", m }
')

echo "shard $SHARD/$SHARDS: $count of $listed_total tests, ~${estimate}s recorded (tests/estimate per shard: $summary)"
if [ "$heaviest" -gt "$SHARD_WEIGHT_BUDGET" ]; then
	want=$(awk -v h="$heaviest" -v n="$SHARDS" -v b="$SHARD_WEIGHT_BUDGET" 'BEGIN { printf "%d", int(h * n / b) + 1 }')
	warn "each shard carries ${heaviest}s of recorded test time, over the ${SHARD_WEIGHT_BUDGET}s per-shard budget: the suite needs about $want shards, there are $SHARDS. Add indices to the db matrix in .github/workflows/test.yml"
fi
if [ "$unrecorded" -gt 0 ]; then
	stale_pct=$(awk -v u="$unrecorded" -v t="$listed_total" 'BEGIN { printf "%.0f", 100 * u / t }')
	echo "$unrecorded of $listed_total tests ($stale_pct%) have no recorded duration and count as ${DEFAULT_COST}s each"
	if [ "$stale_pct" -ge "$SHARD_STALE_PCT" ]; then
		warn "$unrecorded of $listed_total tests ($stale_pct%, threshold $SHARD_STALE_PCT%) have no recorded duration: refresh db/shard-durations.txt from a run where every shard is green (see shard-test.sh)"
	fi
fi
if [ -n "${SHARD_LIST_ONLY:-}" ]; then
	printf '%s\n' "$mine"
	exit 0
fi

# ^(A|B|C)$ so a shard's names cannot prefix-match a test assigned to another shard.
re="^($(printf '%s\n' "$mine" | paste -sd '|' -))\$"

log="${TMPDIR:-/tmp}/shard-test.$SHARD.$$.log"
trap 'rm -f "$log"' EXIT

start=$SECONDS
# -v for the per-test durations. The verbose log goes to a file: on success only the package summary
# lines are printed, on failure the whole log is, so a failure reads exactly as it would locally.
# -p 4 for the module's four packages, though only `db` costs anything.
#
# -timeout is deadlock detection, sized against the slowest host rather than the typical one: GitHub's
# hosts differ by about 2x on this suite (the unsharded package took 725s on one push to main and 1459s
# on another the same day), and the unsharded job ran into exactly this 25m on #757's slow host. A shard
# carrying ~218s of the table runs about 3-4 minutes on a fast host and about 8 minutes, build included,
# on the slowest seen -- a third of this timeout, so it takes a 3x bad day to reach it.
set +e
go test -race -count=1 -timeout "$SHARD_TIMEOUT" -p 4 -v -run "$re" "$@" ./... >"$log" 2>&1
rc=$?
set -e
elapsed=$((SECONDS - start))

if [ "$rc" -eq 0 ]; then
	grep -E '^(ok|FAIL|\?)[[:space:]]' "$log" || true
else
	cat "$log"
fi

# Per-test durations of top-level tests, summed when a name runs in more than one package.
durations=$(sed -n 's/^--- [A-Z]*: \([^ ]*\) (\([0-9.]*\)s)$/\2 \1/p' "$log" | awk '
	{ d[$2] += $1 }
	END { for (t in d) printf "%.1f %s\n", d[t], t }
' | LC_ALL=C sort -k1,1nr -k2,2)

echo "slowest tests in shard $SHARD/$SHARDS (seconds, under -race):"
printf '%s\n' "$durations" | sed -n '1,25s/^/  /p'
echo "::group::shard $SHARD/$SHARDS per-test durations (for shard-durations.txt)"
printf '%s\n' "$durations" | sed 's/^/shard-duration: /'
echo "::endgroup::"

echo "shard $SHARD/$SHARDS finished in ${elapsed}s (estimated ${estimate}s)"
if [ "$rc" -eq 0 ] && [ "$elapsed" -gt "$SHARD_BUDGET" ]; then
	warn "took ${elapsed}s against a ${SHARD_TIMEOUT} timeout, past the ${SHARD_BUDGET}s near-miss mark: this run passed with little to spare. Add indices to the db matrix in .github/workflows/test.yml (see shard-test.sh)"
fi
exit "$rc"
