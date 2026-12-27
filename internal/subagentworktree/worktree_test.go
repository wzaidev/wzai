package subagentworktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func gitAvailable(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("需要 git 才能测试 worktree 隔离")
	}
}

func runGitCommand(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %s 失败：%s", strings.Join(args, " "), out)
	return string(out)
}

// newGitRepo 建立一个带初始提交的临时仓库，返回仓库根目录。
func newGitRepo(t *testing.T) string {
	t.Helper()
	gitAvailable(t)
	dir := t.TempDir()
	runGitCommand(t, dir, "init", "--initial-branch=main")
	runGitCommand(t, dir, "config", "user.name", "wzai-test")
	runGitCommand(t, dir, "config", "user.email", "wzai-test@example.com")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("base\n"), 0o644))
	runGitCommand(t, dir, "add", "README.md")
	runGitCommand(t, dir, "commit", "-m", "base")
	return dir
}

func branchName(t *testing.T, worktree string) string {
	t.Helper()
	return strings.TrimSpace(runGitCommand(t, worktree, "rev-parse", "--abbrev-ref", "HEAD"))
}

func repoStatus(t *testing.T, dir string) string {
	t.Helper()
	return runGitCommand(t, dir, "status", "--porcelain", "--untracked-files=normal")
}

func TestCreateRejectsNonRepositoryExplicitly(t *testing.T) {
	parent := t.TempDir()
	store := t.TempDir()
	_, err := Create(context.Background(), parent, store, "task/one")
	require.ErrorIs(t, err, ErrNotRepository)
}

func TestCreateRejectsUnbornRepositoryExplicitly(t *testing.T) {
	gitAvailable(t)
	parent := t.TempDir()
	runGitCommand(t, parent, "init")
	store := t.TempDir()
	_, err := Create(context.Background(), parent, store, "task")
	require.ErrorIs(t, err, ErrUnbornRepository)
}

func TestCreateMakesTrulyIsolatedWorktree(t *testing.T) {
	parent := newGitRepo(t)
	store := t.TempDir()
	info, err := Create(context.Background(), parent, store, "task/one")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = FinalizeWith(context.Background(), *info, true, DefaultExecutor())
	})

	assert.DirExists(t, info.Path)
	assert.NotEqual(t, parent, info.Path)
	// Windows 上 t.TempDir() 可能返回 8.3 短路径，而 Git 返回长路径；按文件身份比较而不是字符串。
	parentInfo, statErr := os.Stat(parent)
	require.NoError(t, statErr)
	repoRootInfo, statErr := os.Stat(info.RepoRoot)
	require.NoError(t, statErr)
	assert.True(t, os.SameFile(parentInfo, repoRootInfo), "RepoRoot 应指向原始仓库：%q != %q", parent, info.RepoRoot)
	assert.NotContains(t, info.BaseCommit, "\n", "基准提交必须去除 Git 输出换行，否则后续 rev-list 会失效")
	assert.True(t, strings.HasPrefix(branchName(t, info.Path), "wzai-subagent/"))
	assert.FileExists(t, filepath.Join(info.Path, "README.md"), "worktree 应包含仓库基准内容")
}

func TestCreateSanitizesTaskIDAndBlocksTraversal(t *testing.T) {
	parent := newGitRepo(t)
	store := t.TempDir()
	info, err := Create(context.Background(), parent, store, "../evil task")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = FinalizeWith(context.Background(), *info, true, DefaultExecutor())
	})

	rel, err := filepath.Rel(store, info.ServiceRoot)
	require.NoError(t, err)
	assert.False(t, strings.HasPrefix(rel, ".."), "worktree 不得写到 storeRoot 之外：%s", rel)
}

func TestFinalizePrunesEmptyWorktree(t *testing.T) {
	parent := newGitRepo(t)
	store := t.TempDir()
	info, err := Create(context.Background(), parent, store, "empty-task")
	require.NoError(t, err)

	result, err := Finalize(context.Background(), *info)
	t.Logf("prune result=%+v note=%s", result, result.Note)
	require.NoError(t, err)
	assert.True(t, result.Pruned)
	assert.Equal(t, 0, result.Commits)
	assert.False(t, result.Dirty)
	assert.NoDirExists(t, info.Path)
	assert.NotContains(t, runGitCommand(t, parent, "branch", "--list", info.Branch), "wzai-subagent/", "空分支也应删除")
}

func TestFinalizePreservesCommittedWorkOnBranch(t *testing.T) {
	parent := newGitRepo(t)
	store := t.TempDir()
	info, err := Create(context.Background(), parent, store, "committed-task")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(info.ServiceRoot) })

	require.NoError(t, os.WriteFile(filepath.Join(info.Path, "committed.txt"), []byte("subagent work\n"), 0o644))
	runGitCommand(t, info.Path, "add", "committed.txt")
	runGitCommand(t, info.Path, "commit", "-m", "subagent commit")

	result, err := Finalize(context.Background(), *info)
	t.Logf("committed result=%+v note=%s", result, result.Note)
	require.NoError(t, err)
	assert.Equal(t, 1, result.Commits)
	assert.False(t, result.Pruned)
	assert.DirExists(t, info.Path)
	assert.NotEmpty(t, result.Note)
	assert.Contains(t, result.Note, info.Branch)
	assert.Contains(t, runGitCommand(t, parent, "branch", "--list", info.Branch), "wzai-subagent/")
	assert.Empty(t, repoStatus(t, parent), "主工作区不得被子代理改动污染")
}

func TestFinalizeArchivesUncommittedChangesWithoutAutoApply(t *testing.T) {
	parent := newGitRepo(t)
	store := t.TempDir()
	info, err := Create(context.Background(), parent, store, "dirty-task")
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(filepath.Join(info.Path, "dirty.txt"), []byte("uncommitted secret-free text\n"), 0o644))
	result, err := Finalize(context.Background(), *info)
	t.Logf("dirty result=%+v note=%s", result, result.Note)
	require.NoError(t, err)

	assert.True(t, result.Dirty)
	assert.False(t, result.Pruned)
	assert.DirExists(t, info.Path)
	require.NotEmpty(t, result.PatchPath)
	patch, err := os.ReadFile(result.PatchPath)
	require.NoError(t, err)
	assert.Contains(t, string(patch), "uncommitted secret-free text")
	assert.Contains(t, result.Note, "git apply")
	assert.Empty(t, repoStatus(t, parent), "补丁只归档，不得自动改写主工作区")
}

func TestFinalizeKeepsWorktreeWhenInspectionFails(t *testing.T) {
	parent := newGitRepo(t)
	store := t.TempDir()
	info, err := Create(context.Background(), parent, store, "inspection-task")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = FinalizeWith(context.Background(), *info, true, DefaultExecutor())
	})

	failing := failingExecutor{inner: DefaultExecutor(), failArgs: []string{"status"}}
	result, err := FinalizeWith(context.Background(), *info, true, failing)
	require.NoError(t, err)
	assert.True(t, result.InspectionFailed)
	assert.False(t, result.Pruned)
	assert.DirExists(t, info.Path)
	assert.Contains(t, result.Note, "保留")
}

// failingExecutor 模拟一个探测失败；Git 命令失败绝不能被误读为“没有工作”。
type failingExecutor struct {
	inner    Executor
	failArgs []string
}

func (f failingExecutor) Run(ctx context.Context, cwd string, args []string) (string, error) {
	for _, needle := range f.failArgs {
		for _, arg := range args {
			if arg == needle {
				return "", fmt.Errorf("forced %s probe failure", needle)
			}
		}
	}
	return f.inner.Run(ctx, cwd, args)
}

// TestFinalizeWithoutRunnerStillFailsClosedForMalformedInfo 覆盖信息损坏时保留分支。
func TestFinalizeWithoutRunnerStillFailsClosedForMalformedInfo(t *testing.T) {
	info := Info{Path: filepath.Join(t.TempDir(), "missing"), Branch: "wzai-subagent/broken"}
	result, err := Finalize(context.Background(), info)
	require.NoError(t, err)
	assert.True(t, result.InspectionFailed)
	assert.False(t, result.Pruned)
	assert.NotEmpty(t, result.Note)
}

func TestUnboundErrorValuesStayComparable(t *testing.T) {
	assert.True(t, errors.Is(ErrNotRepository, ErrNotRepository))
	assert.True(t, errors.Is(ErrUnbornRepository, ErrUnbornRepository))
}
