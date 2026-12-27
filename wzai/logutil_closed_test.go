package wzai

// 「关停之后不再创建文件」的回归测试。
//
// 背景：关停时 `dailyFileHandler.Close()` 会关掉登记器里所有文件，
// 但**没有阻止之后的日志再次创建文件** ——
// 关停之后只要还有一条日志（后台 goroutine 的收尾日志、晚到的请求日志），
// `ensureLocked` 就会先用 O_CREATE **在磁盘上建出一个空文件**，
// 再因为登记失败把它关掉。
//
// 后果不是「多了一个空文件」这么轻：
//   - Windows 上 `t.TempDir()` 的清理会失败（目录非空）⇒ **测试偶发失败**；
//   - 生产上意味着「已经停止」的运行时仍在往磁盘上写东西。
//
// 所以这里钉住两条不变量：
//   1. 登记器关闭后，日志处理器**不得再创建任何文件**；
//   2. 运行时关停后，再写日志**不得**把日志目录重新建出来。

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestClosedLogHandlerDoesNotCreateFiles 验证关闭后的日志处理器不再创建文件。
func TestClosedLogHandlerDoesNotCreateFiles(t *testing.T) {
	dir := t.TempDir()
	h := newDailyFileLogger(dir, nil)
	// 先关停 —— 此时磁盘上还没有任何文件。
	h.Close()

	// 关停之后仍然来一条日志。
	rec := slog.NewRecord(time.Now(), slog.LevelInfo, "late log", 0)
	if err := h.Handle(context.Background(), rec); err != nil {
		t.Fatalf("关停后写日志不应返回错误: %v", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读取日志目录失败: %v", err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("关停后仍创建了文件: %v", names)
	}
}

// TestRuntimeStopDoesNotRecreateLogDir 验证运行时关停后日志目录不会被重新建出来。
//
// 复现的是真实故障链：临时目录清理把日志目录删掉 →
// 关停后仍在跑的后台 goroutine 写了一条日志 → 日志文件被重新创建 →
// 目录又「非空」了，清理失败。
func TestRuntimeStopDoesNotRecreateLogDir(t *testing.T) {
	dir := t.TempDir()
	rt, err := Start(Options{CWD: dir})
	if err != nil {
		t.Fatalf("启动运行时失败: %v", err)
	}
	rt.Stop("test")

	logsDir := filepath.Join(dir, "logs")
	// 模拟「临时目录清理」：把日志目录整个删掉。
	if err := os.RemoveAll(logsDir); err != nil {
		t.Fatalf("删除日志目录失败: %v", err)
	}

	// 关停之后再写一条日志（模拟后台 goroutine 的收尾日志）。
	rt.logger.Info("关停之后的日志")

	if _, err := os.Stat(logsDir); !os.IsNotExist(err) {
		entries, _ := os.ReadDir(logsDir)
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("关停后仍重建了日志目录: %v", names)
	}
}
