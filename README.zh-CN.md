# smart-file-move (`merge-mv`)

**[English README](README.md)**

Linux 下的 **rename-only 移动工具**：像 Windows Explorer 一样移动文件夹并自动**递归合并同名目录**，但底层只做 `rename(2)` / `renameat2(2)`，**绝不 fallback 到 copy + delete**。

为「海量小文件、同一 filesystem 内移动」的场景设计：不冲突的子树永远只花一次 rename，不会被遍历。

## Guarantees

- **same-filesystem, rename-based move**：所有移动都是 `renameat2(2)`；同一 inode 换目录项
- **directory merge**：`DST` 已存在且双方都是目录时递归合并子项，清空的源目录随后 `rmdir`
- **no copy fallback**：`EXDEV` 直接报错退出，绝不 `read→write→unlink` / `copy_file_range` / `sendfile` / reflink / `cp` / `rsync`
- **source inode preserved**：被 rename 的对象 `inode before == inode after`
- **destination directory inode preserved**：两个目录合并时保留 **目标目录的 inode**（及其 ACL/xattr/owner/mode/timestamps）；源目录自身的元数据**不**迁移到目标 inode

## Non-guarantees

- 整个操作**不是原子的**（Linux 没有「原子合并两棵目录树」的 syscall）；中断后重新执行同一命令即可继续（每次 rename 原子、操作幂等可重入）
- 已存在的目标目录 inode 上不可能叠加源目录的元数据（两个 inode 不能合一）
- 运行期间被第三方并发修改目录树，可能导致个别项失败（会明确报错，可重跑）
- 跨 filesystem 移动**有意不支持**

## 为什么 ACL/xattr 能无损保持

本工具**不复制元数据，而是根本不碰元数据**：

- 一次 `renameat2(2)` 只改动父目录里的目录项，inode 本体（`uid/gid/mode/timestamps`、POSIX ACL、全部 xattr 含 `user.*`/`security.*`/`security.capability`/SELinux label、sparse 状态、hardlink 关系、文件内容）原封不动。
- 因此不存在「复制 ACL 时漏了某个 xattr」这类问题——测试里直接断言 `inode before == inode after`，比逐个比对元数据更强。
- 只有「目录 + 目录」冲突时无法两全：保留**目标**目录 inode（语义明确规定），源目录元数据随之丢弃，源目录清空后 `rmdir`。

## 构建 / 安装

```bash
# 方式 1：从 GitHub Releases 下载预编译静态二进制（linux/amd64, arm64,
# armv7, riscv64, ppc64le, s390x；附 checksums.txt 校验）
#   https://github.com/NyaMisty/smart-file-move/releases

# 方式 2：源码构建（依赖：Linux, Go >= 1.24, golang.org/x/sys — 唯一外部依赖）
go build -o merge-mv ./cmd/merge-mv

# 方式 3：go install
go install github.com/NyaMisty/smart-file-move/cmd/merge-mv@latest

# 运行测试
go test ./...

# 版本信息（release 构建注入 version/commit/date）
./merge-mv --version
```

产物是单一静态二进制（纯 Go，无 cgo）。发版由 GoReleaser 完成：
维护者推送 `v*` tag，GitHub Actions 先跑 `go vet` + `go test`，
再由 `.goreleaser.yml` 构建全部架构并发布到 Releases。

## 用法

```bash
merge-mv [OPTIONS] SOURCE DESTINATION
```

`SOURCE` 被移动到 `DESTINATION`：

| 情形 | 行为 |
|---|---|
| `DST` 不存在 | `rename(SRC, DST)` —— **一次 rename，不遍历**，树再大也一样 |
| `DST` 存在且双方都是目录 | `SRC` 的子项递归 merge 进 `DST`；清空的源目录 `rmdir` |
| 其余冲突（文件+文件等） | 按冲突策略处理 |
| 目录 ↔ 非目录 | **永远拒绝**（避免意外递归删除数据），报错退出 |

注意与 `mv(1)` 的区别：`DST` 是 `SRC` 自身的最终位置，**没有**「移动进某个目录」的形式。

### Options

```
-n, --dry-run        只展示将执行的操作，不改变任何内容
-v, --verbose        打印每个 MOVE/MERGE/RMDIR/REPLACE 操作
    --no-clobber     目标已存在时报冲突、双方都不动（默认）
    --overwrite      用源 inode 原子替换已存在的非目录目标项
    --one-file-system
                     启动时若 SRC/DST 不在同一 filesystem 则提前失败
                     （默认开启；跨设备移动无论如何都会在 rename 时失败——
                      本工具没有 copy fallback，该选项只是更早、更清晰地报错）
```

### 退出码

| 码 | 含义 |
|---|---|
| 0 | 全部移动完成 |
| 1 | 存在 `--no-clobber` 冲突（其余无错误） |
| 2 | 操作错误（EXDEV、权限等）或用法错误 |
| 130 | 被信号中断；磁盘状态一致，重跑同一命令即可继续 |

### 示例

```bash
# 最快的整树移动：DST 不存在 => 一次 rename
merge-mv /data/src /data/dst

# 合并两棵树，冲突文件保持双方原样并报告
merge-mv /data/src /data/dst        # 有冲突时 exit 1

# 冲突文件用源覆盖目标（目标路径最终指向源 inode）
merge-mv --overwrite /data/src /data/dst

# 预演（不会额外扫描整棵树，遍历方式与真实运行一致）
merge-mv --dry-run /data/src /data/dst
```

输出样例（`--dry-run` / `-v`）：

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

注意 `demo/src/B`（内含 5000 个文件）只是一行 MOVE——整个子树一次 rename，从未被打开。

## 性能设计

复杂度与「**实际发生目录冲突的部分 + 被移动的直接目录项**」成正比，与树的总大小无关：

- **rename-first**：对每个目录项先直接 `renameat2(..., RENAME_NOREPLACE)`。不冲突 ⇒ 单个 syscall 结束，无论它是文件还是装着 500 万文件的目录。
- 仅当返回 `EEXIST` 时才 `fstatat` 双方判断类型；仅当双方都是目录时才 `openat` 进入下一层。
- 目录遍历用 `getdents64` + **目录 fd 相对操作**（`openat`/`renameat2`/`fstatat`/`unlinkat`），不拼接超长绝对路径做 syscall（路径字符串仅用于展示）。
- 文件**从不被 open**：没有 `open/read/write/getxattr/listxattr/chmod/chown/utimensat`。
- 合并时边读边改源目录：为避免某些 filesystem（XFS/Btrfs 会收缩/重整目录块）在迭代中跳过条目，采用「读一批 → 移走 → rewind 重扫，直到一整趟没有进展」的循环；保证不跳过任何条目、保证终止。
- 内存：每层目录仅 32 KiB getdents 缓冲 + **该层移动失败项**的名字集合（O(失败项数)，用于防止重复重试）；完全成功的 merge 每层近似常数内存。百万级冲突的极端情况下内存与冲突数成正比——这些冲突本身也会逐条报告。
- 启动时将 `RLIMIT_NOFILE` 提升到 hard limit（每层冲突目录占 1 个 fd）。

## strace 验证

```bash
strace -f -c \
  -e trace=rename,renameat,renameat2,openat,read,write,copy_file_range,sendfile,getdents64,newfstatat \
  merge-mv src dst
```

**纯 fast path（DST 不存在，src 内含 2000 文件）实测**：

```text
% time     seconds  usecs/call     calls    errors syscall
------ ----------- ----------- --------- --------- ----------------
  0.00    0.000000           0         1           read      <- Go runtime 启动
  0.00    0.000000           0         1           write     <- summary 行
  0.00    0.000000           0         1           openat
  0.00    0.000000           0        21         2 newfstatat
  0.00    0.000000           0         1           renameat2 <- 就这一次
------ ----------- ----------- --------- --------- ----------------
```

恰好 **1 次 renameat2**，**0 次 getdents64**，没有任何目录被打开——2000 个文件的子树完全没有被遍历。个别 `read/write/newfstatat` 是 Go runtime 启动与输出汇总行的固定开销，与文件内容无关（`read` 的对象不是数据文件；`copy_file_range`/`sendfile` 恒为 0）。

**有冲突的 merge（B/1000 文件不冲突、A/common 冲突）实测**：

```text
  5  renameat2   (3 errors = 顶层/A/common 三次 EEXIST 探测 + 2 次成功)
  7  openat      (只有发生冲突的目录对被打开)
 12  getdents64  (只有被 merge 的目录被读)
  3  unlinkat    (清空的源目录 rmdir)
  1  write       (summary 行；copy_file_range/sendfile/read 数据 = 0)
```

`scripts/smoke.sh` 可在任意 Linux 上复现以上两段输出（并顺带验证 dry-run 与退出码）。

## Benchmark

```bash
go build -o merge-mv ./cmd/merge-mv
N=100000 TOP=10 ./bench/bench.sh
```

对比 `merge-mv` / `rsync -a --remove-source-files` / `cp -a + rm` 三种场景：

1. 顶级目录无冲突（DST 不存在）——merge-mv 应约 1 次 rename、毫秒级
2. 少量顶级目录冲突——merge-mv 只遍历冲突子树
3. 全部顶级目录冲突——merge-mv 退化为逐文件 rename（仍 0 数据 I/O）

输出 wall time 与（有 strace 时）各类 syscall 计数。预期：场景 1/2 中 merge-mv 比 rsync/cp 快几个数量级（它们必须 read+write 每个字节）。

## Race condition 处理

| 情形 | 处理 |
|---|---|
| 「检查存在 → rename」TOCTOU | 不做预检查：直接 `renameat2(RENAME_NOREPLACE)`，原子语义 |
| 冲突检测与进入目录之间 symlink 掉包 | `openat(O_DIRECTORY\|O_NOFOLLOW)`；之后全部 fd 相对操作 |
| rename 返回 EEXIST 后目标又消失 | 有限次重试 rename |
| 源项在合并中被第三方删除 | rename 得 `ENOENT`，视为「已不在」，继续 |
| 合并期间第三方向**目标**目录写入 | 不冲突（只新增目录项）；向**源**写入 ⇒ `rmdir` 得 `ENOTEMPTY`，明确报错、源目录保留 |
| 树内 mountpoint / bind mount | 每次 rename 独立处理 `EXDEV`（bind mount 同 dev 则可正常 rename） |
| 只读 fs / immutable / 权限不足 / EIO | rename/rmdir 直接报错（op、路径、errno），计数进 exit code，**不静默忽略** |
| 合并中 `DST` 出现在 `SRC` 内部 | 启动时 resolve 后拒绝（内核 `EINVAL` 兜底残余 race） |
| `SRC` 与 `DST` 是同一 inode | 启动时 dev+ino 检查拒绝 |
| 极深嵌套导致 fd 耗尽 | 启动时提升 `RLIMIT_NOFILE`；`EMFILE` 作为普通错误报告 |

无法完全避免的残余 race：路径在「启动时 resolve 检查」与「实际 rename」之间被第三方整体调换。窗口极小，且内核仍以 `EINVAL`/`ENOENT`/`EEXIST` 兜底，不会产生静默数据损坏——最坏结果是明确的错误报告。

## 中断与可恢复性

- 每次 rename 都是原子的：任意时刻 SIGINT / 掉电，磁盘上都是「部分项已在 DST、部分还在 SRC」的一致状态，**无半成品文件**。
- 不维护 transaction journal；操作天然幂等：**重跑同一命令**即可继续（已移动的项源侧已不存在，未移动的项重新处理）。
- `SIGINT`/`SIGTERM` 在条目间隙被检查，收到后尽快停止并返回 130。

## Filesystem 适用性

- **ext4 / XFS / Btrfs / tmpfs / overlayfs**：完全支持（本地 POSIX fs 语义完整）。ext4 目录不收缩，重扫循环一趟通常就够；XFS/Btrfs 可能多扫一两趟，无正确性影响。
- **NFS / CIFS**：rename 语义基本可用，但 `RENAME_NOREPLACE` 依赖服务端/协议版本，且网络 fs 上 rename 延迟高；**不建议**用于生产关键数据的大规模合并（语义与性能都不确定）。
- **FUSE**：取决于具体实现的 rename 正确性（如 sshfs 的 rename 是可靠操作）。可以用，但请先小规模验证。
- **内核 < 3.15**（无 `renameat2`）：自动降级为 `renameat` + 非原子存在预检查，并打印一次性警告（会引入小的 TOCTOU 窗口，不建议在老内核上依赖 `--no-clobber` 的严格性）。

## 项目结构

```text
cmd/merge-mv/main.go       CLI：flags、退出码、信号处理、RLIMIT、版本信息
internal/merge/merge.go    引擎：rename-first 合并算法（Linux 专用）
internal/merge/            自动化测试（引擎 + 白盒 within 用例）
bench/bench.sh             benchmark：vs rsync / cp+rm
scripts/smoke.sh           strace 验证 + CLI 冒烟（任意 Linux 可跑）
.goreleaser.yml            静态多架构 release 构建
.github/workflows/         tag 触发：测试 → goreleaser 发布
```

## 测试

```bash
go test ./...
```

覆盖：fast path 不遍历（syscall 计数断言）、目录合并与目标 inode 保持、ACL（setfacl/getfacl）、xattr、目标目录元数据保持、hardlink、symlink 不跟随（源/目标两侧）、EXDEV 双 filesystem 拒绝且零复制、`--no-clobber`/`--overwrite`、目录↔非目录拒绝、dry-run 零副作用、中断恢复、续跑、特殊文件（FIFO/UNIX socket）、深层嵌套、3000 项大目录冲突重扫循环。
