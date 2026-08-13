#!/usr/bin/env bash
# Benchmark: merge-mv vs rsync vs cp+rm
#
# Scenarios (each with N files spread over TOP top-level dirs):
#   1-noconflict     destination does not exist at all  (merge-mv fast path)
#   2-few-conflicts  2 of TOP top-level dirs already exist (empty) at the dst
#   3-all-conflicts  every top-level dir already exists (empty) at the dst,
#                    so every file is renamed individually (merge-mv worst case)
#
# Metrics per run:
#   - wall time
#   - syscall counts via strace -c (rename*, openat, getdents64, read, write,
#     copy_file_range, sendfile) when strace is available
#   - merge-mv performs ZERO data read/write by construction; rsync/cp show
#     their real data traffic as read/write syscalls
#
# Every measurement (timed and strace) runs against a freshly generated,
# identical tree so the tools are comparable.
#
# Usage:
#   ./bench.sh                 # N=100000, TOP=10
#   N=20000 TOP=5 ./bench.sh
#   MERGE_MV=/path/to/merge-mv ./bench.sh
set -euo pipefail

N=${N:-100000}
TOP=${TOP:-10}
MERGE_MV=${MERGE_MV:-./merge-mv}
WORK=$(mktemp -d /tmp/merge-mv-bench.XXXXXX)
STRACE=$(command -v strace || true)

[[ -x $MERGE_MV ]] || { echo "merge-mv binary not found at $MERGE_MV (set MERGE_MV=...)"; exit 1; }

cleanup() { rm -rf "$WORK"; }
trap cleanup EXIT

# gen_src DIR — create TOP dirs each holding N/TOP empty files (renames don't
# touch content; sizes are irrelevant to the syscall profile).
gen_src() {
	local dir=$1 per=$((N / TOP)) d
	mkdir -p "$dir"
	for d in $(seq 1 "$TOP"); do
		mkdir -p "$dir/dir$d"
		(cd "$dir/dir$d" && seq 1 "$per" | xargs -P "$(nproc)" -n 2000 touch)
	done
}

# gen_dst SCENARIO DIR NEEDEXIST — pre-populate destination per scenario.
# NEEDEXIST=1 forces an existing (possibly empty) dst dir, as cp requires it.
gen_dst() {
	local scenario=$1 dir=$2 needexist=$3 d
	case $scenario in
	1-noconflict)
		if [[ $needexist == 1 ]]; then mkdir -p "$dir"; fi
		;;
	2-few-conflicts)
		for d in 1 2; do mkdir -p "$dir/dir$d"; done
		;;
	3-all-conflicts)
		for d in $(seq 1 "$TOP"); do mkdir -p "$dir/dir$d"; done
		;;
	esac
}

fresh_trees() { # fresh_trees SCENARIO NEEDEXIST
	rm -rf "$WORK/src" "$WORK/dst"
	gen_src "$WORK/src"
	gen_dst "$1" "$WORK/dst" "$2"
}

# profile SCENARIO NEEDEXIST LABEL CMD...
profile() {
	local scenario=$1 needexist=$2 label=$3; shift 3
	local start end

	fresh_trees "$scenario" "$needexist"
	start=$(date +%s.%N)
	"$@" >/dev/null 2>&1 || true
	end=$(date +%s.%N)
	printf '  %-28s wall=%6.2fs\n' "$label" "$(awk -v a="$start" -v b="$end" 'BEGIN{print b-a}')"

	if [[ -n $STRACE ]]; then
		fresh_trees "$scenario" "$needexist"
		"$STRACE" -f -c \
		  -e trace=rename,renameat,renameat2,openat,read,write,copy_file_range,sendfile,getdents64,newfstatat,unlink,unlinkat \
		  -o "$WORK/.strace.$label" "$@" >/dev/null 2>&1 || true
		awk '/rename/ {r+=$4}
		     /\<read\>|\<write\>/ {rw+=$4}
		     /openat/ {o+=$4}
		     /getdents64/ {g+=$4}
		     END {printf "  %-28s rename*=%d read+write=%d openat=%d getdents64=%d\n", "", r, rw, o, g}' \
		  "$WORK/.strace.$label"
	fi
	rm -rf "$WORK/src" "$WORK/dst"
}

run_one() {
	local scenario=$1
	echo "== scenario $scenario (N=$N, TOP=$TOP) =="

	profile "$scenario" 0 merge-mv "$MERGE_MV" "$WORK/src" "$WORK/dst"

	if command -v rsync >/dev/null; then
		profile "$scenario" 1 rsync sh -c \
		  'rsync -a --remove-source-files "$1/" "$2/" && find "$1" -depth -type d -delete' \
		  _ "$WORK/src" "$WORK/dst"
	else
		echo "  (rsync not installed, skipped)"
	fi

	profile "$scenario" 1 cp+rm sh -c \
	  'cp -a "$1/." "$2/" && rm -rf "$1"' _ "$WORK/src" "$WORK/dst"
	echo
}

echo "workdir: $WORK (auto-cleaned)"
for s in 1-noconflict 2-few-conflicts 3-all-conflicts; do
	run_one "$s"
done

cat <<'EOF'
What to expect:
  * 1-noconflict: merge-mv finishes in milliseconds with ~1 rename and zero
    read/write; rsync/cp must read+write every byte of every file.
  * 2-few-conflicts: merge-mv walks only the 2 colliding top dirs; the other
    TOP-2 dirs move as whole-directory renames.
  * 3-all-conflicts: merge-mv degrades to one rename per file (still zero
    data I/O); rsync/cp still pay full read+write of all data.
  * strace's read/write columns for merge-mv count only Go runtime startup
    noise and the summary line — never file contents.
EOF
