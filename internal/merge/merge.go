//go:build linux

// Package merge implements a rename-only recursive directory merge:
// Windows-Explorer-style "move this folder, merging same-named folders"
// for Linux, built on renameat2(2).
//
// The tool never reads file contents and never falls back to
// copy+delete. Every moved object keeps its original inode, which is what
// preserves ACLs, xattrs, uid/gid, mode, timestamps, capabilities,
// SELinux labels, hardlink identity and sparseness for free: metadata is
// not copied, it is simply never touched.
//
// Cost model: work is proportional to the directory entries actually
// moved plus the conflicting directories entered — never to the total
// tree size. A subtree whose name does not collide at the destination is
// moved with exactly one rename(2) and is never opened.
package merge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// Policy decides what happens when a non-directory source entry collides
// with an existing non-directory destination entry.
type Policy int

const (
	// PolicyNoClobber (default) reports a conflict and leaves both sides
	// untouched. The run ends with a non-zero exit status.
	PolicyNoClobber Policy = iota
	// PolicyOverwrite atomically replaces the destination entry with the
	// source entry via rename(2). The destination path ends up naming the
	// source inode, so source metadata is preserved by construction.
	PolicyOverwrite
)

// ErrInterrupted is returned when the context is cancelled (SIGINT /
// SIGTERM). Every rename is atomic, so the on-disk state is always
// consistent and the same command can simply be re-run to continue.
var ErrInterrupted = errors.New("interrupted")

// Options controls a Merger.
type Options struct {
	// DryRun predicts operations without changing the filesystem. It
	// traverses exactly the directories a real run would traverse (no
	// extra whole-tree scans) and performs no rename/rmdir.
	DryRun bool
	// Verbose prints every MOVE/MERGE/RMDIR/REPLACE operation.
	Verbose bool
	// Policy is the file-conflict policy; zero value is PolicyNoClobber.
	Policy Policy
	// SkipDevCheck disables the up-front st_dev comparison of SRC and
	// DST. Cross-filesystem moves still fail at rename time (EXDEV)
	// regardless; the check only fails earlier with a clearer message.
	SkipDevCheck bool
	// Out receives operation lines (MOVE/MERGE/RMDIR/REPLACE/CONFLICT).
	// nil discards them.
	Out io.Writer
	// ErrW receives error lines. nil discards them.
	ErrW io.Writer
}

// Stats counts what happened during a Move.
//
// The syscall-level counters (Renames, Opens, Fstatats) exist so tests
// and users can prove that untouched subtrees are never traversed: moving
// a tree with no directory collisions costs exactly one rename, zero
// directory opens and zero getdents64 calls.
type Stats struct {
	Moved      int64 // source entries renamed into the destination tree
	Replaced   int64 // destination entries atomically replaced (--overwrite)
	MergedDirs int64 // directories entered for recursive merging
	Rmdirs     int64 // emptied source directories removed
	Conflicts  int64 // --no-clobber collisions (both sides left untouched)
	Errors     int64 // failed operations

	Renames  int64 // renameat2(2)/renameat(2) syscalls issued
	Opens    int64 // openat(2) calls (directory fds only; files are never opened)
	Fstatats int64 // fstatat(2) calls (conflict resolution / dry-run only)

	WouldMove    int64 // dry-run predictions
	WouldReplace int64
	WouldMerge   int64
	WouldRmdir   int64
}

// direntBufSize bounds the getdents64 buffer and therefore the number of
// names held in memory per batch, regardless of directory size.
const direntBufSize = 32 * 1024

// Merger performs rename-only moves. Not safe for concurrent use.
type Merger struct {
	opts Options
	st   Stats
	// noRenameat2 is set if the kernel answers ENOSYS (pre-3.15): degrade
	// to renameat(2) plus a best-effort existence pre-check, once, loudly.
	noRenameat2 bool
	warnedOld   bool
}

// New returns a Merger with the given options.
func New(opts Options) *Merger {
	if opts.Out == nil {
		opts.Out = io.Discard
	}
	if opts.ErrW == nil {
		opts.ErrW = io.Discard
	}
	return &Merger{opts: opts}
}

// Stats returns the counters accumulated so far.
func (m *Merger) Stats() Stats { return m.st }

// Move merges SRC into DST.
//
// Semantics (mv(1)-like, with "directory collision = recursive merge"):
//
//   - DST does not exist: rename(SRC, DST). Fast path: one rename, no
//     traversal, regardless of how large SRC is.
//   - DST exists and both are directories: SRC's children are merged into
//     DST recursively; DST keeps its own inode (and metadata); emptied
//     source directories are removed.
//   - otherwise: the conflict Policy applies. Directory vs non-directory
//     collisions are always refused (they would risk recursively deleting
//     data).
//
// Unlike mv(1), DST names the final location of SRC itself; there is no
// "move into directory" form.
//
// A non-nil error is returned only for setup failures (bad paths, missing
// source, destination inside source, cross-filesystem roots) and for
// interruption. Per-entry failures are counted in Stats and reported on
// ErrW while the run continues with the remaining siblings, so a run that
// partially fails is still safe (and cheap) to re-run.
func (m *Merger) Move(ctx context.Context, src, dst string) error {
	if src == "" || dst == "" {
		return errors.New("empty source or destination path")
	}
	src = filepath.Clean(src)
	dst = filepath.Clean(dst)

	// Reject "merge a tree into its own subtree" up front. The kernel
	// rejects the plain-rename case with EINVAL, but in the merge case we
	// could rename the destination directory itself away mid-scan.
	rSrc := resolvePath(src)
	rDst := resolvePath(dst)
	if rSrc == rDst {
		return fmt.Errorf("source and destination are the same: %s", src)
	}
	if within(rSrc, rDst) {
		return fmt.Errorf("destination %s is inside source %s", dst, src)
	}

	var sSt unix.Stat_t
	if err := unix.Lstat(src, &sSt); err != nil {
		return fmt.Errorf("cannot access source %s: %w", src, err)
	}
	var dSt unix.Stat_t
	dstExists := true
	if err := unix.Lstat(dst, &dSt); err != nil {
		if errors.Is(err, unix.ENOENT) {
			dstExists = false
		} else {
			return fmt.Errorf("cannot access destination %s: %w", dst, err)
		}
	}
	if dstExists && sSt.Dev == dSt.Dev && sSt.Ino == dSt.Ino {
		return fmt.Errorf("%s and %s are the same file", src, dst)
	}

	if !m.opts.SkipDevCheck {
		// Early courtesy check only. Mount points *inside* the tree can
		// still produce EXDEV later; that is handled per-entry at rename
		// time and never falls back to copying.
		refDev := dSt.Dev
		if !dstExists {
			var pSt unix.Stat_t
			parent := filepath.Dir(dst)
			if err := unix.Stat(parent, &pSt); err != nil {
				return fmt.Errorf("cannot access destination parent %s: %w", parent, err)
			}
			refDev = pSt.Dev
		}
		if sSt.Dev != refDev {
			m.st.Errors++
			return fmt.Errorf("%s and %s are on different filesystems (st_dev %d != %d): cross-filesystem move is intentionally unsupported (no copy fallback)",
				src, dst, sSt.Dev, refDev)
		}
	}

	_, err := m.moveOne(ctx, unix.AT_FDCWD, src, unix.AT_FDCWD, dst, src, dst)
	return err
}

// moveOne attempts to move a single entry (identified relative to
// directory fds) into the destination directory. It returns gone=true
// when the source entry no longer exists at its old location afterwards
// (moved, replaced, or vanished concurrently), so callers know whether
// the source directory got emptier.
func (m *Merger) moveOne(ctx context.Context, sfd int, sname string, dfd int, dname, sDisp, dDisp string) (gone bool, err error) {
	for attempt := 0; attempt < 4; attempt++ {
		if m.opts.DryRun {
			return m.moveOneDry(ctx, sfd, sname, dfd, dname, sDisp, dDisp)
		}
		// rename-first: in the common case (no collision) this single
		// syscall is the *entire* cost for the entry and its subtree.
		// RENAME_NOREPLACE makes "move only if dst does not exist" atomic
		// — no lstat-then-rename TOCTOU window.
		err := m.rename(sfd, sname, dfd, dname, true)
		switch {
		case err == nil:
			m.st.Moved++
			m.line("MOVE", sDisp, dDisp, "")
			return true, nil
		case errors.Is(err, unix.EEXIST):
			gone, retry, err := m.conflict(ctx, sfd, sname, dfd, dname, sDisp, dDisp)
			if err != nil {
				return false, err
			}
			if retry {
				continue // dst vanished between rename and fstatat
			}
			return gone, nil
		case errors.Is(err, unix.ENOENT):
			// rename(2) reports ENOENT for a missing source entry *and*
			// for a missing directory component in the destination path.
			// Disambiguate: only a truly vanished source means "nothing
			// left to do"; otherwise this is a real failure.
			var sSt unix.Stat_t
			m.st.Fstatats++
			if e := unix.Fstatat(sfd, sname, &sSt, unix.AT_SYMLINK_NOFOLLOW); errors.Is(e, unix.ENOENT) {
				return true, nil // source vanished concurrently
			}
			m.errOp("rename", sDisp, dDisp, err)
			return false, nil
		default:
			m.errOp("rename", sDisp, dDisp, err)
			return false, nil
		}
	}
	m.errLine(fmt.Sprintf("rename %s -> %s: destination changed repeatedly; giving up", sDisp, dDisp))
	return false, nil
}

// conflict handles a rename that failed with EEXIST: inspect both sides
// (without following symlinks) and either recurse (dir+dir), apply the
// file policy (non-dir+non-dir), or refuse (mixed types).
func (m *Merger) conflict(ctx context.Context, sfd int, sname string, dfd int, dname, sDisp, dDisp string) (gone, retry bool, err error) {
	var sSt, dSt unix.Stat_t
	m.st.Fstatats++
	if e := unix.Fstatat(sfd, sname, &sSt, unix.AT_SYMLINK_NOFOLLOW); e != nil {
		if errors.Is(e, unix.ENOENT) {
			return true, false, nil // source vanished concurrently
		}
		m.errOp("fstatat", sDisp, dDisp, e)
		return false, false, nil
	}
	m.st.Fstatats++
	if e := unix.Fstatat(dfd, dname, &dSt, unix.AT_SYMLINK_NOFOLLOW); e != nil {
		if errors.Is(e, unix.ENOENT) {
			return false, true, nil // destination vanished; retry rename
		}
		m.errOp("fstatat", sDisp, dDisp, e)
		return false, false, nil
	}

	srcIsDir := sSt.Mode&unix.S_IFMT == unix.S_IFDIR
	dstIsDir := dSt.Mode&unix.S_IFMT == unix.S_IFDIR
	switch {
	case srcIsDir && dstIsDir:
		// Hard rule: the destination directory keeps its inode — and with
		// it its ACL/xattr/owner/mode/timestamps. Source children are
		// renamed in; the emptied source directory is removed afterwards.
		// The source directory's own metadata is intentionally NOT
		// transferred onto the existing destination inode.
		leftover, err := m.mergePair(ctx, sfd, sname, dfd, dname, sDisp, dDisp)
		if err != nil {
			return false, false, err
		}
		if leftover > 0 {
			// Conflicts or errors below: keep the source directory.
			return false, false, nil
		}
		if e := unix.Unlinkat(sfd, sname, unix.AT_REMOVEDIR); e != nil {
			if errors.Is(e, unix.ENOTEMPTY) || errors.Is(e, unix.EEXIST) {
				m.errLine(fmt.Sprintf("rmdir %s: not empty after merge (concurrent writer?); leaving it in place", sDisp))
			} else {
				m.errOp("rmdir", sDisp, dDisp, e)
			}
			return false, false, nil
		}
		m.st.Rmdirs++
		m.line("RMDIR", sDisp, "", "")
		return true, false, nil

	case !srcIsDir && !dstIsDir:
		if m.opts.Policy == PolicyOverwrite {
			// Atomic replace: dname ends up naming the *source* inode,
			// so source ACL/xattr/ownership are preserved naturally.
			if e := m.rename(sfd, sname, dfd, dname, false); e != nil {
				m.errOp("rename", sDisp, dDisp, e)
				return false, false, nil
			}
			m.st.Replaced++
			m.line("REPLACE", sDisp, dDisp, "")
			return true, false, nil
		}
		m.st.Conflicts++
		m.always("CONFLICT", sDisp, dDisp, "destination exists")
		return false, false, nil

	default:
		// directory <-> non-directory: replacing would mean recursively
		// deleting a tree or a file the user may still need. Refuse.
		m.errLine(fmt.Sprintf("refusing to move %s -> %s: directory vs non-directory conflict", sDisp, dDisp))
		return false, false, nil
	}
}

// mergePair opens two colliding directories and merges the source's
// children into the destination. It returns how many source entries could
// not be moved (0 = source directory is empty and may be removed).
func (m *Merger) mergePair(ctx context.Context, sfd int, sname string, dfd int, dname, sDisp, dDisp string) (int, error) {
	snfd, e := m.openDir(sfd, sname)
	if e != nil {
		m.errOp("open", sDisp, dDisp, e)
		return 1, nil
	}
	defer func() { _ = unix.Close(snfd) }()
	dnfd, e := m.openDir(dfd, dname)
	if e != nil {
		m.errOp("open", sDisp, dDisp, e)
		return 1, nil
	}
	defer func() { _ = unix.Close(dnfd) }()

	// Only now (both directories successfully opened) count and report
	// the merge; failed opens above must not inflate MergedDirs.
	if m.opts.DryRun {
		m.st.WouldMerge++
	} else {
		m.st.MergedDirs++
	}
	m.line("MERGE", sDisp, dDisp, "")

	if m.opts.DryRun {
		return m.mergeDirDry(ctx, snfd, dnfd, sDisp, dDisp)
	}
	return m.mergeDir(ctx, snfd, dnfd, sDisp, dDisp)
}

// mergeDir empties the source directory sfd into dfd, one entry at a
// time. It returns how many entries could not be moved.
//
// Correctness while mutating a directory we are reading: POSIX/Linux do
// not guarantee that getdents64 iteration is unaffected by concurrent
// unlink/rename of entries (filesystems that shrink or rebalance
// directory blocks — XFS, Btrfs — can skip entries mid-scan). So instead
// of one long pass we use short passes that always restart at offset 0:
//
//   - read a bounded batch of names (32 KiB buffer),
//   - move those entries out,
//   - rewind to offset 0 and rescan,
//   - stop when a full pass moves nothing.
//
// Entries that failed (conflict/error) are remembered per directory level
// so they are never retried in a loop. Every pass either removes at least
// one entry or terminates the loop, so termination is guaranteed and no
// entry is ever skipped.
//
// Memory per directory level: the bounded batch buffer plus the set of
// failed names — O(number of entries that failed to move in *this*
// directory). A fully successful merge uses near-constant memory; the
// failure set only materializes alongside actual conflicts/errors (which
// are also reported to the user one by one).
func (m *Merger) mergeDir(ctx context.Context, sfd, dfd int, sp, dp string) (int, error) {
	buf := make([]byte, direntBufSize)
	failed := make(map[string]struct{})
	for {
		if err := ctx.Err(); err != nil {
			return len(failed), ErrInterrupted
		}
		if _, err := unix.Seek(sfd, 0, io.SeekStart); err != nil {
			m.errOp("seek", sp, "", err)
			return len(failed) + 1, nil
		}
		progress := false
		for {
			n, err := unix.ReadDirent(sfd, buf)
			if err != nil {
				m.errOp("getdents64", sp, "", err)
				return len(failed) + 1, nil
			}
			if n == 0 {
				break
			}
			_, _, names := unix.ParseDirent(buf[:n], -1, nil)
			for _, name := range names {
				if _, bad := failed[name]; bad {
					continue
				}
				if err := ctx.Err(); err != nil {
					return len(failed), ErrInterrupted
				}
				gone, err := m.moveOne(ctx, sfd, name, dfd, name, sp+"/"+name, dp+"/"+name)
				if err != nil {
					return len(failed), err
				}
				if gone {
					progress = true
				} else {
					failed[name] = struct{}{}
				}
			}
		}
		if !progress {
			return len(failed), nil
		}
	}
}

// mergeDirDry is the dry-run counterpart: identical traversal shape
// (so predictions match real runs) but no mutation, hence a single pass.
func (m *Merger) mergeDirDry(ctx context.Context, sfd, dfd int, sp, dp string) (int, error) {
	buf := make([]byte, direntBufSize)
	leftover := 0
	if _, err := unix.Seek(sfd, 0, io.SeekStart); err != nil {
		m.errOp("seek", sp, "", err)
		return 1, nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return leftover, ErrInterrupted
		}
		n, err := unix.ReadDirent(sfd, buf)
		if err != nil {
			m.errOp("getdents64", sp, "", err)
			return leftover + 1, nil
		}
		if n == 0 {
			break
		}
		_, _, names := unix.ParseDirent(buf[:n], -1, nil)
		for _, name := range names {
			gone, err := m.moveOneDry(ctx, sfd, name, dfd, name, sp+"/"+name, dp+"/"+name)
			if err != nil {
				return leftover, err
			}
			if !gone {
				leftover++
			}
		}
	}
	return leftover, nil
}

// moveOneDry predicts the fate of one entry without touching anything.
// The source is statted first so entries that vanished between getdents64
// and now are not predicted as moves.
func (m *Merger) moveOneDry(ctx context.Context, sfd int, sname string, dfd int, dname, sDisp, dDisp string) (bool, error) {
	var sSt unix.Stat_t
	m.st.Fstatats++
	if err := unix.Fstatat(sfd, sname, &sSt, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return true, nil // vanished concurrently; nothing to move
		}
		m.errOp("fstatat", sDisp, dDisp, err)
		return false, nil
	}
	var dSt unix.Stat_t
	m.st.Fstatats++
	err := unix.Fstatat(dfd, dname, &dSt, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		m.st.WouldMove++
		m.line("MOVE", sDisp, dDisp, "")
		return true, nil
	}
	if err != nil {
		m.errOp("fstatat", sDisp, dDisp, err)
		return false, nil
	}
	srcIsDir := sSt.Mode&unix.S_IFMT == unix.S_IFDIR
	dstIsDir := dSt.Mode&unix.S_IFMT == unix.S_IFDIR
	switch {
	case srcIsDir && dstIsDir:
		leftover, err := m.mergePair(ctx, sfd, sname, dfd, dname, sDisp, dDisp)
		if err != nil {
			return false, err
		}
		if leftover == 0 {
			m.st.WouldRmdir++
			m.line("RMDIR", sDisp, "", "")
			return true, nil
		}
		return false, nil
	case !srcIsDir && !dstIsDir:
		if m.opts.Policy == PolicyOverwrite {
			m.st.WouldReplace++
			m.line("REPLACE", sDisp, dDisp, "")
			return true, nil
		}
		m.st.Conflicts++
		m.always("CONFLICT", sDisp, dDisp, "destination exists")
		return false, nil
	default:
		m.errLine(fmt.Sprintf("refusing to move %s -> %s: directory vs non-directory conflict", sDisp, dDisp))
		return false, nil
	}
}

// rename issues renameat2(2), degrading to renameat(2) on kernels older
// than 3.15. noreplace maps to RENAME_NOREPLACE: an atomic
// move-only-if-absent, with no existence-check race.
func (m *Merger) rename(sfd int, sname string, dfd int, dname string, noreplace bool) error {
	m.st.Renames++
	if !m.noRenameat2 {
		var flags uint
		if noreplace {
			flags = unix.RENAME_NOREPLACE
		}
		err := unix.Renameat2(sfd, sname, dfd, dname, flags)
		if !errors.Is(err, unix.ENOSYS) {
			return err
		}
		m.noRenameat2 = true
		if !m.warnedOld {
			m.warnedOld = true
			fmt.Fprintln(m.opts.ErrW, "WARNING: kernel lacks renameat2(2); falling back to renameat(2) with a non-atomic existence pre-check")
		}
	}
	if noreplace {
		// Best-effort pre-check; racy by nature, documented in README.
		var st unix.Stat_t
		switch err := unix.Fstatat(dfd, dname, &st, unix.AT_SYMLINK_NOFOLLOW); {
		case err == nil:
			return unix.EEXIST
		case !errors.Is(err, unix.ENOENT):
			return err
		}
	}
	return unix.Renameat(sfd, sname, dfd, dname)
}

// openDir opens a directory for fd-relative traversal. O_NOFOLLOW blocks
// a symlink swapped in between conflict detection and traversal; all
// subsequent operations on its entries use the fd, not the path.
func (m *Merger) openDir(dirfd int, name string) (int, error) {
	m.st.Opens++
	return unix.Openat(dirfd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
}

// line prints an operation line in verbose or dry-run mode.
func (m *Merger) line(verb, src, dst, note string) {
	if m.opts.Verbose || m.opts.DryRun {
		m.print(m.opts.Out, verb, src, dst, note)
	}
}

// always prints an operation line regardless of verbosity (conflicts).
func (m *Merger) always(verb, src, dst, note string) {
	m.print(m.opts.Out, verb, src, dst, note)
}

func (m *Merger) print(w io.Writer, verb, src, dst, note string) {
	var b strings.Builder
	b.WriteString(verb)
	for pad := len(verb); pad < 9; pad++ {
		b.WriteByte(' ')
	}
	b.WriteString(src)
	if dst != "" {
		b.WriteString(" -> ")
		b.WriteString(dst)
	}
	if note != "" {
		b.WriteString(" (")
		b.WriteString(note)
		b.WriteString(")")
	}
	b.WriteByte('\n')
	_, _ = io.WriteString(w, b.String())
}

// errOp reports a failed syscall: operation, paths, errno.
func (m *Merger) errOp(op, src, dst string, err error) {
	m.st.Errors++
	hint := ""
	if errors.Is(err, unix.EXDEV) {
		hint = " [cross-filesystem move refused: merge-mv never copies data]"
	}
	if dst != "" {
		fmt.Fprintf(m.opts.ErrW, "ERROR %-8s %s -> %s: %v%s\n", op, src, dst, err, hint)
	} else {
		fmt.Fprintf(m.opts.ErrW, "ERROR %-8s %s: %v%s\n", op, src, err, hint)
	}
}

// errLine reports a policy-level failure and counts it as an error.
func (m *Merger) errLine(msg string) {
	m.st.Errors++
	fmt.Fprintln(m.opts.ErrW, "ERROR "+msg)
}

// resolvePath returns an absolute form of p with the *parent* directory
// symlink-resolved, for the source/destination containment check. The
// final component is deliberately NOT resolved: it may itself be a
// symlink, and rename(2) moves that symlink as an object — resolving it
// would refuse legitimate relocations of symlinks. Best-effort guard
// only; the kernel still arbitrates every rename.
func resolvePath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	dir := filepath.Dir(abs)
	if rp, err := filepath.EvalSymlinks(dir); err == nil {
		return filepath.Join(rp, filepath.Base(abs))
	}
	return abs
}

// within reports whether child equals parent or lives underneath it.
func within(parent, child string) bool {
	if parent == "/" {
		return strings.HasPrefix(child, "/")
	}
	return child == parent || strings.HasPrefix(child, parent+"/")
}
