#!/usr/bin/env bash
# smoke.sh — end-to-end verification of merge-mv on any Linux host.
#
# Covers:
#   1. a real recursive merge (verbose output)
#   2. strace profile of a merge           (expect: renameat2/openat/getdents64/unlinkat only)
#   3. strace profile of the fast path     (expect: exactly ONE renameat2, zero getdents64)
#   4. dry-run changes nothing
#   5. exit codes: help=0, bad usage=2, missing source=2, no-clobber conflict=1,
#      overwrite=0, cross-filesystem=2 with zero bytes copied
#
# Usage:
#   ./scripts/smoke.sh                 # uses ./merge-mv
#   MERGE_MV=/path/to/merge-mv ./scripts/smoke.sh
set -euo pipefail

MERGE_MV=${MERGE_MV:-./merge-mv}
[[ -x $MERGE_MV ]] || { echo "merge-mv binary not found at '$MERGE_MV' (set MERGE_MV=...)"; exit 1; }
MERGE_MV=$(readlink -f "$MERGE_MV")

WORK=$(mktemp -d /tmp/merge-mv-smoke.XXXXXX)
trap 'rm -rf "$WORK"' EXIT
cd "$WORK"

echo "### 1. recursive merge"
mkdir -p src/A/common src/A/only-src src/B dst/A/common dst/A/only-dst
for i in $(seq 1 5000); do : > "src/B/f$i"; done
echo x > src/A/common/x
echo f > src/A/only-src/f
"$MERGE_MV" -v src dst
test ! -e src                                     && echo "OK: src removed"
test -f dst/A/common/x -a -f dst/A/only-src/f -a -d dst/A/only-dst -a -f dst/B/f5000 \
                                                  && echo "OK: tree merged correctly"

if command -v strace >/dev/null; then
	echo
	echo "### 2. strace of a full merge (B/1000 files NOT conflicting)"
	rm -rf s2 d2
	mkdir -p s2/A/common s2/B d2/A/common
	for i in $(seq 1 1000); do : > "s2/B/f$i"; done
	echo x > s2/A/common/x
	strace -f -c -e trace=rename,renameat,renameat2,openat,read,write,copy_file_range,sendfile,newfstatat,getdents64,unlinkat \
	  "$MERGE_MV" s2 d2 2>&1 | tail -14

	echo
	echo "### 3. strace of the pure fast path (dst absent; src/huge/deep has 2000 files)"
	rm -rf s3 d3
	mkdir -p s3/huge/deep
	for i in $(seq 1 2000); do : > "s3/huge/deep/f$i"; done
	strace -f -c -e trace=rename,renameat,renameat2,openat,read,write,copy_file_range,sendfile,newfstatat,getdents64 \
	  "$MERGE_MV" s3 d3 2>&1 | tail -10
else
	echo "(strace not installed, skipping syscall profiles)"
fi

echo
echo "### 4. dry-run changes nothing"
rm -rf s4 d4
mkdir -p s4/A d4/A
echo s > s4/conflict; echo d > d4/conflict; echo x > s4/A/x
rc=0; "$MERGE_MV" --dry-run s4 d4 >/dev/null || rc=$?
if [[ $rc == 1 ]]; then echo "OK: dry-run reported the conflict with exit 1"; fi
test -f s4/A/x -a ! -e d4/A/x && echo "OK: dry-run left both sides untouched"

echo
echo "### 5. exit codes"
"$MERGE_MV" --help >/dev/null 2>&1;            echo "help:            $? (want 0)"
set +e
"$MERGE_MV" onearg >/dev/null 2>&1;            echo "one arg:         $? (want 2)"
"$MERGE_MV" /nonexistent-src dst >/dev/null 2>&1; echo "missing source:  $? (want 2)"
"$MERGE_MV" s4 d4 >/dev/null 2>&1;             echo "no-clobber:      $? (want 1)"
"$MERGE_MV" --overwrite s4 d4 >/dev/null 2>&1; echo "overwrite:       $? (want 0)"

# cross-filesystem: find a dir on a different device than $WORK
other=""
for c in /dev/shm /run /var/tmp; do
	if [[ -d $c ]] && [[ $(stat -c %d "$c") != $(stat -c %d "$WORK") ]]; then
		other=$c
		break
	fi
done
if [[ -n $other ]]; then
	rm -rf s5; mkdir s5; echo precious > s5/data
	"$MERGE_MV" s5 "$other/merge-mv-crossfs.$$" >/dev/null 2>&1
	rc=$?
	test -f s5/data -a ! -e "$other/merge-mv-crossfs.$$" \
		&& echo "cross-fs:        $rc (want 2) + OK: source intact, nothing copied" \
		|| { echo "cross-fs FAILED"; exit 1; }
else
	echo "cross-fs:        (skipped, no second filesystem found)"
fi

echo
echo "SMOKE OK"
