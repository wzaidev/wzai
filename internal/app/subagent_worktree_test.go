package app

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/computer"
	"github.com/maibot/maibot/internal/config"
)

func gitCommand(t *testing.T, dir string, args ...string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("需要 git 才能测试子代理 worktree 隔离")
	}
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %s 失败：%s", strings.Join(args, " "), out)
	return string(out)
}

// newSubagentWorktreeRepo 建立一个带初始提交的临时 Git 仓库。
func newSubagentWorktreeRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gitCommand(t, dir, "init", "--initial-branch=main")
	gitCommand(t, dir, "config", "user.name", "wzai-test")
	gitCommand(t, dir, "config", "user.email", "wzai-test@example.com")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("base\n"), 0o644))
	gitCommand(t, dir, "add", "README.md")
	gitCommand(t, dir, "commit", "-m", "base")
	return dir
}

// newWorktreeWiring 构造带配置与主电脑服务的最小 wiring。
func newWorktreeWiring(t *testing.T, parent string, isolation bool) *wiring {
	t.Helper()
	dir := t.TempDir()
	cfgMgr := config.NewManagerWithPaths(
		filepath.Join(dir, "bot_config.toml"),
		filepath.Join(dir, "model_config.toml"),
	)
	_, err := cfgMgr.Load()
	require.NoError(t, err)
	cfg := cfgMgr.Config()
	cfg.Capabilities.SubAgentWorktreeIsolation = isolation
	cfg.Computer.Enabled = true
	cfg.Computer.SaveState = false
	cfg.Computer.WorkDir = parent // 主沙盒工作区，方便非 Git 降级路径测试

	mainSvc := computer.New(cfg.Computer)
	require.NoError(t, mainSvc.Start(context.Background()))
	t.Cleanup(func() { _ = mainSvc.Stop(context.Background()) })

	return &wiring{
		cfg:         cfgMgr,
		computerSvc: mainSvc,
		log:         logger.Get("test.subagent-worktree"),
	}
}

// TestWorktreeIsolationDisabledByDefault 验证配置开关默认关闭且不改工作区。
func TestWorktreeIsolationDisabledByDefault(t *testing.T) {
	parent := newSubagentWorktreeRepo(t)
	w := newWorktreeWiring(t, parent, false)
	assert.Nil(t, w.subagentWorktreeIsolation(), "默认必须退回共享工作区")

	session, err := w.subagentWorktreeIsolation().prepare(context.Background(), "disabled")
	require.NoError(t, err)
	assert.Nil(t, session)
}

// TestWorktreeIsolationPreparesIndependentComputerWorkspace 验证工具工作区真的指向 worktree。
func TestWorktreeIsolationPreparesIndependentComputerWorkspace(t *testing.T) {
	parent := newSubagentWorktreeRepo(t)
	w := newWorktreeWiring(t, parent, true)
	controller := w.subagentWorktreeIsolation()
	require.NotNil(t, controller)

	session, err := controller.prepare(context.Background(), "subagent task")
	require.NoError(t, err)
	require.NotNil(t, session)
	t.Cleanup(func() {
		_, _ = session.finish()
	})

	require.NotNil(t, session.info)
	assert.Equal(t, session.info.Path, session.svc.Workspace(), "电脑工具工作区必须等于 worktree")
	assert.NotEqual(t, parent, session.info.Path)
	assert.Contains(t, session.tools, "write_file")
	assert.Contains(t, session.tools, "run_command")

	writeTool := session.tools["write_file"]
	_, err = writeTool.Execute(context.Background(), map[string]any{
		"path":    "isolated.txt",
		"content": "subagent work\n",
	})
	require.NoError(t, err)

	assert.FileExists(t, filepath.Join(session.info.Path, "isolated.txt"))
	_, statErr := os.Stat(filepath.Join(parent, "isolated.txt"))
	assert.True(t, os.IsNotExist(statErr), "文件不得写入主工作区")
	assert.Empty(t, strings.TrimSpace(gitCommand(t, parent, "status", "--porcelain", "--untracked-files=normal")))

	note, err := session.finish()
	require.NoError(t, err)
	require.NotEmpty(t, note)
	assert.Contains(t, note, "changes.patch")
	assert.Contains(t, note, "git apply")
	assert.DirExists(t, session.info.Path, "有未提交改动时必须保留现场")
	assert.Empty(t, strings.TrimSpace(gitCommand(t, parent, "status", "--porcelain", "--untracked-files=normal")), "归档不得自动 apply")
}

// TestWorktreeIsolationExplicitlyDegradesOutsideGit 验证非 Git 工作区返回明确降级而非报错。
func TestWorktreeIsolationExplicitlyDegradesOutsideGit(t *testing.T) {
	parent := t.TempDir()
	w := newWorktreeWiring(t, parent, true)
	controller := w.subagentWorktreeIsolation()
	require.NotNil(t, controller)

	session, err := controller.prepare(context.Background(), "outside-git")
	require.NoError(t, err)
	assert.Nil(t, session, "非 Git 工作区应显式降级到共享工作区")
}
