# smart-file-move

**[中文文档](README.zh-CN.md)**

`merge-mv` moves files and directory trees on Linux the way Windows Explorer moves folders — **recursively merging same-named directories** — using only `rename(2)` / `renameat2(2)`. **It never copies a single byte.**

Built for the "millions of tiny files, same filesystem" workload: a subtree with no name collision is moved with exactly **one rename syscall**, no matter how many files it contains.

[![Release](https://img.shields.io/github/v/release/NyaMisty/smart-file-move)](https://github.com/NyaMisty/smart-file-move/releases)
[![Go Reference](https://pkg.go.dev/badge/github.com/NyaMisty/smart-file-move.svg)](https://pkg.go.dev/github.com/NyaMisty/smart-file-move)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

## Why

```text
$ mv src dst
mv: cannot move 'src' to 'dst': Directory not empty   # GNU mv gives up
```

- `mv` refuses to merge two non-empty directories.
- `rsync -a --remove-source-files` and `cp -a && rm -rf` **read and write every byte** of every file — the slowest possible way to "move" data that never leaves the filesystem.
- `merge-mv` performs **real moves**: only directory entries change, every inode stays put.

```text
src/A/common/ + dst/A/common/   -> merge recursively
src/A/only-src/  (dst lacks it) -> one rename, never traversed
src/B/ (5,000,000 files)        -> one rename, never traversed
```

## Guarantees

- **Same-filesystem, rename-based move** — every move is `renameat2(2)`
- **Directory merge** — colliding directories merge recursively; emptied source dirs are removed
- **No copy fallback** — `EXDEV` fails loudly; never `read→write→unlink`, `copy_file_range`, `sendfile`, reflink, `cp` or `rsync`
- **Source inode preserved** for every renamed object (`inode before == inode after`) — ACLs, xattrs (`user.*`, `security.*`, `security.capability`, SELinux labels), uid/gid, mode, timestamps, hardlinks and sparseness survive *by construction*, because metadata is never touched, let alone copied
- **Destination directory inode preserved** when two directories merge (the source directory's own metadata is not transferred)

## Non-guarantees

- The overall operation is **not atomic** (Linux has no "merge two trees" syscall). Every single rename *is* atomic, so interruption leaves a consistent half-moved state — **re-run the same command to continue**.
- Source directory metadata cannot be merged into an already-existing destination directory inode.
- Concurrent third-party mutation of the trees may cause individual entries to fail (reported clearly; safe to re-run).
- Cross-filesystem moves are **intentionally unsupported**.

## Install

Prebuilt fully-static binaries (no libc dependency) for linux/amd64, arm64, armv7, riscv64, ppc64le and s390x:

```bash
# download from https://github.com/NyaMisty/smart-file-move/releases (see checksums.txt)
# or:
go install github.com/NyaMisty/smart-file-move/cmd/merge-mv@latest
# or from source (Linux, Go >= 1.24, one dependency: golang.org/x/sys):
go build -o merge-mv ./cmd/merge-mv
```

## Usage

```bash
merge-mv [OPTIONS] SOURCE DESTINATION
```

`SOURCE` is moved to `DESTINATION`:

| Situation | Behavior |
|---|---|
| `DST` does not exist | `rename(SRC, DST)` — one syscall, no traversal, any tree size |
| `DST` exists, both are directories | `SRC`'s children merge into `DST` recursively; emptied source dirs are removed |
| Other collisions (file+file, …) | conflict policy applies |
| directory ↔ non-directory | **always refused** (would risk recursively deleting data) |

Unlike `mv(1)`, `DST` names the final location of `SRC` itself — there is no "move into directory" form.

```bash
merge-mv /data/src /data/dst                 # merge; conflicting files reported, exit 1
merge-mv --overwrite /data/src /data/dst     # conflicting files: dst path becomes the src inode
merge-mv --dry-run /data/src /data/dst       # preview (traverses only what a real run would)
merge-mv -v /data/src /data/dst              # print every MOVE/MERGE/RMDIR/REPLACE
```

Sample `-v` / `--dry-run` output — note `src/B` (5,000 files) is a single line, its subtree never opened:

```text
MERGE    demo/src -> demo/dst
MOVE     demo/src/B -> demo/dst/B
MERGE    demo/src/A -> demo/dst/A
MOVE     demo/src/A/only-src -> demo/dst/A/only-src
MERGE    demo/src/A/common -> demo/dst/A/common
MOVE     demo/src/A/common/x -> demo/dst/A/common/x
RMDIR    demo/src/A/common
RMDIR    demo/src/A
RMDIR    demo/src
```

### Options

```
-n, --dry-run          show what would be done without changing anything
-v, --verbose          print every operation
    --version          print version and exit
    --no-clobber       never replace existing destination entries (default)
    --overwrite        atomically replace existing non-directory entries
    --one-file-system  fail early if SRC and DST are on different filesystems
                       (default true; cross-device moves always fail at rename
                       time anyway — there is no copy fallback)
```

### Exit codes

| Code | Meaning |
|---|---|
| 0 | everything moved |
| 1 | one or more `--no-clobber` conflicts (nothing else failed) |
| 2 | operational errors (EXDEV, permissions, …) or bad usage |
| 130 | interrupted by signal; on-disk state is consistent — re-run to continue |

## Performance

Work is proportional to **colliding directories + entries actually moved**, never to total tree size:

- **rename-first**: every entry is first attempted with `renameat2(RENAME_NOREPLACE)` — one atomic syscall, no check-then-act TOCTOU. Only on `EEXIST` are both sides `fstatat`'d, and only dir+dir collisions are `openat`'d into.
- Traversal uses `getdents64` with **directory-fd-relative** syscalls (`openat`/`renameat2`/`fstatat`/`unlinkat`) — no long absolute paths in the hot loop.
- Files are **never opened**: no `open/read/write/getxattr/chmod/chown/utimensat` anywhere in the codebase.
- Merging mutates the source dir while reading it: a *read-a-batch → move → rewind → rescan until no progress* loop guarantees no skipped entries (XFS/Btrfs shrink directory blocks mid-scan) with guaranteed termination. Memory: a bounded 32 KiB batch buffer plus the names of failed entries per level.
- `RLIMIT_NOFILE` is raised to the hard limit at startup (one fd per merge depth).

Measured on WSL2/ext4, 3,000 empty files over 4 top-level dirs (syscalls via `strace -c`, full script in `bench/bench.sh`):

| scenario | tool | wall | rename* | read+write | openat |
|---|---|---|---|---|---|
| 1-noconflict | **merge-mv** | **0.00s** | **1** | **0 data** | 1 |
| | rsync | 0.21s | 3000 | 600 | 12078 |
| | cp+rm | 0.10s | 0 | 3013 | 6078 |
| 2-few-conflicts | **merge-mv** | **0.02s** | **1505** | **0 data** | 7 |
| 3-all-conflicts | **merge-mv** | **0.04s** | **3005** | **0 data** | 11 |

With real file contents the gap widens further: `merge-mv` never touches them, rsync/cp must copy every byte. Run your own:

```bash
N=100000 TOP=10 ./bench/bench.sh
```

## Verify with strace

```bash
strace -f -c -e trace=rename,renameat,renameat2,openat,read,write,copy_file_range,sendfile,getdents64 \
  merge-mv src dst
```

Pure fast path (dst absent, `src` holds 2,000 files) — **exactly one `renameat2`, zero `getdents64`, zero data reads/writes** (the single `read`/`write` are Go runtime startup noise and the summary line):

```text
% time     seconds  usecs/call     calls    errors syscall
------ ----------- ----------- --------- --------- ----------------
  0.00    0.000000           0         1           read
  0.00    0.000000           0         1           write
  0.00    0.000000           0         1           openat
  0.00    0.000000           0        21         2 newfstatat
  0.00    0.000000           0         1           renameat2
------ ----------- ----------- --------- --------- ----------------
```

`scripts/smoke.sh` reproduces this plus exit-code checks on any Linux host.

## Safety & races

| Situation | Handling |
|---|---|
| check-then-rename TOCTOU | none: `renameat2(RENAME_NOREPLACE)` is atomic |
| symlink swapped in after conflict detection | `openat(O_DIRECTORY\|O_NOFOLLOW)`; everything after is fd-relative |
| dst vanishes between `EEXIST` and `fstatat` | bounded retry of the rename |
| source entry vanishes mid-merge | `ENOENT` disambiguated via `fstatat`; vanished ⇒ nothing to do, missing dst parent ⇒ clear error |
| third party writes into a source dir being merged | `rmdir` answers `ENOTEMPTY` → reported, source kept |
| mount point / bind mount inside the tree | per-entry `EXDEV` handling (bind mounts on the same dev rename fine) |
| `DST` inside `SRC` | rejected at startup (kernel `EINVAL` as backstop) |
| `SRC` and `DST` are the same inode | rejected via dev+ino comparison |
| read-only fs / immutable / permission / EIO | surfaced as `ERROR <op> <src> -> <dst>: <errno>`, counted in exit code, never silently ignored |
| deep nesting vs fd limits | `RLIMIT_NOFILE` raised; `EMFILE` reported as a normal error |

Residual unavoidable race: a whole path swapped between the startup sanity checks and the actual rename — tiny window, kernel-arbitrated, worst outcome is an explicit error, never silent corruption.

## Interruption & resume

No transaction journal by design. Each rename is atomic; after `SIGINT`, power loss or a failed rename you get a consistent partial state (some entries in `DST`, the rest still in `SRC`). The operation is idempotent-ish: **re-run the same command** and it continues exactly where it stopped.

## Filesystem support

- **ext4 / XFS / Btrfs / tmpfs / overlayfs** — fully supported. ext4 never shrinks dirs (one rescan pass usually suffices); XFS/Btrfs may take an extra pass.
- **NFS / CIFS** — not recommended: `RENAME_NOREPLACE` depends on server/protocol version and rename latency is high.
- **FUSE** — depends on the implementation's rename correctness; test on a small tree first.
- **Kernels < 3.15** (no `renameat2`) — automatic fallback to `renameat(2)` + a non-atomic existence pre-check with a one-time warning.

## Development

```bash
go test ./...        # 30 test cases (Linux only)
go vet ./...
./scripts/smoke.sh   # E2E: real merge, strace profiles, dry-run, exit codes
N=100000 ./bench/bench.sh
```

Releases are built with GoReleaser: pushing a `v*` tag runs tests, then builds and publishes the static binaries (`.goreleaser.yml`, `.github/workflows/release.yml`).

Notable design decisions: written in Go (per project requirement; IMPL.md suggested Rust); `DST`-is-final-path semantics instead of mv's into-directory form; directory↔non-directory collisions always refused; no `read`/`write` of file contents exists in the codebase at all.

## License

[MIT](LICENSE) © NyaMisty
