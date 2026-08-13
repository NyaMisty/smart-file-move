//go:build linux

// merge-mv moves a file or directory tree to a new location using only
// rename(2)/renameat2(2), merging directories that collide like Windows
// Explorer does — and never falling back to copy+delete.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"

	"golang.org/x/sys/unix"

	"github.com/NyaMisty/smart-file-move/internal/merge"
)

// Build metadata, injected via -ldflags by goreleaser (see .goreleaser.yml).
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

const usageText = `merge-mv — rename-only move with recursive directory merge (no copy fallback)

Usage:
  merge-mv [OPTIONS] SOURCE DESTINATION

SOURCE is moved to DESTINATION:
  * DESTINATION does not exist      -> rename(SOURCE, DESTINATION): a single
                                       rename, no traversal, any tree size.
  * DESTINATION exists, both dirs   -> SOURCE's children are merged into
                                       DESTINATION recursively (same-named
                                       subdirectories merge; untouched
                                       subtrees still move as one rename);
                                       emptied source dirs are removed.
  * anything else colliding         -> conflict policy applies.

Unlike mv(1), DESTINATION names the final location of SOURCE itself;
there is no "move into directory" form.

All moves keep the original inode, so ACLs, xattrs, ownership, mode,
timestamps, capabilities, SELinux labels, hardlinks and sparseness are
preserved by construction — they are never copied, never even read.

Options:
  -n, --dry-run        show what would be done without changing anything
  -v, --verbose        print every MOVE/MERGE/RMDIR/REPLACE operation
      --version        print version and exit
      --no-clobber     never replace existing destination entries (default)
      --overwrite      atomically replace existing non-directory entries
      --one-file-system
                       fail early if SOURCE and DESTINATION are on different
                       filesystems (default: true; cross-device moves always
                       fail at rename time regardless — there is no copy
                       fallback; --one-file-system=false only disables this
                       early check)

Exit status:
  0    everything moved
  1    one or more --no-clobber conflicts (nothing else failed)
  2    operational errors (EXDEV, permissions, ...) or bad usage
  130  interrupted by signal; on-disk state is consistent — re-run the
       same command to continue
`

func main() {
	os.Exit(run())
}

func run() int {
	fs := flag.NewFlagSet("merge-mv", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprint(os.Stderr, usageText) }

	var dry, verbose, overwrite, noclobber, oneFS, showVersion bool
	fs.BoolVar(&dry, "n", false, "alias for --dry-run")
	fs.BoolVar(&dry, "dry-run", false, "show what would be done without changing anything")
	fs.BoolVar(&verbose, "v", false, "alias for --verbose")
	fs.BoolVar(&verbose, "verbose", false, "print every operation")
	fs.BoolVar(&showVersion, "version", false, "print version and exit")
	fs.BoolVar(&overwrite, "overwrite", false, "replace existing non-directory destination entries")
	fs.BoolVar(&noclobber, "no-clobber", false, "never replace existing entries (default)")
	fs.BoolVar(&oneFS, "one-file-system", true, "fail early on cross-filesystem source/destination")

	if err := fs.Parse(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if showVersion {
		fmt.Printf("merge-mv %s (commit %s, built %s)\n", version, commit, date)
		return 0
	}
	args := fs.Args()
	if len(args) != 2 {
		fmt.Fprint(os.Stderr, usageText)
		return 2
	}

	seen := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { seen[f.Name] = true })
	if seen["overwrite"] && seen["no-clobber"] {
		fmt.Fprintln(os.Stderr, "merge-mv: --overwrite and --no-clobber are mutually exclusive")
		return 2
	}
	policy := merge.PolicyNoClobber
	if overwrite {
		policy = merge.PolicyOverwrite
	}

	bumpNoFileLimit(verbose)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, unix.SIGTERM)
	defer stop()

	m := merge.New(merge.Options{
		DryRun:       dry,
		Verbose:      verbose,
		Policy:       policy,
		SkipDevCheck: !oneFS,
		Out:          os.Stdout,
		ErrW:         os.Stderr,
	})
	err := m.Move(ctx, args[0], args[1])
	st := m.Stats()

	if err != nil {
		if errors.Is(err, merge.ErrInterrupted) {
			fmt.Fprintln(os.Stderr, "merge-mv: interrupted; on-disk state is consistent — re-run the same command to continue")
			return 130
		}
		fmt.Fprintf(os.Stderr, "merge-mv: %v\n", err)
		return 2
	}

	if dry {
		fmt.Fprintf(os.Stderr, "dry-run summary: would-move=%d would-replace=%d would-merge=%d would-rmdir=%d conflicts=%d errors=%d\n",
			st.WouldMove, st.WouldReplace, st.WouldMerge, st.WouldRmdir, st.Conflicts, st.Errors)
	} else {
		fmt.Fprintf(os.Stderr, "summary: moved=%d replaced=%d merged-dirs=%d rmdir=%d conflicts=%d errors=%d\n",
			st.Moved, st.Replaced, st.MergedDirs, st.Rmdirs, st.Conflicts, st.Errors)
	}
	if st.Errors > 0 {
		return 2
	}
	if st.Conflicts > 0 {
		return 1
	}
	return 0
}

// bumpNoFileLimit raises RLIMIT_NOFILE to the hard limit, best effort.
// Merge depth is bounded by colliding directory nesting; one fd per level.
func bumpNoFileLimit(verbose bool) {
	var rl unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &rl); err != nil || rl.Cur >= rl.Max {
		return
	}
	old := rl.Cur
	rl.Cur = rl.Max
	if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &rl); err == nil && verbose {
		fmt.Fprintf(os.Stderr, "note: raised RLIMIT_NOFILE %d -> %d\n", old, rl.Max)
	}
}
