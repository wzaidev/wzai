#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""把 wzai/ 里的 agent 内核确定性地同步到仓库根模块。

背景
----
本仓库同时存在两份 agent 内核：

  wzai/internal, wzai/pkg, wzai/prompts, wzai/locales, wzai/cmd/maisaka
      module github.com/wzai/wzai     ← 唯一真源（部署与日常开发都用这份）

  internal, pkg, prompts, locales, cmd/maibot
      module github.com/maibot/maibot ← 历史来源 / 独立 cmd/maibot 入口

两者内容应当只差 import 前缀（以及 cmd/maisaka → cmd/maibot 这一个路径映射：
真源侧已去掉旧品牌命名，根模块保留历史入口名以免破坏既有部署）。
此前是靠临时 PowerShell 字符串替换手工同步的，容易漏文件、改错编码。
本脚本把它变成可重复、可检查的操作：

    python scripts/sync_agent_core.py           # 同步（wzai → 根模块）
    python scripts/sync_agent_core.py --check   # 只检查，有 drift 退出码 1
    python scripts/sync_agent_core.py --prune   # 同步并删除根模块里多出来的文件

实现要点
--------
- 按**字节**做前缀替换：前缀是纯 ASCII，UTF-8 / GBK 文件都能无损处理，
  不会像文本模式那样改写换行或破坏非 ASCII 字节。
- 只同步 agent 内核目录；wzai 自己的 core/、adapter/、service/、plugin/、
  cmd/wzai 属于宿主框架，不参与同步。
- 目标侧多出来的文件默认只报告不删除（--prune 才删），避免误删根模块
  独有的实验文件。
"""

from __future__ import annotations

import argparse
import shutil
import subprocess
import sys
from pathlib import Path

for _stream in (sys.stdout, sys.stderr):
    try:
        _stream.reconfigure(encoding="utf-8", errors="replace")
    except Exception:
        pass

# 真源模块前缀 → 目标模块前缀（纯 ASCII，按字节替换）。
PREFIX_FROM = b"github.com/wzai/wzai"
PREFIX_TO = b"github.com/maibot/maibot"

# 需要同步的目录（相对仓库根，**真源侧**的路径）。
SYNC_ROOTS = ("internal", "pkg", "prompts", "locales", "cmd/maisaka")

# 真源路径 → 目标路径的映射（前缀匹配）。
#
# 真源的 `cmd/maisaka`（agent 内核的 CLI）同步到目标侧的 `cmd/maibot` ——
# 根模块保留着历史入口名 `cmd/maibot`（它的 module path 也是
# github.com/maibot/maibot），改名会破坏既有部署与既有构建脚本。
# 而 wzai 模块自己已经没有旧品牌字样了 —— 两边各取所需。
PATH_MAP = {
    "cmd/maisaka": "cmd/maibot",
}


def target_rel(rel: str) -> str:
    """把真源侧相对路径映射成目标侧相对路径。"""
    for src_prefix, dst_prefix in PATH_MAP.items():
        if rel == src_prefix:
            return dst_prefix
        if rel.startswith(src_prefix + "/"):
            return dst_prefix + rel[len(src_prefix):]
    return rel

# 任何环境下都不该同步的路径片段。
SKIP_PARTS = {"__pycache__", ".git", ".idea", ".vscode", "node_modules"}
SKIP_NAMES = {".DS_Store", "Thumbs.db"}

# gofmt 可执行文件（用来把改写后的源码规范化）。
GOFMT = shutil.which("gofmt")


def gofmt_bytes(data: bytes) -> bytes:
    """用 gofmt 规范化 Go 源码字节。

    为什么需要这一步：同步器把 import 前缀从 `github.com/wzai/wzai`
    改写成 `github.com/maibot/maibot`，这会**改变 import 块的字典序**
    （`maibot` 排在 `stretchr` 之前，而 `wzai` 排在 `stretchr` 之后），
    而 gofmt 要求 import 按路径排序 —— 所以**改写后的文件不再是 gofmt-clean 的**。

    后果是：每次同步都会把根模块里一批文件弄成 gofmt-dirty，
    手工 gofmt 一次，下一次同步又会被弄脏 —— 永远修不完。

    所以在**改写之后**再跑一次 gofmt，让同步的产物**天然**就是干净的。

    解析失败（例如同步到一个半成品的 Go 文件）时原样返回 ——
    同步器不该因为「格式问题」拒绝同步，那属于编译器/测试该管的事。
    """
    if GOFMT is None or not data:
        return data
    try:
        proc = subprocess.run(
            [GOFMT], input=data, capture_output=True, timeout=15, check=False
        )
    except (OSError, subprocess.SubprocessError):
        return data
    if proc.returncode != 0:
        return data
    return proc.stdout


def repo_root() -> Path:
    """仓库根 = scripts/ 的父目录。"""
    return Path(__file__).resolve().parent.parent


def iter_files(base: Path):
    """遍历 base 下的文件，跳过忽略项。"""
    if not base.exists():
        return
    for path in sorted(base.rglob("*")):
        if not path.is_file():
            continue
        rel_parts = path.relative_to(base).parts
        if any(part in SKIP_PARTS for part in rel_parts):
            continue
        if path.name in SKIP_NAMES:
            continue
        yield path


def rewrite(data: bytes, rel: str = "") -> bytes:
    """把真源 import 前缀改写为目标前缀，并统一换行为 LF。

    目标模块的历史文件是 CRLF，真源是 LF。换行差异会让每次 --check 都
    报 drift，所以这里统一规范化为 LF（与真源一致，也符合 git 习惯）。

    Go 文件在改写**之后**还会再跑一次 gofmt —— 因为改写 import 前缀会
    打乱 import 的字典序，不 gofmt 的话同步产物就不是 gofmt-clean 的
    （详见 gofmt_bytes 的说明）。
    """
    data = data.replace(PREFIX_FROM, PREFIX_TO)
    data = data.replace(b"\r\n", b"\n")
    if rel.endswith(".go"):
        data = gofmt_bytes(data)
    return data


def collect(source_root: Path, target_root: Path):
    """返回 (drift, expected, extras)。

    drift    : [(rel, reason)] 需要处理的差异（rel 是**目标侧**相对路径）
    expected : {rel: bytes}    目标应有的内容（rel 是**目标侧**相对路径）
    extras   : [rel]           目标侧多出来的文件（rel 是**目标侧**相对路径）

    注意：这里全程使用**目标侧**的相对路径。路径映射（PATH_MAP）会改变
    文件落在目标侧的哪个目录，如果拿源侧路径去比，就会把
    「cmd/maibot/main.go」（目标侧）误判成「多出来的文件」而删掉。
    """
    drift = []
    expected = {}
    # 目标侧多出来的文件（真源里没有）。
    #
    # 注意：这个列表必须**跨 root 累加**。
    # 以前它写在 for root 循环**里面**（每个 root 都重新 `extras = []`），
    # 于是循环结束后只剩**最后一个 root**（cmd/maisaka）的结果 ——
    # internal/、pkg/、prompts/、locales/ 下的多余文件**既不会被报告、
    # 也不会被 --prune 删除**。表现为：真源里删掉一个文件后，
    # 根模块的旧副本**永远留在那里**（而且 --check 还报「无 drift」）。
    extras = []
    for root in SYNC_ROOTS:
        src_base = source_root / root
        dst_base = target_root / target_rel(root)
        src_targets = set()
        for src in iter_files(src_base):
            rel = src.relative_to(source_root).as_posix()
            trel = target_rel(rel)
            src_targets.add(trel)
            want = rewrite(src.read_bytes(), rel)
            expected[trel] = want
            dst = target_root / trel
            if not dst.exists():
                drift.append((trel, "missing"))
                continue
            if dst.read_bytes() != want:
                drift.append((trel, "differs"))
        for dst in iter_files(dst_base):
            trel = dst.relative_to(target_root).as_posix()
            if trel not in src_targets:
                extras.append(trel)
    return drift, expected, extras


def main() -> int:
    parser = argparse.ArgumentParser(description="同步 wzai agent 内核到仓库根模块")
    parser.add_argument("--check", action="store_true", help="只检查 drift，不写文件")
    parser.add_argument("--prune", action="store_true", help="删除目标侧多余文件")
    args = parser.parse_args()

    root = repo_root()
    source = root / "wzai"
    if not (source / "go.mod").exists():
        print(f"找不到真源模块: {source}", file=sys.stderr)
        return 2

    drift, expected, extras = collect(source, root)

    if args.check:
        for rel, reason in drift:
            print(f"DRIFT {reason}: {rel}")
        for rel in extras:
            print(f"DRIFT extra: {rel}")
        if drift or extras:
            print(f"\n共 {len(drift) + len(extras)} 处 drift（真源: wzai/）")
            return 1
        print(f"OK 无 drift（已同步 {len(expected)} 个文件）")
        return 0

    written = 0
    for rel, want in expected.items():
        dst = root / rel
        if dst.exists() and dst.read_bytes() == want:
            continue
        dst.parent.mkdir(parents=True, exist_ok=True)
        dst.write_bytes(want)
        written += 1
        print(f"WROTE {rel}")

    pruned = 0
    if args.prune:
        for rel in extras:
            dst = root / rel
            dst.unlink()
            pruned += 1
            print(f"PRUNED {rel}")
    else:
        for rel in extras:
            print(f"EXTRA {rel}（目标侧多余，--prune 可删除）")

    print(f"\n完成：写入 {written} 个文件，删除 {pruned} 个，扫描 {len(expected)} 个")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
