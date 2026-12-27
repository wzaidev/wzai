package logger

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/paths"
)

// TestLogFileNameIsWzai 确认日志文件名常量就是 wzai.log。
//
// internal/webui 的"最近日志"读的是同一个文件：两边名字必须一致，
// 否则 WebUI 面板会读不到刚写出来的日志。
func TestLogFileNameIsWzai(t *testing.T) {
	assert.Equal(t, "wzai.log", LogFileName, "日志文件名常量必须是 wzai.log")
	assert.NotEqual(t, "maibot.log", LogFileName, "日志文件名不得再带旧品牌名")
	assert.NotContains(t, strings.ToLower(LogFileName), "maibot")
	assert.Equal(t, "wzai.log", filepath.Base(LogFileName), "文件名不应带目录前缀")
}

// TestLoggerWritesToTheWzaiLogFile 确认：写一条日志后，落盘的是 logs/wzai.log，
// 内容里能看到这条日志；同一目录里不会再凭空多出一个 maibot.log。
func TestLoggerWritesToTheWzaiLogFile(t *testing.T) {
	// 接管并恢复 logger 的全局状态（复用同包已有的 helper）。
	setupConsole(t)

	// 把实例目录指向临时目录，日志不会写进源码树。
	dir := t.TempDir()
	t.Setenv(paths.InstanceDirectoryEnv, dir)

	// 兜底清理：万一中途失败，文件句柄也会被关掉。
	t.Cleanup(Shutdown)

	logsDir := paths.Logs()

	require.NoError(t, Initialize(Options{
		ConsoleLevel: LevelCritical,
		FileLevel:    LevelInfo,
		Color:        false,
	}))

	const marker = "hello-wzai-log-file"
	Get("test").Info(marker)
	Flush()

	// 写出来的文件必须是 wzai.log，且包含刚写的那条日志。
	logPath := filepath.Join(logsDir, LogFileName)
	data, err := os.ReadFile(logPath)
	require.NoError(t, err, "日志必须写到 %s", logPath)
	assert.Contains(t, string(data), marker, "日志文件必须包含刚写入的内容")

	// 目录里不得再出现旧品牌名的日志文件。
	entries, err := os.ReadDir(logsDir)
	require.NoError(t, err)
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	assert.NotContains(t, names, "maibot.log", "不得新建 maibot.log")
	assert.Contains(t, names, LogFileName, "必须写出 wzai.log")

	// 主动关掉文件句柄：Windows 上文件被占用会让 t.TempDir() 回收目录失败。
	// 这里显式关闭而不是只依赖 t.Cleanup 的执行顺序。
	Shutdown()
}
