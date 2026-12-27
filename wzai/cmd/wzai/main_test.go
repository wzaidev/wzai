package main

// 统一入口（wzai）的命令分派与 core 子命令行为测试。
//
// 关键不变量：
//   - 无参数 / 未知顶层参数必须走宿主启动路径（由注入的 host 回调验证），
//     不能被误当成 help 或 core 子命令；
//   - core 子命令行为与原 maisaka 入口一致：版本输出、帮助、退出码 2、
//     退出码 42 重启语义、--instance-dir 设置 WZAI_INSTANCE_DIR；
//   - core config init/validate 在临时实例目录中可用。

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wzai/wzai/internal/app"
	"github.com/wzai/wzai/internal/config"
	"github.com/wzai/wzai/internal/paths"
	humanagent "github.com/wzai/wzai/pkg/agent"
)

// testInstanceDir 是测试进程使用的临时实例目录，在 TestMain 里设置到环境变量。
var testInstanceDir string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "wzai-cmd-zai-test-")
	if err != nil {
		os.Exit(1)
	}
	testInstanceDir = dir
	_ = os.Setenv(paths.InstanceDirectoryEnv, dir)
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// captureOutput 捕获 fn 写到 stdout 与 stderr 的内容。
func captureOutput(t *testing.T, fn func()) string {
	t.Helper()
	origOut, origErr := os.Stdout, os.Stderr
	outR, outW, err := os.Pipe()
	require.NoError(t, err)
	errR, errW, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout, os.Stderr = outW, errW
	defer func() { os.Stdout, os.Stderr = origOut, origErr }()

	fn()
	require.NoError(t, outW.Close())
	require.NoError(t, errW.Close())
	outData, err := io.ReadAll(outR)
	require.NoError(t, err)
	errData, err := io.ReadAll(errR)
	require.NoError(t, err)
	return string(outData) + string(errData)
}

// failHost 用作注入的宿主：被调用时记录次数并返回固定退出码。
func fakeHost(calls *int, code int) func() int {
	return func() int {
		*calls++
		return code
	}
}

// TestDefaultAndUnknownArgsStartHost 验证无参数与未知顶层参数默认启动宿主。
// 注意：无参数不能被当成 help；未知参数不能被当成未知命令报错。
func TestDefaultAndUnknownArgsStartHost(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"无参数", nil},
		{"空切片", []string{}},
		{"未知参数", []string{"--some-host-flag"}},
		{"拼错的命令", []string{"ruuun"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			var code int
			out := captureOutput(t, func() {
				code = runWith(tc.args, fakeHost(&calls, 7))
			})
			assert.Equal(t, 7, code, "应返回宿主退出码")
			assert.Equal(t, 1, calls, "应恰好启动一次宿主")
			assert.Empty(t, out, "默认启动不应打印 CLI 帮助/未知命令")
		})
	}
}

// TestTopLevelHelpAndVersion 验证顶层 version / help 选项。
func TestTopLevelHelpAndVersion(t *testing.T) {
	cases := []struct {
		name     string
		args     []string
		wantOut  string
		wantCode int
	}{
		{"version", []string{"version"}, "wzai", 0},
		{"--version", []string{"--version"}, "wzai", 0},
		{"-v", []string{"-v"}, "wzai", 0},
		{"help", []string{"help"}, "用法:", 0},
		{"--help", []string{"--help"}, "用法:", 0},
		{"-h", []string{"-h"}, "用法:", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			var code int
			out := captureOutput(t, func() {
				code = runWith(tc.args, fakeHost(&calls, 0))
			})
			assert.Equal(t, tc.wantCode, code)
			assert.Contains(t, out, tc.wantOut)
			assert.Equal(t, 0, calls, "帮助/版本命令不应启动宿主")
		})
	}
}

// TestCoreVersionAndHelp 验证 core version / help 输出。
func TestCoreVersionAndHelp(t *testing.T) {
	cases := []struct {
		name    string
		args    []string
		wantOut []string
	}{
		{"core version", []string{"core", "version"}, []string{"wzai", app.Version}},
		{"core --version", []string{"core", "--version"}, []string{"wzai", app.Version}},
		{"core -v", []string{"core", "-v"}, []string{"wzai", app.Version}},
		{"core help", []string{"core", "help"}, []string{"wzai core", "用法:", "run", "config", "db", "plugin"}},
		{"core --help", []string{"core", "--help"}, []string{"wzai core", "用法:"}},
		{"core 无子命令", []string{"core"}, []string{"wzai core", "用法:"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			var code int
			out := captureOutput(t, func() {
				code = runWith(tc.args, fakeHost(&calls, 0))
			})
			assert.Equal(t, 0, code)
			for _, want := range tc.wantOut {
				assert.Contains(t, out, want)
			}
			assert.Equal(t, 0, calls, "core 命令不应启动宿主")
		})
	}
}

// TestCoreUnknownCommands 验证未知 core 命令/子命令干净失败（退出码 2）。
func TestCoreUnknownCommands(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"未知 core 命令", []string{"core", "不存在"}},
		{"config 缺子命令", []string{"core", "config"}},
		{"config 未知子命令", []string{"core", "config", "nope"}},
		{"db 缺子命令", []string{"core", "db"}},
		{"db 未知子命令", []string{"core", "db", "nope"}},
		{"plugin 缺子命令", []string{"core", "plugin"}},
		{"plugin 未知子命令", []string{"core", "plugin", "nope"}},
		{"instance-dir 缺参数", []string{"core", "--instance-dir"}},
		{"run 未知标志", []string{"core", "run", "--no-such-flag"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			var code int
			_ = captureOutput(t, func() {
				code = runWith(tc.args, fakeHost(&calls, 0))
			})
			assert.Equal(t, 2, code)
			assert.Equal(t, 0, calls)
		})
	}
}

// TestCoreConfigInitAndValidate 验证在临时实例目录中初始化并校验配置。
func TestCoreConfigInitAndValidate(t *testing.T) {
	// 清掉可能存在的配置，确保 init 真的创建文件。
	manager := config.NewManager()
	_ = os.Remove(manager.BotPath())
	_ = os.Remove(manager.ModelPath())

	calls := 0
	var code int
	initOut := captureOutput(t, func() {
		code = runWith([]string{"core", "config", "init"}, fakeHost(&calls, 0))
	})
	require.Equal(t, 0, code, "config init 失败: %s", initOut)
	assert.Contains(t, initOut, "配置已就绪")
	assert.Contains(t, initOut, manager.BotPath())
	assert.Contains(t, initOut, manager.ModelPath())
	assert.FileExists(t, manager.BotPath())
	assert.FileExists(t, manager.ModelPath())
	assert.Contains(t, manager.BotPath(), paths.InstanceRoot())

	validateOut := captureOutput(t, func() {
		code = runWith([]string{"core", "config", "validate"}, fakeHost(&calls, 0))
	})
	assert.Equal(t, 0, code, "config validate 失败: %s", validateOut)
	assert.Contains(t, validateOut, "配置校验通过")
	assert.Equal(t, 0, calls)
}

// TestCoreConfigValidateInvalid 验证坏配置让 config validate 返回非零。
func TestCoreConfigValidateInvalid(t *testing.T) {
	manager := config.NewManager()
	require.NoError(t, os.MkdirAll(filepath.Dir(manager.BotPath()), 0o755))
	origBot, botErr := os.ReadFile(manager.BotPath())
	origModel, modelErr := os.ReadFile(manager.ModelPath())
	t.Cleanup(func() {
		if botErr == nil {
			_ = os.WriteFile(manager.BotPath(), origBot, 0o644)
		} else {
			_ = os.Remove(manager.BotPath())
		}
		if modelErr == nil {
			_ = os.WriteFile(manager.ModelPath(), origModel, 0o644)
		} else {
			_ = os.Remove(manager.ModelPath())
		}
	})

	require.NoError(t, os.WriteFile(manager.BotPath(), []byte("not = [valid toml"), 0o644))
	calls := 0
	var code int
	out := captureOutput(t, func() {
		code = runWith([]string{"core", "config", "validate"}, fakeHost(&calls, 0))
	})
	assert.NotEqual(t, 0, code)
	assert.NotEmpty(t, out)
	assert.Equal(t, 0, calls)
}

// TestCoreInstanceDirEnv 验证 core 级与 run 级 --instance-dir 设置环境变量。
func TestCoreInstanceDirEnv(t *testing.T) {
	origEnv := os.Getenv(paths.InstanceDirectoryEnv)
	t.Cleanup(func() { _ = os.Setenv(paths.InstanceDirectoryEnv, origEnv) })

	// 1) core 级前置选项：wzai core --instance-dir DIR version
	dir1 := filepath.Join(testInstanceDir, "instance-core-level")
	calls := 0
	var code int
	out := captureOutput(t, func() {
		code = runWith([]string{"core", "--instance-dir", dir1, "version"}, fakeHost(&calls, 0))
	})
	assert.Equal(t, 0, code, out)
	assert.Contains(t, out, app.Version)
	assert.Equal(t, dir1, os.Getenv(paths.InstanceDirectoryEnv))

	// 2) --instance-dir=DIR 等号形式
	dir2 := filepath.Join(testInstanceDir, "instance-eq")
	captureOutput(t, func() {
		code = runWith([]string{"core", "--instance-dir=" + dir2, "version"}, fakeHost(&calls, 0))
	})
	assert.Equal(t, 0, code)
	assert.Equal(t, dir2, os.Getenv(paths.InstanceDirectoryEnv))

	// 3) run 子命令自身标志：wzai core run --instance-dir DIR
	// 替换系统启动函数，避免真的启动长驻服务。
	origRun := coreSystemRun
	coreSystemRun = func() error { return nil }
	t.Cleanup(func() { coreSystemRun = origRun })

	dir3 := filepath.Join(testInstanceDir, "instance-run-level")
	captureOutput(t, func() {
		code = runWith([]string{"core", "run", "--instance-dir", dir3}, fakeHost(&calls, 0))
	})
	assert.Equal(t, 0, code)
	assert.Equal(t, dir3, os.Getenv(paths.InstanceDirectoryEnv))
}

// TestCoreRunExitCodes 验证 core run 的错误与退出码 42 重启语义。
func TestCoreRunExitCodes(t *testing.T) {
	origRun := coreSystemRun
	origRestart := coreSelfRestart
	t.Cleanup(func() {
		coreSystemRun = origRun
		coreSelfRestart = origRestart
	})

	// 普通失败 -> 1
	coreSystemRun = func() error { return errors.New("boom") }
	var code int
	out := captureOutput(t, func() {
		code = runWith([]string{"core", "run"}, fakeHost(nil, 0))
	})
	assert.Equal(t, 1, code)
	assert.Contains(t, out, "运行失败")

	// 重启请求 + 重启成功 -> 42
	coreSystemRun = func() error { return app.ErrRestartRequested }
	restartCalls := 0
	coreSelfRestart = func() error { restartCalls++; return nil }
	out = captureOutput(t, func() {
		code = runWith([]string{"core", "run"}, fakeHost(nil, 0))
	})
	assert.Equal(t, restartExitCode, code)
	assert.Equal(t, 42, code)
	assert.Equal(t, 1, restartCalls)
	assert.Contains(t, out, "42")

	// 重启请求 + 重启失败 -> 1
	coreSelfRestart = func() error { return errors.New("spawn failed") }
	out = captureOutput(t, func() {
		code = runWith([]string{"core", "run"}, fakeHost(nil, 0))
	})
	assert.Equal(t, 1, code)
	assert.Contains(t, out, "重启失败")
}

// fakeHostRuntime 是 runHost 可注入的假宿主运行时。
type fakeHostRuntime struct {
	services    map[string]any
	stopReasons []string
	done        chan struct{}
}

func (f *fakeHostRuntime) GetService(name string) (any, bool) {
	v, ok := f.services[name]
	return v, ok
}

func (f *fakeHostRuntime) Stop(reason string) {
	f.stopReasons = append(f.stopReasons, reason)
}

func (f *fakeHostRuntime) Done() <-chan struct{} {
	if f.done == nil {
		f.done = make(chan struct{})
	}
	return f.done
}

type fakeHumanService struct {
	running bool
}

func (f fakeHumanService) Status() humanagent.Status {
	return humanagent.Status{Running: f.running, Instance: "fake-instance"}
}

// TestRunHostFailsWhenHumanUnavailable 验证宿主启动后若 human 服务缺失或未运行，
// 会关闭运行时、向 stderr 输出错误并返回非零退出码。
func TestRunHostFailsWhenHumanUnavailable(t *testing.T) {
	origStart := startHost
	origRestart := hostSelfRestart
	t.Cleanup(func() {
		startHost = origStart
		hostSelfRestart = origRestart
	})
	restartCalls := 0
	hostSelfRestart = func() error { restartCalls++; return nil }

	t.Run("服务缺失", func(t *testing.T) {
		fake := &fakeHostRuntime{services: map[string]any{}}
		startHost = func(cwd string, onRestart func(string)) (hostRuntime, error) {
			return fake, nil
		}
		var code int
		out := captureOutput(t, func() { code = runHost() })
		assert.Equal(t, 1, code)
		assert.Contains(t, out, "human 核心插件未启动")
		assert.Contains(t, out, "wzai core run")
		assert.Equal(t, []string{"human unavailable"}, fake.stopReasons, "失败时必须关闭运行时")
		assert.Equal(t, 0, restartCalls)
	})

	t.Run("内核未运行", func(t *testing.T) {
		fake := &fakeHostRuntime{services: map[string]any{"human": fakeHumanService{running: false}}}
		startHost = func(cwd string, onRestart func(string)) (hostRuntime, error) {
			return fake, nil
		}
		var code int
		out := captureOutput(t, func() { code = runHost() })
		assert.Equal(t, 1, code)
		assert.Contains(t, out, "human 核心插件未运行")
		assert.Equal(t, []string{"human unavailable"}, fake.stopReasons, "失败时必须关闭运行时")
		assert.Equal(t, 0, restartCalls)
	})
}

// TestRunHostRestartHook 验证 OnRestart 会真正停止宿主、尝试 selfRestart，
// 并返回 CLI 约定的退出码 42（重启失败返回 1）。
func TestRunHostRestartHook(t *testing.T) {
	origStart := startHost
	origRestart := hostSelfRestart
	t.Cleanup(func() {
		startHost = origStart
		hostSelfRestart = origRestart
	})

	newRunningHost := func(onRestart func(string)) *fakeHostRuntime {
		return &fakeHostRuntime{
			services: map[string]any{"human": fakeHumanService{running: true}},
		}
	}

	t.Run("重启成功返回42", func(t *testing.T) {
		fake := newRunningHost(nil)
		startHost = func(cwd string, onRestart func(string)) (hostRuntime, error) {
			onRestart("test-restart")
			return fake, nil
		}
		restartCalls := 0
		hostSelfRestart = func() error { restartCalls++; return nil }
		var code int
		_ = captureOutput(t, func() { code = runHost() })
		assert.Equal(t, restartExitCode, code)
		assert.Equal(t, 42, code)
		assert.Equal(t, 1, restartCalls)
		assert.Equal(t, []string{"restart"}, fake.stopReasons, "重启前必须停止宿主")
	})

	t.Run("重启失败返回1", func(t *testing.T) {
		fake := newRunningHost(nil)
		startHost = func(cwd string, onRestart func(string)) (hostRuntime, error) {
			onRestart("test-restart")
			return fake, nil
		}
		restartCalls := 0
		hostSelfRestart = func() error { restartCalls++; return errors.New("spawn failed") }
		var code int
		var out string
		out = captureOutput(t, func() { code = runHost() })
		assert.Equal(t, 1, code)
		assert.Equal(t, 1, restartCalls)
		assert.Contains(t, out, "重启失败")
		assert.Equal(t, []string{"restart"}, fake.stopReasons)
	})

	t.Run("正常DONE返回0", func(t *testing.T) {
		done := make(chan struct{})
		close(done)
		fake := &fakeHostRuntime{
			services: map[string]any{"human": fakeHumanService{running: true}},
			done:     done,
		}
		startHost = func(cwd string, onRestart func(string)) (hostRuntime, error) {
			return fake, nil
		}
		restartCalls := 0
		hostSelfRestart = func() error { restartCalls++; return nil }
		var code int
		_ = captureOutput(t, func() { code = runHost() })
		assert.Equal(t, 0, code)
		assert.Equal(t, 0, restartCalls)
		assert.Empty(t, fake.stopReasons)
	})
}

// TestUsageListsCoreCommands 验证顶层帮助列出默认启动与 core 入口。
func TestUsageListsCoreCommands(t *testing.T) {
	out := captureOutput(t, func() { usage() })
	require.NotEmpty(t, out)
	assert.Contains(t, out, "用法:")
	assert.Contains(t, out, binaryName()+" core")
	assert.Contains(t, out, binaryName()+" version")
	assert.Contains(t, out, binaryName()+" help")

	coreOut := captureOutput(t, func() { coreUsage() })
	for _, cmd := range []string{"run", "version", "config", "db", "plugin", "help"} {
		assert.Contains(t, coreOut, coreBinaryName()+" "+cmd,
			"core 帮助应列出子命令 %q", cmd)
	}
}
