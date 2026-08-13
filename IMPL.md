你是一名资深 Linux filesystem / systems programmer。请直接实现一个**生产可用、可审计、尽可能小依赖**的命令行工具，用于在 Linux 上实现类似 Windows Explorer 的“移动文件夹并自动合并同名目录”行为。

不要先问我问题。请自行做合理设计决策，并在最终回答中说明这些决策。

## 核心目标

我要移动：

```text
SRC -> DST
```

当 `DST` 已存在时，不能像 GNU `mv` 一样因为两个非空目录冲突而失败，而是应该**递归 merge**。

但这不是一个 copy 工具。

最重要的要求是：

> **同一 filesystem 内必须通过 `rename(2)` / `renameat2(2)` 移动已有 inode，不允许偷偷 fallback 到 copy + delete。**

我的数据包含**海量小文件**，因此性能目标不是高吞吐复制，而是：

- 尽量避免读取文件内容
- 尽量避免遍历不需要遍历的子树
- 能整个目录 `rename` 时，绝不递归遍历它
- 只有发生同名目录冲突时，才进入该目录递归 merge

---

## 期望语义

假设：

```text
src/
├── A/
│   ├── common/
│   └── only-src/
└── B/

dst/
└── A/
    ├── common/
    └── only-dst/
```

期望：

```text
dst/
├── A/
│   ├── common/      # 递归 merge
│   ├── only-src/    # 如果目标不存在，整个目录一次 rename
│   └── only-dst/
└── B/               # 整个 B 一次 rename
```

然后 `src/` 被清空并删除。

核心算法应类似：

```text
for each immediate child of SRC:
    if DST/child does not exist:
        rename(SRC/child, DST/child)
        # 如果 child 是包含一百万个文件的目录，也只能做一次 rename
    elif both are directories:
        recursively merge them
        rmdir(source_directory)
    else:
        apply file conflict policy
```

**禁止为了方便而先递归扫描整个 SRC。**

---

## ACL / xattr / ownership 等元数据要求

这是硬性要求。

我需要保持：

- POSIX ACL
- xattr，包括 `user.*`、`security.*` 等 inode 上已有的扩展属性
- uid / gid
- mode
- timestamps
- capabilities，例如 `security.capability`
- SELinux label（如果 filesystem 上存在）
- hardlink inode identity
- sparse file 状态
- 文件内容

因此最好的方式就是：

> **不要复制这些 metadata，而是保持原 inode，通过 rename 改变目录项。**

对于一个被 rename 的文件或整个目录：

```text
inode before == inode after
```

应该成立。

### 同名目录冲突时的 metadata 语义

例如：

```text
src/A  # ACL/xattr = SOURCE
dst/A  # ACL/xattr = DEST
```

两者 merge 后不可能同时保留两个目录 inode。

因此明确规定：

> **只要 `dst/A` 已经存在且双方都是目录，必须保留 destination directory inode。**

也就是说：

- `dst/A` 自身的 ACL/xattr/owner/mode 等保持不变
- `src/A` 中的 children 被 rename 到 `dst/A`
- `src/A` 清空后 `rmdir`
- 不要把 `src/A` 的 ACL/xattr 覆盖到 `dst/A`
- 即使 `dst/A` 是空目录，也按相同规则处理

不要重新创建已有目录。

---

## 严禁 copy fallback

如果发生：

```text
EXDEV
```

或任何要求跨 filesystem copy 的情况：

**直接失败。**

绝对不允许：

```text
read -> write -> unlink
copy_file_range
sendfile
reflink clone
cp
rsync
```

等方式模拟 move。

程序应明确保证：

> `rename-only; no copy fallback`

可以在启动时比较 root source/destination 的 `st_dev`，但注意目录树内部可能存在 mountpoint / bind mount，因此每次 rename 返回 `EXDEV` 时仍必须可靠处理。

遇到 `EXDEV`：

- 输出清楚的源路径和目标路径
- 返回非 0
- 不 fallback
- 已经成功 rename 的项目不需要自动 rollback，但程序必须设计成**可以安全重新执行**

---

## 文件冲突策略

请至少实现：

```text
--no-clobber
--overwrite
```

建议默认：

```text
--no-clobber
```

### `--no-clobber`

目标存在且不是“目录 + 目录”时：

- 不修改任何一方
- 报冲突
- 返回非 0

如果 Linux 支持，请优先考虑：

```c
renameat2(..., RENAME_NOREPLACE)
```

避免：

```text
check exists
→ race
→ rename
```

这种 TOCTOU。

### `--overwrite`

对于：

```text
source = regular file / symlink / other non-directory
destination = existing non-directory
```

允许使用 rename 替换 destination。

这样最终 destination path 对应的应该是 **source inode**，因此 source 的 ACL/xattr 等自然保留。

对于：

```text
directory + directory
```

永远执行 merge，而不是用 source directory 替换 destination directory。

对于：

```text
directory ↔ non-directory
```

请采取保守、安全且明确的策略。除非能证明行为不会意外递归删除数据，否则默认报错，而不是自动删除目标树。

---

## symlink

不要 follow symlink。

symlink 本身作为一个 filesystem object 被 rename。

例如：

```text
src/a -> /foo/bar
```

移动后仍然只是这个 symlink。

不要沿 symlink 进入其他目录。

---

## hardlink

不要破坏 hardlink 关系。

如果：

```text
src/a
src/b
```

是同一 inode 的两个 hardlink，merge 后仍应保持同一 inode。

rename 天然可以满足，因此不要使用 copy。

---

## 特殊文件

合理支持：

- regular files
- directories
- symlinks
- FIFO
- UNIX sockets
- device nodes

核心原则仍然是 rename filesystem object，而不是复制内容。

如果某种类型无法安全处理，明确报错，而不是 silently copy。

---

## 性能要求

这是本项目的重要部分。

场景可能有：

```text
数百万 ~ 数千万小文件
```

因此：

### 必须做到

如果：

```text
src/foo/
    5,000,000 files

dst/foo 不存在
```

程序应该只做大致：

```c
rename("src/foo", "dst/foo")
```

而不是扫描这 500 万个文件。

如果：

```text
src/foo/
dst/foo/
```

同时存在，则只因为 `foo` 冲突才进入下一层。

也就是说复杂度应与：

> **实际发生目录冲突的部分 + 被移动的直接 directory entries**

相关，而不是无条件遍历整棵树。

避免无必要的：

- stat
- lstat
- getxattr
- listxattr
- getfacl
- chmod
- chown
- utimensat
- open/read/write

因为我们根本不应该重新构造 metadata。

优先考虑现代 Linux API：

- `openat(2)`
- `openat2(2)`，如果有实际收益
- `renameat(2)`
- `renameat2(2)`
- `getdents64` 或成熟、安全的目录遍历封装
- `fstatat(2)`
- directory fd relative operations

尽量避免不断拼接超长绝对路径。

---

## race condition / 安全性

请认真处理：

- TOCTOU
- symlink race
- source/destination 在运行期间被其他程序修改
- path 被替换
- destination 突然出现
- permission denied
- mountpoint
- immutable attribute
- read-only filesystem
- filesystem errors

如果适合，请使用 directory fd + `*at()` syscall 来减少 path race。

不要为了追求绝对复杂的 transactional semantics，把实现搞成不可维护的研究项目；但至少应达到成熟 Linux CLI 工具应有的安全程度。

---

## 中断和可恢复性

不要求整个 merge 原子完成，因为 Linux 没有“原子 merge 两棵目录树”的 syscall。

如果运行到一半：

```text
SIGINT
power loss
某个 rename 失败
```

允许留下：

```text
部分内容已经在 destination
部分内容还在 source
```

但必须满足：

> **重新执行同一个命令可以继续完成，而不会损坏已经完成的部分。**

也就是 operation 应尽量具有 resumable / idempotent-ish 特性。

不要维护一个需要复杂恢复的 transaction journal，除非你认为非常必要。

---

## dry-run

实现：

```text
--dry-run
```

但 dry-run 不应该为了“精确预测所有操作”而无条件扫描原本不需要扫描的整棵目录树。

它可以按照正常 merge traversal 的方式工作，只是不实际执行 rename/rmdir。

输出例如：

```text
MOVE    src/foo -> dst/foo
MERGE   src/bar -> dst/bar
CONFLICT src/a -> dst/a
RMDIR   src/bar
```

---

## 输出与 CLI

设计一个简洁 CLI，例如：

```bash
merge-mv [OPTIONS] SOURCE DESTINATION
```

至少支持：

```text
-n, --dry-run
-v, --verbose
--no-clobber
--overwrite
--one-file-system / 或等价明确语义
```

如果你认为某些 option 没必要，可以解释。

默认输出不要刷屏，尤其面对数百万文件。

错误信息要包含：

- operation
- source
- destination
- errno / Linux error

返回码应合理。

---

## 对 root directory 本身的语义

请明确区分：

```bash
merge-mv SRC DST
```

到底意味着：

### A

```text
把 SRC 本身移动/merge 成 DST
```

还是：

### B

```text
把 SRC 的内容 merge 进 DST
```

我倾向于：

> 如果 `DST` 不存在，直接 `rename(SRC, DST)`，这是最快路径。

> 如果 `DST` 已存在且双方都是目录，则 merge SRC 的 children 到 DST，最后删除 SRC。

也就是说语义类似：

```text
mv SRC DST
```

但增加“directory collision = recursive merge”。

请按这个语义实现。

---

## 最快路径

务必实现这个优化：

```text
DST 不存在
```

且 source/destination 位于同 filesystem：

直接：

```c
rename(SRC, DST)
```

整个操作无需遍历 SRC。

这对我的使用场景非常重要。

---

## 语言和依赖

优先选择：

### Rust

理由：

- filesystem 系统编程足够方便
- memory safety
- 容易生成单个静态或接近静态 executable
- 便于单元测试

但不要因为标准库限制而放弃正确的 Linux syscall 语义。

可以合理使用：

```text
libc
nix
rustix
```

之类成熟 crate。

依赖应尽量少。

如果你认为 C/C++ 明显更适合，也可以选择，但请说明理由。

**不要使用 Python / shell 实现最终版本。**

目标是一个我敢用于生产服务器海量文件操作的 standalone binary。

---

# 测试要求

请提供自动化测试。

至少覆盖：

## 1. Fast path

```text
src/
  millions-simulation/
dst 不存在
```

验证没有递归遍历。

不需要真的生成百万文件，可以通过 syscall tracing/mock/instrumentation 验证。

## 2. Directory merge

```text
src/A/x
dst/A/y
```

最终：

```text
dst/A/x
dst/A/y
```

且：

```text
inode(dst/A) == merge前 inode(dst/A)
```

## 3. ACL

如果系统支持：

```bash
setfacl
getfacl
```

创建 source file ACL，然后 move。

验证 move 前后 ACL 一致。

更重要的是同时验证：

```text
inode before == inode after
```

## 4. xattr

使用：

```bash
setfattr
getfattr
```

或 syscall 设置：

```text
user.test=hello
```

move 后验证保持。

## 5. Destination directory metadata

给：

```text
src/A user.source=value
dst/A user.dest=value
```

merge 后验证：

```text
dst/A 的 inode 不变
user.dest 仍存在
```

source directory 的 metadata 不要求迁移过去。

## 6. hardlink

验证 hardlink inode relation 不变。

## 7. symlink

验证不 follow。

## 8. EXDEV

最好使用：

- tmpfs
- 两个不同 mount namespace / filesystem

验证：

```text
EXDEV -> fail
```

并确认：

> 没有执行任何 copy fallback。

## 9. conflict

测试：

```text
--no-clobber
--overwrite
```

## 10. interruption / resume

模拟部分 entries 已经移动，再重新执行，应该能够继续。

---

# syscall 验证

请提供一个可以人工验证的例子：

```bash
strace -f \
  -e trace=rename,renameat,renameat2,openat,read,write,copy_file_range,sendfile \
  merge-mv ...
```

并说明正常同 filesystem move 时应该看到什么。

我尤其希望能够证明：

```text
没有对普通文件内容进行 read/write copy
```

以及：

```text
不冲突的整个 subtree 只发生一次 rename
```

---

# Benchmark

提供一个简单 benchmark 脚本，对比：

```text
merge-mv
rsync -a --remove-source-files
cp -a + rm
```

场景：

1. 100k 小文件，但整个顶级目录无冲突
2. 100k 小文件，只有少量顶级目录冲突
3. 大量同级目录冲突

关注：

- wall time
- syscall 数量
- bytes read
- bytes written

不要只关注 CPU time。

---

# 代码质量

要求：

- production-quality
- 清晰的数据结构
- 清楚注释关键 filesystem 语义
- 不要过度抽象
- 不要使用 unsafe，除非 syscall binding 确实需要
- unsafe 必须局部化并解释 invariants
- 所有错误必须正确传播
- 不 silent ignore error
- 不 silent fallback
- 不为了测试而改变 production semantics

---

# README

请同时写 README，明确说明：

## Guarantees

```text
- same-filesystem rename-based move
- directory merge
- no copy fallback
- source inode preserved for renamed objects
- destination directory inode preserved when merging two directories
```

## Non-guarantees

例如：

```text
- entire operation is not atomic
- source directory metadata cannot be merged into an already-existing destination directory inode
- concurrent external mutation may cause operation to fail
- cross-filesystem moves are intentionally unsupported
```

特别解释为什么：

> ACL/xattr preservation 是通过保持 inode 实现，而不是重新复制 ACL/xattr。

---

# 最终交付方式

不要只给伪代码或设计建议。

直接输出完整项目：

```text
Cargo.toml
src/main.rs
必要的 modules
tests/
README.md
benchmark script
```

确保可以直接：

```bash
cargo build --release
cargo test
```

如果代码较长，完整给出所有关键文件，不要用：

```text
... omitted ...
```

来省略核心实现。

最后再单独给一个简短的 **Design Review**，说明：

1. 哪些操作真正走 `rename`
2. 哪些情况下必须进入递归
3. ACL/xattr 为什么能够保持
4. destination 冲突目录为什么保留自己的 inode
5. 如何保证绝不 copy fallback
6. 哪些 race condition 已处理，哪些无法完全避免
7. `renameat2(RENAME_NOREPLACE)` 的使用方式
8. 在 ext4 / XFS / Btrfs 上预计有什么差异
9. 对 NFS/CIFS/FUSE 是否建议使用，以及为什么
10. 如何通过 `strace` 验证实现确实符合要求

**安全性和 filesystem 语义优先于代码短小。不要自行把需求退化成 rsync/copy+delete。**