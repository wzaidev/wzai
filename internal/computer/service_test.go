// 本文件覆盖电脑沙盒的核心行为：输出捕获、禁止列表、允许列表、超时、截断与状态持久化。
package computer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/contracts"
)

// echoCommand 返回一个跨平台的简单回显命令（直接执行模式）。
func echoCommand() string {
	if runtime.GOOS == "windows" {
		return "cmd /c echo hi"
	}
	return "/bin/echo hi"
}

// timeoutCommand 返回一个会长时间阻塞的命令，用于验证超时终止。
func timeoutCommand() string {
	if runtime.GOOS == "windows" {
		return "ping -n 30 127.0.0.1"
	}
	return "sleep 30"
}

// newTestService 构造一个启用了的沙盒服务。
func newTestService(t *testing.T, mutate func(*config.ComputerConfig)) *Service {
	t.Helper()
	cfg := config.ComputerConfig{
		Enabled:        true,
		WorkDir:        filepath.Join(t.TempDir(), "computer"),
		Shell:          "",
		TimeoutSeconds: 30,
		SaveState:      true,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	service := New(cfg)
	require.NoError(t, service.Start(context.Background()))
	t.Cleanup(func() { _ = service.Stop(context.Background()) })
	return service
}

// TestRunCommandCapturesOutput 验证 stdout/stderr/退出码捕获。
func TestRunCommandCapturesOutput(t *testing.T) {
	service := newTestService(t, nil)
	require.True(t, service.Available())

	result, err := service.RunCommand(context.Background(), echoCommand())
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, 0, result.ExitCode)
	require.Equal(t, "hi", strings.TrimSpace(result.Stdout))
	require.Empty(t, strings.TrimSpace(result.Stderr))
	require.False(t, result.Truncated)
}

// TestDenylistRejectsDestructiveCommand 验证破坏性命令在执行前被拒绝。
func TestDenylistRejectsDestructiveCommand(t *testing.T) {
	service := newTestService(t, nil)
	for _, command := range []string{"rm -rf /", "cmd /c del important.txt", "shutdown -h now"} {
		result, err := service.RunCommand(context.Background(), command)
		require.Nil(t, result, command)
		require.Error(t, err, command)
		require.True(t, errors.Is(err, ErrCommandDenied), command)
	}
}

// TestAllowlistLimitsCommands 验证配置允许列表后只放行列表内的命令。
func TestAllowlistLimitsCommands(t *testing.T) {
	service := newTestService(t, nil)
	service.Allowlist = []string{"cmd", "/bin/echo"}

	_, err := service.RunCommand(context.Background(), echoCommand())
	require.NoError(t, err)

	_, err = service.RunCommand(context.Background(), "whoami")
	require.Error(t, err)
	require.True(t, errors.Is(err, ErrCommandDenied))
}

// TestConfiguredAllowlistLimitsNestedCommands 验证 ComputerConfig 经 New 真正进入执行器，
// 而不是仅有一个无法从生产配置触达的 Service 字段。
func TestConfiguredAllowlistLimitsNestedCommands(t *testing.T) {
	service := newTestService(t, func(cfg *config.ComputerConfig) {
		cfg.Allowlist = []string{"cmd", "powershell", "sh", "/bin/echo"}
	})

	_, err := service.RunCommand(context.Background(), echoCommand())
	require.NoError(t, err, "白名单内的简单命令应正常执行")

	nested := "sh -c whoami"
	if runtime.GOOS == "windows" {
		nested = "cmd /c whoami"
	}
	_, err = service.RunCommand(context.Background(), nested)
	require.Error(t, err, "外层 shell 已允许不代表嵌套 whoami 已允许")
	assert.ErrorIs(t, err, ErrCommandDenied)

	_, err = service.RunCommand(context.Background(), echoCommand()+"; whoami")
	require.Error(t, err, "允许列表模式不接受 shell 串联")
	assert.ErrorIs(t, err, ErrCommandDenied)
}

// TestRunCommandTimeout 验证超时会终止进程并返回上下文超时错误。
func TestRunCommandTimeout(t *testing.T) {
	service := newTestService(t, func(cfg *config.ComputerConfig) { cfg.TimeoutSeconds = 1 })
	start := time.Now()
	result, err := service.RunCommand(context.Background(), timeoutCommand())
	elapsed := time.Since(start)
	require.Error(t, err)
	require.True(t, errors.Is(err, context.DeadlineExceeded))
	require.NotNil(t, result, "超时也应返回已捕获的部分结果")
	require.Less(t, elapsed, 15*time.Second)
}

// TestRunCommandTruncatesOutput 验证超出上限的输出被截断。
func TestRunCommandTruncatesOutput(t *testing.T) {
	previous := maxOutputBytes
	maxOutputBytes = 16
	t.Cleanup(func() { maxOutputBytes = previous })

	service := newTestService(t, nil)
	command := "/bin/echo " + strings.Repeat("x", 200)
	if runtime.GOOS == "windows" {
		command = "cmd /c echo " + strings.Repeat("x", 200)
	}
	result, err := service.RunCommand(context.Background(), command)
	require.NoError(t, err)
	require.True(t, result.Truncated)
	require.LessOrEqual(t, len(result.Stdout), 16)
}

// TestStatePersistence 验证 runtime.json 的写入与恢复。
func TestStatePersistence(t *testing.T) {
	cfg := config.ComputerConfig{
		Enabled:        true,
		WorkDir:        filepath.Join(t.TempDir(), "computer"),
		Shell:          "",
		TimeoutSeconds: 30,
		SaveState:      true,
	}
	first := New(cfg)
	require.NoError(t, first.Start(context.Background()))
	_, err := first.RunCommand(context.Background(), echoCommand())
	require.NoError(t, err)
	require.NoError(t, first.Stop(context.Background()))

	stateFile := filepath.Join(first.Root(), "runtime.json")
	_, err = os.Stat(stateFile)
	require.NoError(t, err, "应写出 runtime.json")

	second := New(cfg)
	require.NoError(t, second.Start(context.Background()))
	t.Cleanup(func() { _ = second.Stop(context.Background()) })
	require.Equal(t, int64(1), second.state.CommandCount)
	require.Equal(t, echoCommand(), second.state.LastCommand)
}

// TestRegisterToolsAndFileTools 验证四个沙盒工具的注册与文件操作。
func TestRegisterToolsAndFileTools(t *testing.T) {
	service := newTestService(t, nil)
	registry := newFakeRegistry()
	require.NoError(t, service.RegisterTools(registry))
	require.Len(t, registry.List(), 5)
	for _, name := range []string{"run_command", "read_file", "write_file", "list_dir", "search_files"} {
		_, ok := registry.Get(name)
		require.True(t, ok, name)
	}

	writeTool, _ := registry.Get("write_file")
	_, err := writeTool.Execute(context.Background(), map[string]any{
		"path":    "notes/hello.txt",
		"content": "hello sandbox",
	})
	require.NoError(t, err)

	readTool, _ := registry.Get("read_file")
	raw, err := readTool.Execute(context.Background(), map[string]any{"path": "notes/hello.txt"})
	require.NoError(t, err)
	payload, ok := raw.(map[string]any)
	require.True(t, ok)
	require.Equal(t, "hello sandbox", payload["content"])

	listTool, _ := registry.Get("list_dir")
	raw, err = listTool.Execute(context.Background(), map[string]any{"path": "notes"})
	require.NoError(t, err)
	dirPayload, ok := raw.(map[string]any)
	require.True(t, ok)
	require.Equal(t, 1, dirPayload["total_count"])
	items, ok := dirPayload["items"].([]map[string]any)
	require.True(t, ok)
	require.Len(t, items, 1)
	require.Equal(t, "hello.txt", items[0]["name"])

	runTool, _ := registry.Get("run_command")
	raw, err = runTool.Execute(context.Background(), map[string]any{"command": echoCommand()})
	require.NoError(t, err)
	result, ok := raw.(*Result)
	require.True(t, ok)
	require.Equal(t, "hi", strings.TrimSpace(result.Stdout))
}

// TestToolsRejectPathTraversal 验证工具无法访问工作目录之外。
func TestToolsRejectPathTraversal(t *testing.T) {
	service := newTestService(t, nil)
	registry := newFakeRegistry()
	require.NoError(t, service.RegisterTools(registry))

	writeTool, _ := registry.Get("write_file")
	_, err := writeTool.Execute(context.Background(), map[string]any{
		"path":    "../escape.txt",
		"content": "nope",
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "越界")
}

// TestRunCommandRequiresEnabled 验证未启用时拒绝执行。
func TestRunCommandRequiresEnabled(t *testing.T) {
	service := New(config.ComputerConfig{Enabled: false, WorkDir: t.TempDir()})
	_, err := service.RunCommand(context.Background(), echoCommand())
	require.Error(t, err)
	require.False(t, service.Available())
}

// fakeRegistry 是 contracts.ToolRegistry 的测试实现。
type fakeRegistry struct {
	tools map[string]contracts.Tool
}

func newFakeRegistry() *fakeRegistry {
	return &fakeRegistry{tools: make(map[string]contracts.Tool)}
}

func (r *fakeRegistry) Register(tool contracts.Tool) error {
	r.tools[tool.Name()] = tool
	return nil
}

func (r *fakeRegistry) Unregister(name string) { delete(r.tools, name) }

func (r *fakeRegistry) Get(name string) (contracts.Tool, bool) {
	tool, ok := r.tools[name]
	return tool, ok
}

func (r *fakeRegistry) List() []contracts.Tool {
	tools := make([]contracts.Tool, 0, len(r.tools))
	for _, tool := range r.tools {
		tools = append(tools, tool)
	}
	return tools
}
