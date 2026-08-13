//go:build linux

package merge_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/NyaMisty/smart-file-move/internal/merge"
)

// ---------- helpers ----------

func lstat(t *testing.T, path string) unix.Stat_t {
	t.Helper()
	var s unix.Stat_t
	if err := unix.Lstat(path, &s); err != nil {
		t.Fatalf("lstat %s: %v", path, err)
	}
	return s
}

func mkdir(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
}

func writeFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

func mustNotExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("%s should not exist (err=%v)", path, err)
	}
}

func mustMove(t *testing.T, m *merge.Merger, src, dst string) {
	t.Helper()
	if err := m.Move(context.Background(), src, dst); err != nil {
		t.Fatalf("Move(%s, %s): %v", src, dst, err)
	}
}

func quiet() merge.Options { return merge.Options{} }

// ---------- 1. fast path ----------

// DST does not exist: the whole tree must move with exactly one rename,
// zero directory opens, zero fstatat — no traversal at all.
func TestFastPathSingleRename(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	big := filepath.Join(src, "big", "nested")
	mkdir(t, big)
	for i := 0; i < 200; i++ {
		writeFile(t, filepath.Join(big, fmt.Sprintf("f%03d", i)), "x")
	}
	srcIno := lstat(t, src).Ino
	fileIno := lstat(t, filepath.Join(big, "f000")).Ino

	m := merge.New(quiet())
	mustMove(t, m, src, filepath.Join(root, "dst"))
	st := m.Stats()

	if st.Renames != 1 || st.Opens != 0 || st.Fstatats != 0 || st.MergedDirs != 0 {
		t.Fatalf("fast path must be exactly 1 rename and no traversal, got %+v", st)
	}
	if st.Moved != 1 || st.Errors != 0 || st.Conflicts != 0 {
		t.Fatalf("unexpected stats: %+v", st)
	}
	if got := lstat(t, filepath.Join(root, "dst")).Ino; got != srcIno {
		t.Fatalf("inode changed: %d -> %d", srcIno, got)
	}
	if got := lstat(t, filepath.Join(root, "dst", "big", "nested", "f000")).Ino; got != fileIno {
		t.Fatalf("file inode changed: %d -> %d", fileIno, got)
	}
	mustNotExist(t, src)
	if readFile(t, filepath.Join(root, "dst", "big", "nested", "f199")) != "x" {
		t.Fatal("content changed")
	}
}

// ---------- 2. directory merge ----------

// Conflicting directories merge recursively; the destination directory
// keeps its inode; non-conflicting subtrees move as a single rename.
func TestDirectoryMerge(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")

	mkdir(t, filepath.Join(src, "A", "common"))
	mkdir(t, filepath.Join(src, "A", "only-src"))
	writeFile(t, filepath.Join(src, "A", "common", "x"), "x")
	writeFile(t, filepath.Join(src, "A", "only-src", "f"), "f")
	writeFile(t, filepath.Join(src, "B-file"), "b")

	mkdir(t, filepath.Join(dst, "A", "common"))
	mkdir(t, filepath.Join(dst, "A", "only-dst"))

	dstAIno := lstat(t, filepath.Join(dst, "A")).Ino
	dstCommonIno := lstat(t, filepath.Join(dst, "A", "common")).Ino
	onlySrcIno := lstat(t, filepath.Join(src, "A", "only-src")).Ino
	xIno := lstat(t, filepath.Join(src, "A", "common", "x")).Ino

	m := merge.New(quiet())
	mustMove(t, m, src, dst)
	st := m.Stats()

	for _, p := range []string{
		"A/common/x", "A/only-src/f", "A/only-dst", "B-file",
	} {
		if _, err := os.Lstat(filepath.Join(dst, p)); err != nil {
			t.Fatalf("missing %s in dst: %v", p, err)
		}
	}
	if got := lstat(t, filepath.Join(dst, "A")).Ino; got != dstAIno {
		t.Fatalf("dst/A inode changed: %d -> %d", dstAIno, got)
	}
	if got := lstat(t, filepath.Join(dst, "A", "common")).Ino; got != dstCommonIno {
		t.Fatalf("dst/A/common inode changed: %d -> %d", dstCommonIno, got)
	}
	if got := lstat(t, filepath.Join(dst, "A", "only-src")).Ino; got != onlySrcIno {
		t.Fatalf("only-src subtree inode changed: %d -> %d", onlySrcIno, got)
	}
	if got := lstat(t, filepath.Join(dst, "A", "common", "x")).Ino; got != xIno {
		t.Fatalf("x inode changed: %d -> %d", xIno, got)
	}
	mustNotExist(t, src)

	// Merged: src, A, common = 3 dirs entered; rmdir of all 3.
	// Moved: B-file, only-src, x = 3 entries via rename.
	if st.MergedDirs != 3 || st.Rmdirs != 3 || st.Moved != 3 {
		t.Fatalf("unexpected stats: %+v", st)
	}
	if st.Errors != 0 || st.Conflicts != 0 {
		t.Fatalf("unexpected stats: %+v", st)
	}
}

// A subtree present on both sides but conflicting only at the top is
// still renamed as a whole once moved into a fresh slot.
func TestOnlyConflictingBranchesAreTraversed(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	mkdir(t, filepath.Join(src, "hit", "deep", "deeper"))
	mkdir(t, filepath.Join(src, "miss", "deep", "deeper"))
	for i := 0; i < 50; i++ {
		writeFile(t, filepath.Join(src, "hit", "deep", "deeper", fmt.Sprintf("h%d", i)), "h")
		writeFile(t, filepath.Join(src, "miss", "deep", "deeper", fmt.Sprintf("m%d", i)), "m")
	}
	mkdir(t, filepath.Join(dst, "hit")) // only "hit" collides; "miss" must move untouched

	m := merge.New(quiet())
	mustMove(t, m, src, dst)
	st := m.Stats()

	// "miss" subtree: 1 successful rename, never opened. "hit": entered,
	// its 1 child dir "deep" moved whole. 2 successful moves (Moved) plus
	// 2 RENAME_NOREPLACE probes that answered EEXIST (top + hit) = 4 calls.
	if st.Moved != 2 || st.Renames != 4 {
		t.Fatalf("expected 2 moved entries / 4 rename calls, got %+v", st)
	}
	// opened dirs: root pair + "hit" pair = 4 opens, never "miss"/"deep".
	if st.Opens != 4 {
		t.Fatalf("expected 4 opens, got %+v", st)
	}
	for i := 0; i < 50; i++ {
		if readFile(t, filepath.Join(dst, "miss", "deep", "deeper", fmt.Sprintf("m%d", i))) != "m" {
			t.Fatal("miss subtree corrupted")
		}
		if readFile(t, filepath.Join(dst, "hit", "deep", "deeper", fmt.Sprintf("h%d", i))) != "h" {
			t.Fatal("hit subtree corrupted")
		}
	}
	mustNotExist(t, src)
}

// ---------- 3. xattr / 4. ACL ----------

func setXattrOrSkip(t *testing.T, path, name, val string) {
	t.Helper()
	if err := unix.Setxattr(path, name, []byte(val), 0); err != nil {
		t.Skipf("setxattr %s on %s unsupported here: %v", name, path, err)
	}
}

func TestXattrPreserved(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	mkdir(t, src)
	f := filepath.Join(src, "f")
	writeFile(t, f, "data")
	setXattrOrSkip(t, f, "user.merge.test", "hello")
	ino := lstat(t, f).Ino

	m := merge.New(quiet())
	mustMove(t, m, src, filepath.Join(root, "dst"))

	dst := filepath.Join(root, "dst", "f")
	buf := make([]byte, 64)
	n, err := unix.Getxattr(dst, "user.merge.test", buf)
	if err != nil {
		t.Fatalf("getxattr after move: %v", err)
	}
	if string(buf[:n]) != "hello" {
		t.Fatalf("xattr lost: got %q", buf[:n])
	}
	if lstat(t, dst).Ino != ino {
		t.Fatal("inode changed")
	}
}

func TestACLPreserved(t *testing.T) {
	if _, err := exec.LookPath("setfacl"); err != nil {
		t.Skip("setfacl not installed")
	}
	root := t.TempDir()
	src := filepath.Join(root, "src")
	mkdir(t, src)
	f := filepath.Join(src, "f")
	writeFile(t, f, "data")
	// Add a named-group entry so the ACL is non-trivial.
	if out, err := exec.Command("setfacl", "-m", "g:0:r--", f).CombinedOutput(); err != nil {
		t.Skipf("setfacl unsupported here: %v (%s)", err, out)
	}
	before, err := exec.Command("getfacl", "-c", f).Output()
	if err != nil {
		t.Skipf("getfacl: %v", err)
	}
	ino := lstat(t, f).Ino

	m := merge.New(quiet())
	mustMove(t, m, src, filepath.Join(root, "dst"))

	dst := filepath.Join(root, "dst", "f")
	after, err := exec.Command("getfacl", "-c", dst).Output()
	if err != nil {
		t.Fatalf("getfacl after move: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("ACL changed:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	if lstat(t, dst).Ino != ino {
		t.Fatal("inode changed")
	}
}

// ---------- 5. destination directory metadata ----------

// When two directories merge, the destination keeps its inode and its
// xattrs; the source directory's metadata is not transferred.
func TestDstDirKeepsInodeAndXattrs(t *testing.T) {
	root := t.TempDir()
	srcA := filepath.Join(root, "src", "A")
	dstA := filepath.Join(root, "dst", "A")
	mkdir(t, srcA)
	mkdir(t, dstA)
	writeFile(t, filepath.Join(srcA, "new-file"), "n")
	setXattrOrSkip(t, srcA, "user.source", "1")
	setXattrOrSkip(t, dstA, "user.dest", "1")
	dstIno := lstat(t, dstA).Ino

	m := merge.New(quiet())
	mustMove(t, m, filepath.Join(root, "src"), filepath.Join(root, "dst"))

	if got := lstat(t, dstA).Ino; got != dstIno {
		t.Fatalf("dst/A inode changed: %d -> %d", dstIno, got)
	}
	buf := make([]byte, 16)
	n, err := unix.Getxattr(dstA, "user.dest", buf)
	if err != nil || string(buf[:n]) != "1" {
		t.Fatalf("user.dest lost: n=%d err=%v", n, err)
	}
	if _, err := unix.Getxattr(dstA, "user.source", buf); err == nil {
		t.Fatal("source directory xattr must not be transferred")
	}
	mustNotExist(t, srcA)
}

// ---------- 6. hardlinks ----------

func TestHardlinksPreserved(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	mkdir(t, src)
	mkdir(t, dst) // force per-entry moves
	a := filepath.Join(src, "a")
	b := filepath.Join(src, "b")
	writeFile(t, a, "shared")
	if err := os.Link(a, b); err != nil {
		t.Fatalf("link: %v", err)
	}
	ino := lstat(t, a).Ino

	m := merge.New(quiet())
	mustMove(t, m, src, dst)

	sa := lstat(t, filepath.Join(dst, "a"))
	sb := lstat(t, filepath.Join(dst, "b"))
	if sa.Ino != ino || sb.Ino != ino {
		t.Fatalf("hardlink identity broken: ino=%d a=%d b=%d", ino, sa.Ino, sb.Ino)
	}
	if sa.Nlink != 2 {
		t.Fatalf("nlink = %d, want 2", sa.Nlink)
	}
}

// ---------- 7. symlinks ----------

func TestSymlinkNotFollowed(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(root, "outside")
	mkdir(t, outside)
	writeFile(t, filepath.Join(outside, "keep.txt"), "keep")
	src := filepath.Join(root, "src")
	mkdir(t, src)
	if err := os.Symlink(outside, filepath.Join(src, "lnk")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	m := merge.New(quiet())
	mustMove(t, m, src, filepath.Join(root, "dst"))

	dstLnk := filepath.Join(root, "dst", "lnk")
	s := lstat(t, dstLnk)
	if s.Mode&unix.S_IFMT != unix.S_IFLNK {
		t.Fatalf("dst/lnk is not a symlink anymore: mode %o", s.Mode)
	}
	target, err := os.Readlink(dstLnk)
	if err != nil || target != outside {
		t.Fatalf("symlink target changed: %q err=%v", target, err)
	}
	// The symlink target tree must be completely untouched.
	if readFile(t, filepath.Join(outside, "keep.txt")) != "keep" {
		t.Fatal("symlink target was followed/modified")
	}
}

// A symlink at the destination must never be followed either: src dir
// colliding with a dst symlink is a mixed-type conflict, and the symlink
// is left alone.
func TestDstSymlinkNotFollowed(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(root, "outside")
	mkdir(t, outside)
	writeFile(t, filepath.Join(outside, "keep.txt"), "keep")

	srcD := filepath.Join(root, "src", "d")
	mkdir(t, srcD)
	writeFile(t, filepath.Join(srcD, "f"), "f")
	mkdir(t, filepath.Join(root, "dst"))
	if err := os.Symlink(outside, filepath.Join(root, "dst", "d")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	m := merge.New(quiet())
	mustMove(t, m, filepath.Join(root, "src"), filepath.Join(root, "dst"))
	st := m.Stats()
	if st.Errors == 0 {
		t.Fatalf("expected mixed-type error, got %+v", st)
	}
	// symlink still there, target untouched, source not moved.
	if s := lstat(t, filepath.Join(root, "dst", "d")); s.Mode&unix.S_IFMT != unix.S_IFLNK {
		t.Fatal("dst symlink was replaced")
	}
	if readFile(t, filepath.Join(outside, "keep.txt")) != "keep" {
		t.Fatal("symlink target modified")
	}
	if readFile(t, filepath.Join(srcD, "f")) != "f" {
		t.Fatal("source entry lost")
	}
}

// ---------- 8. EXDEV ----------

// differentFS returns a temp dir on a filesystem different from reference.
func differentFS(t *testing.T, reference string) string {
	t.Helper()
	var ref unix.Stat_t
	if err := unix.Stat(reference, &ref); err != nil {
		t.Fatalf("stat %s: %v", reference, err)
	}
	for _, c := range []string{"/dev/shm", "/run", "/var/tmp", os.TempDir()} {
		var s unix.Stat_t
		if err := unix.Stat(c, &s); err != nil || s.Dev == ref.Dev {
			continue
		}
		dir, err := os.MkdirTemp(c, "exdev-test")
		if err == nil {
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			return dir
		}
	}
	t.Skip("no second filesystem available for EXDEV test")
	return ""
}

func TestEXDEVFailsWithoutCopy(t *testing.T) {
	a := t.TempDir()
	b := differentFS(t, a)

	src := filepath.Join(a, "src")
	mkdir(t, src)
	writeFile(t, filepath.Join(src, "data"), "precious")

	m := merge.New(quiet())
	err := m.Move(context.Background(), src, filepath.Join(b, "dst"))
	if err == nil && m.Stats().Errors == 0 {
		t.Fatal("cross-filesystem move unexpectedly succeeded")
	}
	st := m.Stats()
	if st.Moved != 0 || st.Replaced != 0 {
		t.Fatalf("something was moved across filesystems: %+v", st)
	}
	// No copy fallback: destination must not exist, source fully intact.
	mustNotExist(t, filepath.Join(b, "dst"))
	if readFile(t, filepath.Join(src, "data")) != "precious" {
		t.Fatal("source corrupted after EXDEV")
	}
}

// An already-existing destination root on another filesystem must be
// rejected cleanly by the early st_dev check, before anything moves.
func TestEXDEVExistingDestination(t *testing.T) {
	a := t.TempDir()
	b := differentFS(t, a)

	src := filepath.Join(a, "src")
	mkdir(t, filepath.Join(src, "sub"))
	writeFile(t, filepath.Join(src, "sub", "f"), "f")
	dst := filepath.Join(b, "dst")
	mkdir(t, filepath.Join(dst, "sub"))

	m := merge.New(quiet())
	err := m.Move(context.Background(), src, dst)
	if err == nil && m.Stats().Errors == 0 {
		t.Fatal("cross-filesystem merge unexpectedly succeeded")
	}
	// Nothing moved, nothing copied, both sides intact.
	if readFile(t, filepath.Join(src, "sub", "f")) != "f" {
		t.Fatal("source corrupted")
	}
	mustNotExist(t, filepath.Join(dst, "sub", "f"))
}

// ---------- 9. conflict policies ----------

func TestNoClobberConflict(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	mkdir(t, src)
	mkdir(t, dst)
	writeFile(t, filepath.Join(src, "f"), "SRC")
	writeFile(t, filepath.Join(dst, "f"), "DST")
	writeFile(t, filepath.Join(src, "ok"), "ok")

	var out bytes.Buffer
	m := merge.New(merge.Options{Out: &out})
	mustMove(t, m, src, dst)
	st := m.Stats()

	if st.Conflicts != 1 || st.Errors != 0 {
		t.Fatalf("expected exactly 1 conflict, got %+v", st)
	}
	if st.Moved != 1 { // only "ok"
		t.Fatalf("expected 1 moved entry, got %+v", st)
	}
	if readFile(t, filepath.Join(dst, "f")) != "DST" {
		t.Fatal("--no-clobber modified destination")
	}
	if readFile(t, filepath.Join(src, "f")) != "SRC" {
		t.Fatal("--no-clobber removed source entry")
	}
	if !strings.Contains(out.String(), "CONFLICT") {
		t.Fatalf("missing CONFLICT line, got %q", out.String())
	}
}

func TestOverwriteReplacesWithSourceInode(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	mkdir(t, src)
	mkdir(t, dst)
	writeFile(t, filepath.Join(src, "f"), "SRC")
	writeFile(t, filepath.Join(dst, "f"), "DST")
	setXattrOrSkip(t, filepath.Join(src, "f"), "user.merge.src", "yes")
	srcIno := lstat(t, filepath.Join(src, "f")).Ino

	m := merge.New(merge.Options{Policy: merge.PolicyOverwrite})
	mustMove(t, m, src, dst)
	st := m.Stats()

	if st.Replaced != 1 || st.Conflicts != 0 || st.Errors != 0 {
		t.Fatalf("unexpected stats: %+v", st)
	}
	if readFile(t, filepath.Join(dst, "f")) != "SRC" {
		t.Fatal("overwrite did not replace destination content")
	}
	if lstat(t, filepath.Join(dst, "f")).Ino != srcIno {
		t.Fatal("destination path must name the SOURCE inode after --overwrite")
	}
	buf := make([]byte, 16)
	if n, err := unix.Getxattr(filepath.Join(dst, "f"), "user.merge.src", buf); err != nil || string(buf[:n]) != "yes" {
		t.Fatalf("source xattr lost after overwrite: n=%d err=%v", n, err)
	}
	mustNotExist(t, filepath.Join(src, "f"))
}

// ---------- directory <-> non-directory is always refused ----------

func TestMixedTypeConflictsRefused(t *testing.T) {
	for _, tc := range []struct {
		name           string
		srcDir, dstDir bool
	}{
		{"src-dir-dst-file", true, false},
		{"src-file-dst-dir", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			src := filepath.Join(root, "src")
			dst := filepath.Join(root, "dst")
			mkdir(t, src)
			mkdir(t, dst)
			if tc.srcDir {
				mkdir(t, filepath.Join(src, "x"))
				writeFile(t, filepath.Join(src, "x", "inner"), "i")
			} else {
				writeFile(t, filepath.Join(src, "x"), "SRC")
			}
			if tc.dstDir {
				mkdir(t, filepath.Join(dst, "x"))
				writeFile(t, filepath.Join(dst, "x", "keep"), "k")
			} else {
				writeFile(t, filepath.Join(dst, "x"), "DST")
			}

			for _, pol := range []merge.Policy{merge.PolicyNoClobber, merge.PolicyOverwrite} {
				m := merge.New(merge.Options{Policy: pol})
				mustMove(t, m, src, dst)
				if m.Stats().Errors == 0 {
					t.Fatalf("policy %v: expected refusal error", pol)
				}
				if tc.dstDir {
					if readFile(t, filepath.Join(dst, "x", "keep")) != "k" {
						t.Fatal("destination tree was damaged")
					}
				} else if readFile(t, filepath.Join(dst, "x")) != "DST" {
					t.Fatal("destination file was damaged")
				}
				if tc.srcDir {
					if readFile(t, filepath.Join(src, "x", "inner")) != "i" {
						t.Fatal("source tree was damaged")
					}
				} else if readFile(t, filepath.Join(src, "x")) != "SRC" {
					t.Fatal("source file was damaged")
				}
			}
		})
	}
}

// ---------- 10. dry-run ----------

func TestDryRunChangesNothing(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	mkdir(t, filepath.Join(src, "A", "common"))
	writeFile(t, filepath.Join(src, "A", "common", "x"), "x")
	writeFile(t, filepath.Join(src, "conflict"), "SRC")
	mkdir(t, filepath.Join(src, "B"))
	writeFile(t, filepath.Join(src, "B", "y"), "y")

	mkdir(t, filepath.Join(dst, "A", "common"))
	writeFile(t, filepath.Join(dst, "conflict"), "DST")

	var out bytes.Buffer
	m := merge.New(merge.Options{DryRun: true, Out: &out})
	mustMove(t, m, src, dst)
	st := m.Stats()

	// Predictions recorded...
	if st.WouldMove < 2 || st.WouldMerge < 2 || st.Conflicts != 1 || st.Renames != 0 {
		t.Fatalf("unexpected dry-run stats: %+v", st)
	}
	// ...but the filesystem is untouched.
	if readFile(t, filepath.Join(dst, "conflict")) != "DST" {
		t.Fatal("dry-run modified destination")
	}
	if readFile(t, filepath.Join(src, "conflict")) != "SRC" {
		t.Fatal("dry-run modified source")
	}
	if _, err := os.Lstat(filepath.Join(src, "B", "y")); err != nil {
		t.Fatal("dry-run moved a file")
	}
	mustNotExist(t, filepath.Join(dst, "B"))
	txt := out.String()
	for _, want := range []string{"MOVE", "MERGE", "CONFLICT", "RMDIR"} {
		if !strings.Contains(txt, want) {
			t.Fatalf("dry-run output missing %q:\n%s", want, txt)
		}
	}
}

// ---------- 11. interruption / resume ----------

// Simulate a previous partial run (some entries already moved), then
// re-run: it must complete without damaging the finished part.
func TestResumeAfterPartialRun(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	mkdir(t, filepath.Join(src, "A"))
	writeFile(t, filepath.Join(src, "A", "x"), "x")
	writeFile(t, filepath.Join(src, "A", "y"), "y")
	mkdir(t, filepath.Join(src, "B"))
	writeFile(t, filepath.Join(src, "B", "z"), "z")
	mkdir(t, filepath.Join(dst, "A"))

	// "Previous run" moved A/x and stopped.
	if err := os.Rename(filepath.Join(src, "A", "x"), filepath.Join(dst, "A", "x")); err != nil {
		t.Fatalf("simulated partial move: %v", err)
	}
	xIno := lstat(t, filepath.Join(dst, "A", "x")).Ino

	m := merge.New(quiet())
	mustMove(t, m, src, dst)
	st := m.Stats()
	if st.Errors != 0 || st.Conflicts != 0 {
		t.Fatalf("resume run had failures: %+v", st)
	}
	for _, p := range []string{"A/x", "A/y", "B/z"} {
		if _, err := os.Lstat(filepath.Join(dst, p)); err != nil {
			t.Fatalf("missing %s after resume: %v", p, err)
		}
	}
	if lstat(t, filepath.Join(dst, "A", "x")).Ino != xIno {
		t.Fatal("previously moved entry was re-moved / inode changed")
	}
	mustNotExist(t, src)
}

// A context cancelled before the merge starts must stop the run cleanly.
func TestInterrupted(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	mkdir(t, filepath.Join(src, "A"))
	writeFile(t, filepath.Join(src, "A", "x"), "x")
	mkdir(t, filepath.Join(dst, "A"))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	m := merge.New(quiet())
	err := m.Move(ctx, src, dst)
	if !errors.Is(err, merge.ErrInterrupted) {
		t.Fatalf("expected ErrInterrupted, got %v", err)
	}
	// Everything still in place; re-run completes.
	if readFile(t, filepath.Join(src, "A", "x")) != "x" {
		t.Fatal("source corrupted by interrupted run")
	}
	m2 := merge.New(quiet())
	mustMove(t, m2, src, dst)
	if readFile(t, filepath.Join(dst, "A", "x")) != "x" {
		t.Fatal("resume after interruption failed")
	}
}

// ---------- 12. pathological inputs ----------

func TestDestinationInsideSourceRefused(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	mkdir(t, filepath.Join(src, "sub"))
	err := merge.New(quiet()).Move(context.Background(), src, filepath.Join(src, "sub", "dst"))
	if err == nil {
		t.Fatal("destination inside source must be refused")
	}
}

func TestSamePathRefused(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	mkdir(t, src)
	if err := merge.New(quiet()).Move(context.Background(), src, src); err == nil {
		t.Fatal("identical source and destination must be refused")
	}
}

func TestMissingSource(t *testing.T) {
	root := t.TempDir()
	if err := merge.New(quiet()).Move(context.Background(), filepath.Join(root, "nope"), filepath.Join(root, "dst")); err == nil {
		t.Fatal("missing source must fail")
	}
}

// ---------- 13. special files ----------

func TestSpecialFiles(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	mkdir(t, src)
	mkdir(t, dst)

	fifo := filepath.Join(src, "pipe")
	if err := unix.Mkfifo(fifo, 0o644); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	sock := filepath.Join(src, "sock")
	laddr := &net.UnixAddr{Name: sock, Net: "unix"}
	l, err := net.ListenUnix("unix", laddr)
	if err != nil {
		t.Fatalf("unix socket: %v", err)
	}
	l.SetUnlinkOnClose(false) // keep the socket inode on disk after Close
	_ = l.Close()

	fifoIno := lstat(t, fifo).Ino
	sockIno := lstat(t, sock).Ino

	m := merge.New(quiet())
	mustMove(t, m, src, dst)
	if st := m.Stats(); st.Errors != 0 || st.Moved != 2 {
		t.Fatalf("unexpected stats: %+v", st)
	}
	fs := lstat(t, filepath.Join(dst, "pipe"))
	if fs.Mode&unix.S_IFMT != unix.S_IFIFO || fs.Ino != fifoIno {
		t.Fatalf("fifo broken: mode %o ino %d", fs.Mode, fs.Ino)
	}
	ss := lstat(t, filepath.Join(dst, "sock"))
	if ss.Mode&unix.S_IFMT != unix.S_IFSOCK || ss.Ino != sockIno {
		t.Fatalf("socket broken: mode %o ino %d", ss.Mode, ss.Ino)
	}
}

// --overwrite replaces the symlink itself, never its target.
func TestOverwriteReplacesSymlinkNotTarget(t *testing.T) {
	root := t.TempDir()
	victim := filepath.Join(root, "victim")
	writeFile(t, victim, "VICTIM")
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	mkdir(t, src)
	mkdir(t, dst)
	writeFile(t, filepath.Join(src, "f"), "SRC")
	if err := os.Symlink(victim, filepath.Join(dst, "f")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	srcIno := lstat(t, filepath.Join(src, "f")).Ino

	m := merge.New(merge.Options{Policy: merge.PolicyOverwrite})
	mustMove(t, m, src, dst)

	if readFile(t, victim) != "VICTIM" {
		t.Fatal("symlink target was modified")
	}
	s := lstat(t, filepath.Join(dst, "f"))
	if s.Mode&unix.S_IFMT == unix.S_IFLNK {
		t.Fatal("dst symlink should have been replaced by the source file")
	}
	if s.Ino != srcIno {
		t.Fatal("dst must name the source inode")
	}
}

// ---------- 14. edge cases ----------

func TestEmptySourceDirIntoExisting(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	mkdir(t, src)
	mkdir(t, dst)
	dstIno := lstat(t, dst).Ino

	m := merge.New(quiet())
	mustMove(t, m, src, dst)
	st := m.Stats()
	if st.Rmdirs != 1 || st.Moved != 0 || st.Errors != 0 {
		t.Fatalf("unexpected stats: %+v", st)
	}
	if lstat(t, dst).Ino != dstIno {
		t.Fatal("dst inode changed")
	}
	mustNotExist(t, src)
}

func TestDeepNesting(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	deep := "a/b/c/d/e/f/g/h"
	mkdir(t, filepath.Join(src, deep))
	mkdir(t, filepath.Join(dst, deep))
	writeFile(t, filepath.Join(src, deep, "leaf"), "leaf")
	dstTopIno := lstat(t, filepath.Join(dst, "a")).Ino

	m := merge.New(quiet())
	mustMove(t, m, src, dst)
	if st := m.Stats(); st.Errors != 0 || st.Moved != 1 {
		t.Fatalf("unexpected stats: %+v", st)
	}
	if readFile(t, filepath.Join(dst, deep, "leaf")) != "leaf" {
		t.Fatal("deep leaf not moved")
	}
	if lstat(t, filepath.Join(dst, "a")).Ino != dstTopIno {
		t.Fatal("top dst dir inode changed")
	}
	mustNotExist(t, src)
}

// A large flat directory that fully conflicts at file level exercises the
// rescan loop (many entries, some failing, termination guaranteed).
func TestLargeConflictingFlatDir(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	mkdir(t, src)
	mkdir(t, dst)
	const n = 3000
	var wantConflicts int64
	for i := 0; i < n; i++ {
		writeFile(t, filepath.Join(src, fmt.Sprintf("f%05d", i)), "s")
		if i%3 == 0 {
			writeFile(t, filepath.Join(dst, fmt.Sprintf("f%05d", i)), "d")
			wantConflicts++
		}
	}
	m := merge.New(quiet())
	mustMove(t, m, src, dst)
	st := m.Stats()
	if st.Conflicts != wantConflicts || st.Moved != int64(n)-wantConflicts || st.Errors != 0 {
		t.Fatalf("unexpected stats: %+v (want conflicts=%d)", st, wantConflicts)
	}
	// Source dir must remain (conflicting entries left), dst complete.
	if _, err := os.Lstat(src); err != nil {
		t.Fatal("src dir should remain with conflicting entries")
	}
	if readFile(t, filepath.Join(dst, "f00000")) != "d" {
		t.Fatal("no-clobber modified a destination file")
	}
	if readFile(t, filepath.Join(dst, fmt.Sprintf("f%05d", n-1))) != "s" {
		t.Fatal("non-conflicting file not moved")
	}
}

// Verbose output format sanity.
func TestVerboseOutput(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	mkdir(t, filepath.Join(src, "sub"))
	var out bytes.Buffer
	m := merge.New(merge.Options{Verbose: true, Out: &out})
	mustMove(t, m, src, filepath.Join(root, "dst"))
	if got := out.String(); !strings.Contains(got, "MOVE") || !strings.Contains(got, " -> ") {
		t.Fatalf("unexpected verbose output: %q", got)
	}
}

// rename() answers ENOENT both for a vanished source and for a missing
// destination *parent*. The latter is a real error and must be reported
// (exit-code stats), never silently swallowed as "source vanished".
func TestMissingDestinationParentIsError(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	mkdir(t, src)
	writeFile(t, filepath.Join(src, "f"), "f")

	// SkipDevCheck disables the up-front parent stat, forcing the
	// ENOENT-at-rename path under test.
	m := merge.New(merge.Options{SkipDevCheck: true})
	dst := filepath.Join(root, "no-such-parent", "dst")
	if err := m.Move(context.Background(), src, dst); err != nil {
		t.Fatalf("per-entry failure must not be a fatal Move error: %v", err)
	}
	if st := m.Stats(); st.Errors == 0 || st.Moved != 0 {
		t.Fatalf("expected counted error with nothing moved, got %+v", st)
	}
	if readFile(t, filepath.Join(src, "f")) != "f" {
		t.Fatal("source must be intact")
	}
	mustNotExist(t, dst)
}

// A symlink given as the SOURCE root is moved as an object; the
// containment guard must compare the symlink itself, not its target.
func TestSymlinkSourceRelocated(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(root, "real")
	mkdir(t, filepath.Join(real, "sub"))
	link := filepath.Join(root, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	// dst lives *inside the symlink's target* — legal, because only the
	// symlink object is being renamed.
	dst := filepath.Join(real, "sub", "moved-link")
	m := merge.New(quiet())
	mustMove(t, m, link, dst)
	if st := m.Stats(); st.Moved != 1 || st.Errors != 0 {
		t.Fatalf("unexpected stats: %+v", st)
	}
	s := lstat(t, dst)
	if s.Mode&unix.S_IFMT != unix.S_IFLNK {
		t.Fatal("moved object is not the symlink")
	}
	if tgt, err := os.Readlink(dst); err != nil || tgt != real {
		t.Fatalf("symlink target changed: %q err=%v", tgt, err)
	}
	mustNotExist(t, link)
}
