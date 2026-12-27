// Package subagentworktree 提供可选的 Git worktree 隔离。
//
// 语义对齐 Hermes delegation.worktree_isolation，并显式定义“改动怎么回主工作区”：
//   - 每个 subagent 使用独立分支；不自动合并、不改主工作区；
//   - 无提交且干净 ⇒ 自动移除 worktree 与分支；
//   - 有提交 ⇒ 保留专用分支，父代理审查/合并；
//   - 有未提交改动 ⇒ 生成补丁并保留 worktree；
//   - 检测失败 ⇒ 保留 worktree 与分支，绝不按“没有工作”处理。
//
// 隔离是 opt-in；不在 Git 仓库或 unborn HEAD 时返回明确错误，调用方据此显式降级。
package subagentworktree

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// 预期失败：调用方据此明确降级，而不是当成“没有仓库所以没有问题”。
var (
	// ErrNotRepository 表示 parentWorkspace 不在 Git work tree 中。
	ErrNotRepository = errors.New("subagent worktree: parent directory is not a git repository")
	// ErrUnbornRepository 表示仓库没有任何提交，无法建立 worktree 基线。
	ErrUnbornRepository = errors.New("subagent worktree: repository has no commits")
)

// Info 是一个已创建的隔离工作区。
type Info struct {
	// Path 是 worktree 里的代码目录（subagent 的工具工作区应设为这里）。
	Path string
	// ServiceRoot 是 worktree 根的父目录，供电脑沙盒作为 WorkDir 使用。
	ServiceRoot string
	// Branch 是本次 subagent 的专用分支。
	Branch string
	// RepoRoot 是 parentWorkspace 解析出的 Git 顶层目录。
	RepoRoot string
	// BaseCommit 是创建 worktree 时的基准提交。
	BaseCommit string
}

// Result 是子代理结束时对 worktree 的检测结果。
type Result struct {
	// Commits 是 BaseCommit 之后子代理分支上的提交数。
	Commits int
	// Dirty 表示有未提交改动（含未跟踪文件；skip-worktree 另做探测）。
	Dirty bool
	// Pruned 表示“确认无工作”且已删除 worktree/分支。
	Pruned bool
	// PatchPath 是未提交改动的归档补丁；有改动时填写。
	PatchPath string
	// InspectionFailed 表示探测失败，保留现场，不能假定“无改动”。
	InspectionFailed bool
	// Note 给父代理/模型看的处理说明。
	Note string
}

// Executor 是 Git 命令执行接缝；测试可注入失败。
type Executor interface {
	Run(ctx context.Context, cwd string, args []string) (stdout string, err error)
}

type defaultExecutor struct{}

// DefaultExecutor 返回生产 Git 执行器。
func DefaultExecutor() Executor { return defaultExecutor{} }

const (
	// gitTimeout 是单条 Git 命令的有界超时。
	gitTimeout = 30 * time.Second
	// maxProbeOutput 限制探测输出，防止坏仓库或异常过滤器把内存撑爆。
	maxProbeOutput = 64 * 1024
	// maxPatchBytes 是未提交改动补丁的硬上限；超过则保留现场并要求人工处理。
	maxPatchBytes = 16 * 1024 * 1024
)

// safeID 只允许安全路径字符，防止 task id 变成路径穿越。
var unsafeIDChars = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// sanitizeID 归一化任务 id；空 id 用时间戳兜底。
func sanitizeID(id string) string {
	id = unsafeIDChars.ReplaceAllString(strings.TrimSpace(id), "-")
	id = strings.Trim(id, "-._")
	if len(id) > 64 {
		id = id[:64]
	}
	if id == "" || id == "." || id == ".." {
		id = fmt.Sprintf("task-%d", time.Now().UnixNano())
	}
	return id
}

// Run 执行有界、非交互的 Git 命令。
func (defaultExecutor) Run(ctx context.Context, cwd string, args []string) (string, error) {
	runCtx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "git", args...)
	cmd.Dir = cwd
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"LC_ALL=C",
		"LANG=C",
	)
	var stdout strings.Builder
	stdout.Grow(4096)
	var stderr strings.Builder
	cmd.Stdout = &limitedWriter{dst: &stdout, limit: maxProbeOutput}
	cmd.Stderr = &limitedWriter{dst: &stderr, limit: maxProbeOutput}
	if err := cmd.Run(); err != nil {
		if runCtx.Err() != nil {
			return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), runCtx.Err())
		}
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			return "", fmt.Errorf("git %s: %s: %w", strings.Join(args, " "), detail, err)
		}
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return stdout.String(), nil
}

// limitedWriter 到达上限后返回错误，避免探测输出无界增长。
type limitedWriter struct {
	dst   *strings.Builder
	limit int
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	if w.dst.Len()+len(p) > w.limit {
		remaining := w.limit - w.dst.Len()
		if remaining > 0 {
			_, _ = w.dst.Write(p[:remaining])
		}
		return len(p), errors.New("git output limit exceeded")
	}
	return w.dst.Write(p)
}

// Create 为一个子代理创建独立 worktree；storeRoot 必须由调用方指定。
//
// 返回 ErrNotRepository / ErrUnbornRepository 时调用方应记录明确原因后使用共享工作区。
func Create(ctx context.Context, parentWorkspace, storeRoot, id string) (*Info, error) {
	return CreateWith(ctx, parentWorkspace, storeRoot, id, DefaultExecutor())
}

// CreateWith 允许测试注入 Git 执行器。
func CreateWith(ctx context.Context, parentWorkspace, storeRoot, id string, exec Executor) (*Info, error) {
	if exec == nil {
		exec = DefaultExecutor()
	}
	repoRoot, err := resolveRepoRoot(ctx, parentWorkspace, exec)
	if err != nil {
		return nil, err
	}
	baseCommit, err := runProbe(ctx, repoRoot, exec, "rev-parse", "HEAD")
	baseCommit = strings.TrimSpace(baseCommit)
	if err != nil {
		if strings.Contains(err.Error(), "ambiguous argument") ||
			strings.Contains(err.Error(), "bad revision") ||
			strings.Contains(err.Error(), "unknown revision") {
			return nil, fmt.Errorf("%w: %v", ErrUnbornRepository, err)
		}
		return nil, err
	}

	name := sanitizeID(id)
	info := &Info{
		Branch:     "wzai-subagent/" + name,
		RepoRoot:   repoRoot,
		BaseCommit: baseCommit,
	}
	info.ServiceRoot = filepath.Join(storeRoot, name)
	info.Path = filepath.Join(info.ServiceRoot, "workspace")
	if err := os.MkdirAll(filepath.Dir(info.Path), 0o755); err != nil {
		return nil, fmt.Errorf("创建 worktree 存储目录失败: %w", err)
	}

	// worktree add 会执行 checkout：先禁用系统/全局配置，再覆盖仓库声明的
	// hooks 与 filter 命令，避免恶意/意外脚本在 subagent 创建时执行。
	base := hardenGitArgs([]string{"worktree", "add", "-b", info.Branch, info.Path, "HEAD"})
	args, err := filterOverrideArgs(ctx, repoRoot, exec, base)
	if err != nil {
		return nil, err
	}
	if _, err := runProbe(ctx, repoRoot, exec, args...); err != nil {
		_, _ = runProbe(ctx, repoRoot, exec, "worktree", "prune")
		return nil, fmt.Errorf("创建 worktree %s 失败: %w", info.Path, err)
	}
	return info, nil
}

// Finalize 检查 worktree 结束状态；失败一律保留现场。
func Finalize(ctx context.Context, info Info) (Result, error) {
	return FinalizeWith(ctx, info, true, DefaultExecutor())
}

// FinalizeWith 允许测试注入 Git 执行器。
func FinalizeWith(ctx context.Context, info Info, prune bool, exec Executor) (Result, error) {
	if exec == nil {
		exec = DefaultExecutor()
	}
	result := Result{}
	if info.Path == "" || !isDir(info.Path) {
		result.InspectionFailed = true
		result.Note = fmt.Sprintf("worktree 目录不可访问（%s）；分支 %s 已保留，请人工检查。", info.Path, info.Branch)
		return result, nil
	}
	if info.BaseCommit == "" {
		result.InspectionFailed = true
		result.Note = fmt.Sprintf("缺少基准提交，无法证明无工作；保留 worktree %s 与分支 %s。", info.Path, info.Branch)
		return result, nil
	}

	commitsText, err := runProbe(ctx, info.Path, exec, "rev-list", "--count", info.BaseCommit+"..HEAD")
	if err != nil {
		result.InspectionFailed = true
		result.Note = fmt.Sprintf("提交数探测失败，保留 worktree %s 与分支 %s：%v", info.Path, info.Branch, err)
		return result, nil
	}
	if _, err := fmt.Sscanf(strings.TrimSpace(commitsText), "%d", &result.Commits); err != nil {
		result.InspectionFailed = true
		result.Note = fmt.Sprintf("提交数无法解析，保留 worktree %s 与分支 %s。", info.Path, info.Branch)
		return result, nil
	}

	status, err := runProbe(ctx, info.Path, exec, "status", "--porcelain", "--untracked-files=normal")
	if err != nil {
		result.InspectionFailed = true
		result.Note = fmt.Sprintf("工作区状态探测失败，保留 worktree %s 与分支 %s：%v", info.Path, info.Branch, err)
		return result, nil
	}
	result.Dirty = strings.TrimSpace(status) != ""
	if !result.Dirty {
		// status 会漏掉 skip-worktree / assume-unchanged 的文件，必须单独探测。
		flags, err := runProbe(ctx, info.Path, exec, "ls-files", "-v")
		if err != nil {
			result.InspectionFailed = true
			result.Note = fmt.Sprintf("索引标志探测失败，保留 worktree %s 与分支 %s：%v", info.Path, info.Branch, err)
			return result, nil
		}
		for _, line := range strings.Split(flags, "\n") {
			if strings.HasPrefix(line, "S ") || strings.HasPrefix(line, "s ") || strings.HasPrefix(line, "h ") || strings.HasPrefix(line, "H ") {
				// 小写表示 assume-unchanged，大写 S 表示 skip-worktree。
				if strings.HasPrefix(line, "S ") || strings.HasPrefix(line, "s ") || strings.HasPrefix(line, "h ") {
					result.Dirty = true
					break
				}
			}
		}
	}

	// 先归档未提交改动，再决定是否清理。
	if result.Dirty {
		patch, patchErr := archiveDirtyChanges(ctx, info, exec)
		if patchErr != nil {
			result.PatchPath = patch
			result.InspectionFailed = true
			result.Note = fmt.Sprintf("未提交改动补丁归档失败；保留 worktree %s 与分支 %s：%v", info.Path, info.Branch, patchErr)
			return result, nil
		}
		result.PatchPath = patch
	}

	if result.Commits > 0 || result.Dirty {
		result.Note = preserveWorktreeNote(info, result)
		return result, nil
	}

	if !prune {
		result.Note = fmt.Sprintf("确认无工作；按调用方要求保留 worktree %s。", info.Path)
		return result, nil
	}
	if _, err := runProbe(ctx, info.RepoRoot, exec, "worktree", "remove", "--force", info.Path); err != nil {
		result.Note = fmt.Sprintf("确认无工作，但删除 worktree %s 失败，已保留：%v", info.Path, err)
		return result, nil
	}
	_, _ = runProbe(ctx, info.RepoRoot, exec, "branch", "-D", info.Branch)
	result.Pruned = true
	result.Note = fmt.Sprintf("子代理没有任何提交或改动，已清理 worktree 与分支 %s。", info.Branch)
	return result, nil
}

// resolveRepoRoot 返回 parentWorkspace 所在 Git work tree 的顶层目录。
func resolveRepoRoot(ctx context.Context, parentWorkspace string, exec Executor) (string, error) {
	if parentWorkspace == "" {
		return "", ErrNotRepository
	}
	out, err := runProbe(ctx, parentWorkspace, exec, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrNotRepository, err)
	}
	root := strings.TrimSpace(out)
	if root == "" || !isDir(root) {
		return "", ErrNotRepository
	}
	return root, nil
}

// hardenGitArgs 禁用仓库 hooks；仓库声明的 filter 仍需要逐个覆盖。
func hardenGitArgs(args []string) []string {
	return append([]string{"-c", "core.hooksPath="}, args...)
}

// filterOverrideArgs 读取仓库 filter 定义，并全部覆盖为空，防止 checkout hook 执行外部程序。
func filterOverrideArgs(ctx context.Context, repoRoot string, exec Executor, base []string) ([]string, error) {
	out, err := runProbe(ctx, repoRoot, exec, "config", "--get-regexp", `^filter\..+\.(smudge|clean)$`)
	if err != nil {
		// git config 没有匹配项时也返回非零。
		if strings.Contains(out, "No such") || strings.Contains(strings.ToLower(err.Error()), "not found") ||
			strings.Contains(err.Error(), "exit status 1") {
			return base, nil
		}
		// 某些 Git 版本没有匹配时不带明确文本；只要 rev-parse 能工作，这里按无 filter 继续。
		return base, nil
	}
	args := base
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		args = append(args, "-c", fields[0]+"=")
	}
	return args, nil
}

// archiveDirtyChanges 把未提交与未跟踪内容写成补丁；补丁在主工作树外，不自动 apply。
func archiveDirtyChanges(ctx context.Context, info Info, exec Executor) (string, error) {
	if _, err := runProbe(ctx, info.Path, exec, "add", "--intent-to-add", "--all"); err != nil {
		return "", fmt.Errorf("登记未跟踪文件失败: %w", err)
	}
	patchPath := filepath.Join(filepath.Dir(info.Path), "changes.patch")
	file, err := os.OpenFile(patchPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return patchPath, fmt.Errorf("创建补丁文件失败: %w", err)
	}
	defer file.Close()

	runCtx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	args := hardenGitArgs([]string{"diff", "--binary", "--no-ext-diff", "HEAD"})
	cmd := execCommand(runCtx, "git", args...)
	cmd.Dir = info.Path
	cmd.Stdout = &limitedFileWriter{file: file, written: 0, limit: maxPatchBytes}
	var stderr strings.Builder
	cmd.Stderr = &limitedWriter{dst: &stderr, limit: maxProbeOutput}
	if err := cmd.Run(); err != nil {
		if runCtx.Err() != nil {
			return patchPath, runCtx.Err()
		}
		return patchPath, fmt.Errorf("生成补丁失败: %s: %w", strings.TrimSpace(stderr.String()), err)
	}
	return patchPath, nil
}

// preserveWorktreeNote 告诉父代理“怎么拿到工作”，不自动合并。
func preserveWorktreeNote(info Info, result Result) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[工作区隔离] 保留 worktree：%s；专用分支：%s；相对基准提交：%s。", info.Path, info.Branch, info.BaseCommit)
	if result.Commits > 0 {
		fmt.Fprintf(&b, "分支上有 %d 个提交；请审查后由父代理决定是否合并。", result.Commits)
	}
	if result.PatchPath != "" {
		fmt.Fprintf(&b, "未提交改动已归档补丁：%s（可用 git apply 恢复）；不要直接把 worktree 当作已合入主工作区。", result.PatchPath)
	}
	if result.InspectionFailed {
		b.WriteString("检测结果不完整；不要假定没有工作。")
	}
	return b.String()
}

func runProbe(ctx context.Context, cwd string, exec Executor, args ...string) (string, error) {
	return exec.Run(ctx, cwd, args)
}

func execCommand(ctx context.Context, name string, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, name, args...)
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// limitedFileWriter 限制补丁大小；超限返回错误让 Finalize 保留现场。
type limitedFileWriter struct {
	file    *os.File
	written int64
	limit   int64
}

func (w *limitedFileWriter) Write(p []byte) (int, error) {
	if w.written+int64(len(p)) > w.limit {
		return 0, fmt.Errorf("补丁超过 %d 字节上限", w.limit)
	}
	n, err := w.file.Write(p)
	w.written += int64(n)
	return n, err
}

// 保持 io.Writer 断言，避免未来误用成需要 Flush 的流。
var _ io.Writer = (*limitedFileWriter)(nil)
var _ io.Writer = (*limitedWriter)(nil)
