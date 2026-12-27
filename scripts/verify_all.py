#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""一键校验整个仓库：双模块 drift / build / vet / test。

背景
----
本仓库同时存在两份 agent 内核（`wzai/` 为唯一真源，根模块为镜像副本）。
过去「全绿」只能靠人肉依次敲四条命令来确认，于是出现过
「交接文档声称 100% 全绿、go vet 0 警告，实际跑起来两处 FAIL + 两处 vet 警告」
的情况 —— 两份副本的测试用固定的 os.TempDir() 目录名，两个 module
并发跑测试时会共用同一个 SQLite 文件，断言结果随跑随变。

本脚本把这件事固化成**一条可重复、可进 CI 的命令**：

    python scripts/verify_all.py             # 全量：drift + build + vet + test
    python scripts/verify_all.py --fast      # 只跑 drift + build + vet
    python scripts/verify_all.py --race      # 测试带 -race
    python scripts/verify_all.py --module wzai   # 只校验 wzai 模块
    python scripts/verify_all.py --module root   # 只校验根模块
    python scripts/verify_all.py --test-timeout 120s   # 收紧单包超时

两个模块的测试**串行**执行（而不是并发），因为两份副本共享同样的包名与
测试数据目录名；即使测试已经改成 t.TempDir()，串行也能让失败复现稳定。

每个包的测试都有独立超时（默认 300s）：一个包卡住（例如起了一个不退出
的后台服务）会把整轮校验拖住十几分钟，超时后 Go 会打印 panic 栈，
直接指出是哪个包、哪一行挂住的。

退出码：0 = 全部通过；1 = 有步骤失败；2 = 用法/环境错误。
"""

from __future__ import annotations

import argparse
import os
import re
import shutil
import subprocess
import sys
import time
from dataclasses import dataclass, field
from pathlib import Path

# Windows 控制台默认是 GBK，而 Go 的输出里可能有 UTF-8 字符。
# 统一按 UTF-8 输出（CI 日志友好），并用 errors="replace" 兜底：
# 一个 U+FFFD 绝不能让整个脚本崩在 print 上。
for _stream in (sys.stdout, sys.stderr):
    try:
        _stream.reconfigure(encoding="utf-8", errors="replace")
    except (AttributeError, ValueError):  # 某些环境下的流不支持 reconfigure
        pass

# 模块定义：(显示名, 相对仓库根的工作目录)
MODULES = (
    ("wzai", "wzai"),
    ("root", "."),
)

# 步骤名 -> (命令模板, 是否属于 test 阶段)
BUILD_STEPS = ("build", "vet")


@dataclass
class StepResult:
    name: str
    ok: bool
    seconds: float
    output: str = ""
    skipped: bool = False
    note: str = ""


@dataclass
class ModuleResult:
    name: str
    cwd: str
    steps: list[StepResult] = field(default_factory=list)

    @property
    def ok(self) -> bool:
        return all(s.ok for s in self.steps)

    @property
    def failures(self) -> list[StepResult]:
        return [s for s in self.steps if not s.ok and not s.skipped]


def repo_root() -> Path:
    return Path(__file__).resolve().parent.parent


def have_go() -> bool:
    return shutil.which("go") is not None


def have_python() -> bool:
    return sys.executable is not None


def run_step(name: str, argv: list[str], cwd: Path) -> StepResult:
    """执行一条命令并记录结果（不抛异常，失败也返回 StepResult）。"""
    started = time.monotonic()
    try:
        proc = subprocess.run(
            argv,
            cwd=str(cwd),
            stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT,
            text=True,
            encoding="utf-8",
            errors="replace",
            shell=False,
        )
    except OSError as exc:  # 例如 go 不存在
        return StepResult(name=name, ok=False, seconds=0.0, output=f"无法执行: {exc}")
    elapsed = time.monotonic() - started
    output = proc.stdout or ""
    return StepResult(name=name, ok=proc.returncode == 0, seconds=elapsed, output=output)


def run_drift_check(root: Path) -> StepResult:
    """检查双模块同步状态（drift 即失败）。"""
    script = root / "scripts" / "sync_agent_core.py"
    if not script.exists():
        return StepResult(name="drift-check", ok=True, seconds=0.0,
                          skipped=True, note="找不到 sync_agent_core.py，跳过")
    return run_step("drift-check", [sys.executable, str(script), "--check"], root)


def module_steps(module: str, cwd: Path, do_test: bool, race: bool, verbose: bool,
                 test_timeout: str = "300s") -> list[StepResult]:
    results: list[StepResult] = []
    results.append(run_step("build", ["go", "build", "./..."], cwd))
    results.append(run_step("vet", ["go", "vet", "./..."], cwd))
    if do_test:
        argv = ["go", "test", "./...", "-count=1", "-timeout", test_timeout]
        if race:
            argv.append("-race")
        results.append(run_step("test", argv, cwd))
    return results


# 慢包报告：从 `go test` 输出里抓 `ok <pkg> <耗时>s`。
_SLOW_PKG_RE = re.compile(r"^ok\s+(\S+)\s+(\d+(?:\.\d+)?)s\s*$", re.MULTILINE)


def slow_packages(output: str, limit: int = 5) -> list[tuple[str, float]]:
    """返回最慢的几个包（按耗时降序）。

    一个测试卡住时，整轮校验会被它拖住好几分钟 —— 把慢包显式列出来，
    就能立刻看出是谁在拖后腿。
    """
    rows = [(pkg, float(sec)) for pkg, sec in _SLOW_PKG_RE.findall(output or "")]
    rows.sort(key=lambda r: r[1], reverse=True)
    return rows[:limit]


def print_tail(text: str, lines: int = 40) -> None:
    rows = text.rstrip().splitlines()
    if not rows:
        return
    for row in rows[-lines:]:
        # 再兜一层：逐行编码，遇到当前控制台编码不了的字符就替换掉，
        # 保证打印失败永远不会中断整个校验流程。
        try:
            print(f"    | {row}")
        except UnicodeEncodeError:
            enc = (getattr(sys.stdout, "encoding", None) or "ascii").lower()
            print(f"    | {row.encode(enc, errors='replace').decode(enc, errors='replace')}")


def print_failure_excerpt(text: str, lines: int = 50) -> None:
    """失败时优先打印包含 --- FAIL / panic 的片段，避免关键信息被尾部截断。"""
    rows = (text or "").rstrip().splitlines()
    for i, row in enumerate(rows):
        if row.startswith("--- FAIL") or row.startswith("panic:") or "--- FAIL:" in row:
            start = max(0, i - 2)
            for item in rows[start:start + lines]:
                try:
                    print(f"    | {item}")
                except UnicodeEncodeError:
                    enc = (getattr(sys.stdout, "encoding", None) or "ascii").lower()
                    print(f"    | {item.encode(enc, errors='replace').decode(enc, errors='replace')}")
            return


def report(res: StepResult, indent: str = "  ") -> None:
    if res.skipped:
        print(f"{indent}{res.name}: SKIP ({res.note})")
        return
    mark = "PASS" if res.ok else "FAIL"
    print(f"{indent}{res.name}: {mark} ({res.seconds:.1f}s)")
    if not res.ok:
        print_failure_excerpt(res.output)
        print_tail(res.output)


def main() -> int:
    ap = argparse.ArgumentParser(
        description="校验双模块：同步 drift + build + vet + test",
    )
    ap.add_argument("--fast", action="store_true", help="跳过测试阶段")
    ap.add_argument("--race", action="store_true", help="测试带 -race（慢）")
    ap.add_argument("--module", choices=["wzai", "root", "both"], default="both",
                    help="只校验指定模块")
    ap.add_argument("--verbose", action="store_true", help="失败时打印更多输出行")
    ap.add_argument("--test-timeout", default="300s",
                    help="单个包的测试超时（默认 300s；一个包卡住会拖住整轮校验）")
    args = ap.parse_args()

    root = repo_root()
    if not have_go():
        print("ERROR: 找不到 go 命令，请先安装 Go 工具链", file=sys.stderr)
        return 2
    if not have_python():
        print("ERROR: 找不到 Python 解释器", file=sys.stderr)
        return 2

    selected = ("wzai", "root") if args.module == "both" else (args.module,)
    do_test = not args.fast

    print(f"仓库根目录: {root}")
    print(f"Go 版本: {subprocess.run(['go', 'version'], stdout=subprocess.PIPE, text=True).stdout.strip()}")
    print(f"模式: module={args.module} test={do_test} race={args.race}")
    print("-" * 72)

    all_ok = True

    # 1) 双模块同步 drift
    if args.module == "both":
        drift = run_drift_check(root)
        report(drift)
        if not drift.ok:
            all_ok = False
            print("\n提示: 运行 `python scripts/sync_agent_core.py` 把 wzai/ 同步到根模块。")
    print("-" * 72)

    # 2) 各模块 build / vet / test —— 串行执行
    for name, rel in MODULES:
        if name not in selected:
            continue
        cwd = (root / rel).resolve()
        print(f"[{name}] {cwd}")
        res = ModuleResult(name=name, cwd=str(cwd))
        res.steps = module_steps(name, cwd, do_test, args.race, args.verbose, args.test_timeout)
        for step in res.steps:
            report(step)
            if not step.ok and step.name == "test":
                print_tail(step.output, 120 if args.verbose else 60)
            if step.ok and step.name == "test":
                slow = slow_packages(step.output)
                if slow:
                    print("  最慢的包: " + ", ".join(f"{pkg} ({sec:.1f}s)" for pkg, sec in slow))
        if not res.ok:
            all_ok = False
        print("-" * 72)

    print("汇总")
    print("-" * 72)
    if all_ok:
        print("全部通过 ✅")
        return 0
    print("存在失败项 ❌")
    return 1


if __name__ == "__main__":
    raise SystemExit(main())
