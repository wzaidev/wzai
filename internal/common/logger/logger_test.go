package logger

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setupConsole 把终端输出重定向到缓冲区，并在测试结束后恢复全局状态。
func setupConsole(t *testing.T) *bytes.Buffer {
	t.Helper()
	buf := &bytes.Buffer{}

	mu.Lock()
	prevOut, prevConsoleLvl, prevFileLvl := consoleOut, consoleLvl, fileLvl
	prevColor, prevWriter := colorOn, fileWriter
	consoleOut = buf
	consoleLvl = LevelDebug
	fileLvl = LevelCritical
	colorOn = false
	fileWriter = nil
	mu.Unlock()

	t.Cleanup(func() {
		mu.Lock()
		consoleOut, consoleLvl, fileLvl = prevOut, prevConsoleLvl, prevFileLvl
		colorOn, fileWriter = prevColor, prevWriter
		mu.Unlock()
	})
	return buf
}

// TestLevelFiltering 覆盖终端级别过滤与模块别名。
func TestLevelFiltering(t *testing.T) {
	buf := setupConsole(t)
	SetLevels(LevelWarning, LevelCritical)

	log := Get("llm")
	log.Debug("debug-msg")
	log.Info("info-msg")
	require.Empty(t, buf.String(), "低于阈值的日志不应输出")

	log.Warn("warn-msg")
	out := buf.String()
	assert.Contains(t, out, "WARNING")
	assert.Contains(t, out, "warn-msg")
	assert.Contains(t, out, "模型", "模块别名应生效")
	assert.NotContains(t, out, "info-msg")

	buf.Reset()
	log.Error("error-msg")
	assert.Contains(t, buf.String(), "ERROR")
	assert.Contains(t, buf.String(), "error-msg")

	buf.Reset()
	log.Critical("critical-msg")
	assert.Contains(t, buf.String(), "CRITICAL")
}

// TestSetLevels 覆盖运行期级别调整。
func TestSetLevels(t *testing.T) {
	buf := setupConsole(t)
	SetLevels(LevelError, LevelCritical)

	Get("m").Info("info")
	require.Empty(t, buf.String())

	Get("m").Error("err")
	assert.Contains(t, buf.String(), "err")
}

// TestSubscribeUnsubscribe 覆盖日志订阅与取消订阅。
func TestSubscribeUnsubscribe(t *testing.T) {
	setupConsole(t)
	SetLevels(LevelDebug, LevelCritical)

	var got []Entry
	cancel := Subscribe(func(e Entry) { got = append(got, e) })

	Get("mod").Info("one")
	cancel()
	Get("mod").Info("two")

	require.Len(t, got, 1)
	assert.Equal(t, "one", got[0].Message)
	assert.Equal(t, "mod", got[0].Module)
	assert.Equal(t, "INFO", got[0].Level)
	assert.False(t, got[0].Time.IsZero())
}

// TestEntryJSON 覆盖日志条目的 JSON 字段。
func TestEntryJSON(t *testing.T) {
	ts := time.Date(2025, 5, 6, 7, 8, 9, 0, time.UTC)
	e := Entry{Time: ts, Level: "INFO", Module: "mod", Message: "hi"}

	var decoded map[string]any
	require.NoError(t, json.Unmarshal([]byte(EntryJSON(e)), &decoded))
	assert.Len(t, decoded, 4)
	assert.Equal(t, "INFO", decoded["level"])
	assert.Equal(t, "mod", decoded["module"])
	assert.Equal(t, "hi", decoded["message"])
	assert.NotEmpty(t, decoded["time"])
}

// TestRotatingWriterRotation 覆盖小阈值下的文件轮转与备份。
func TestRotatingWriterRotation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")

	w, err := newRotatingWriter(path, 10, 3)
	require.NoError(t, err)
	defer func() { _ = w.Close() }()

	w.WriteString("12345")
	w.WriteString("67890") // 达到 10 字节，触发轮转

	backup, err := os.ReadFile(path + ".1")
	require.NoError(t, err)
	assert.Equal(t, "1234567890", string(backup))

	w.WriteString("abc")
	require.NoError(t, w.Flush())
	current, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "abc", string(current))

	// 再次触发轮转：旧 .1 应移动到 .2。
	w.WriteString("0123456789")
	require.NoError(t, w.Flush())

	backup1, err := os.ReadFile(path + ".1")
	require.NoError(t, err)
	assert.Equal(t, "abc0123456789", string(backup1))

	backup2, err := os.ReadFile(path + ".2")
	require.NoError(t, err)
	assert.Equal(t, "1234567890", string(backup2))
}
