// 本文件对应 Python 版 src/computer/service.py：
// 服务生命周期、可用性判断、命令入口，以及 data/computer/runtime.json 状态持久化。
package computer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/paths"
)

// SandboxState 是持久化的沙盒状态。
// 对应 Python 版 runtime.json（paused/takeover/error/activity），
// Go 版收敛为：暂停标记、最近命令、退出码、累计执行次数与更新时间。
type SandboxState struct {
	Paused       bool    `json:"paused"`
	LastCommand  string  `json:"last_command"`
	LastExitCode int     `json:"last_exit_code"`
	CommandCount int64   `json:"command_count"`
	UpdatedAt    float64 `json:"updated_at"`
}

// Service 是电脑沙盒服务，对应 Python 版 ComputerService。
// Python 版把执行细节交给 SandboxBridge；Go 版合并为单一类型。
type Service struct {
	cfg       config.ComputerConfig
	root      string
	workspace string
	log       *logger.Logger

	// Allowlist 是可配置的命令允许列表；为空表示只受禁止列表约束。
	Allowlist []string

	// ProtectedPaths 是**追加**到受保护路径清单的条目（用户自定义）。
	// UnprotectedPaths 是从受保护清单里**移除**的条目（用户要放开某个默认项时用）。
	//
	// 内置清单见 protected.go；两个列表都按“条目文本”精确匹配内置清单。
	ProtectedPaths   []string
	UnprotectedPaths []string

	// baselines 记录“已读/已写”文件的指纹，供写入前的「先读再写」校验使用。
	baselines *baselineStore
	// reads 记录读过的文件版本，供重复读取时只回摘要（省上下文）使用。
	reads *readTracker
	// fence 是命令执行的**收尾栅栏** ✓：登记“在途 spawn” ✓，
	// 超时/取消时先抬起栅栏并有界等待 ✓ ⇒ 不会有命令溜进杀不掉的窗口 ✓✓。
	fence *spawnFence

	mu      sync.Mutex
	state   SandboxState
	started bool
	closed  bool
	// activeCancel 是当前正在执行命令的取消函数；
	// Stop 会调用它，避免服务停止后子进程仍在运行（对应 Hermes 的进程终止语义）。
	activeCancel context.CancelFunc

	cmdMu sync.Mutex

	// executor 是可选的自定义执行后端（如 SSHExecutor）；nil 时使用本地默认执行器。
	// 本地模式下 localExecutor 直接复用 Service 的现有本地执行逻辑，行为保持不变。
	executor      Executor
	localExecutor *LocalExecutor

	// attachToJob 仅用于测试注入 Job 创建/终止边界；nil 使用生产 Job 逻辑。
	// 不导出，避免把测试夹具混入公共配置。
	attachToJob func(cmd *exec.Cmd) (*jobHandle, error)
}

// New 创建电脑沙盒服务。cfg.WorkDir 为空时使用 data/computer（相对实例根目录）。
func New(cfg config.ComputerConfig) *Service {
	if cfg.TimeoutSeconds <= 0 {
		cfg.TimeoutSeconds = defaultTimeout.Seconds()
	}
	dir := strings.TrimSpace(cfg.WorkDir)
	if dir == "" {
		dir = DefaultWorkDir
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(paths.InstanceRoot(), dir)
	}
	svc := &Service{
		cfg:       cfg,
		root:      dir,
		workspace: filepath.Join(dir, "workspace"),
		log:       logger.Get("computer"),
		Allowlist: append([]string(nil), cfg.Allowlist...),
		baselines: newBaselineStore(),
		reads:     newReadTracker(),
		fence:     newSpawnFence(logger.Get("computer")),
	}
	svc.localExecutor = NewLocalExecutor(svc)
	return svc
}

// Executor 返回当前生效的执行器：未显式设置时是本地 LocalExecutor。
func (s *Service) Executor() Executor {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.executor != nil {
		return s.executor
	}
	return s.localExecutor
}

// SetExecutor 替换服务使用的执行后端（传 nil 恢复本地默认执行器）。
//
// 传入非本地执行器（如 SSHExecutor）后，run_command/read_file/write_file/list_dir/
// search_files 工具都经由该执行器执行；路由、权限、审批与 runtime.json 状态持久化
// 仍由 Service 负责，本地模式行为完全不变。被替换掉的远程执行器会被 Close，
// 避免连接泄漏。
func (s *Service) SetExecutor(exec Executor) {
	s.mu.Lock()
	old := s.executor
	s.executor = exec
	s.mu.Unlock()
	if old != nil && old != exec {
		if _, isLocal := old.(*LocalExecutor); !isLocal {
			_ = old.Close()
		}
	}
}

// Root 返回沙盒根目录（对应 Python 版 self.root）。
func (s *Service) Root() string { return s.root }

// Workspace 返回命令工作目录（对应 Python 版 bridge.workspace）。
func (s *Service) Workspace() string { return s.workspace }

// statePath 返回持久化状态文件路径（对应 Python 版 root/runtime.json）。
func (s *Service) statePath() string { return filepath.Join(s.root, "runtime.json") }

// Start 加载持久化状态并准备工作目录，对应 Python 版 ComputerService.start / _load_state。
func (s *Service) Start(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := paths.EnsureDir(s.workspace); err != nil {
		return fmt.Errorf("创建沙盒工作目录失败: %w", err)
	}
	if s.cfg.SaveState {
		s.loadStateLocked()
	}
	s.started = true
	s.closed = false
	s.log.Infof("电脑沙盒已就绪: %s", s.workspace)
	return nil
}

// Stop 持久化状态并停止服务，对应 Python 版 ComputerService.stop。
// 正在执行的命令会被终止：否则服务停止后子进程仍会继续运行并改写文件。
func (s *Service) Stop(ctx context.Context) error {
	s.mu.Lock()
	cancel := s.activeCancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}

	s.mu.Lock()
	var err error
	if s.cfg.SaveState && s.started {
		err = s.saveStateLocked()
	}
	s.closed = true
	exec := s.executor
	s.mu.Unlock()
	// 远程执行器由 Service 持有：Stop 时一并释放连接，避免服务停止后连接泄漏。
	// 本地执行器 Close 是空操作。
	if exec != nil {
		if _, isLocal := exec.(*LocalExecutor); !isLocal {
			if closeErr := exec.Close(); closeErr != nil && err == nil {
				err = closeErr
			}
		}
	}
	return err
}

// SetEnabled toggles the availability flag at runtime (used when an agent has
// enabled SSH sandbox targets even though the local sandbox config is off).
func (s *Service) SetEnabled(enabled bool) {
	s.mu.Lock()
	s.cfg.Enabled = enabled
	s.mu.Unlock()
}

// Available 判断沙盒是否可用（对应 Python 版 require_enabled 的前置判断）。
func (s *Service) Available() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg.Enabled && s.started && !s.closed && !s.state.Paused
}

// RunCommand 在沙盒工作目录内执行命令。
// 对应 Python 版 computer_desktop 的 shell 动作：超时、捕获输出、拒绝危险命令。
func (s *Service) RunCommand(ctx context.Context, command string) (*Result, error) {
	if !s.Available() {
		return nil, errors.New("沙盒未启用或已暂停（检查 computer.enabled）")
	}
	command = strings.TrimSpace(command)
	if command == "" {
		return nil, errors.New("命令不能为空")
	}
	s.mu.Lock()
	allowlist := append([]string(nil), s.Allowlist...)
	timeout := time.Duration(s.cfg.TimeoutSeconds * float64(time.Second))
	exec := s.executor
	if exec == nil {
		exec = s.localExecutor
	}
	s.mu.Unlock()
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	// 本地默认执行的校验时机与原实现一致（排队之前拒绝破坏性命令）。
	// 远程执行器（SSHExecutor）在自己的 RunCommand 内执行命令策略校验。
	if _, isLocal := exec.(*LocalExecutor); isLocal {
		if err := ValidateCommand(command, DefaultDenylist, allowlist); err != nil {
			return nil, err
		}
	}

	// ⚠️ 顺序很重要：**先排队，再起超时时钟**。
	//
	// 早先的实现先 `context.WithTimeout` 再 `cmdMu.Lock()`，于是「排队等待
	// 前一条命令收尾」的时间也被算进本条命令的超时预算：
	// 前一条命令收尾慢（例如负载高时 taskkill 要等二十秒）⇒ 本条命令**还没启动
	// 就已经超时** ⇒ 表现为「超时之后沙盒又坏了」的偶发失败（实测抓到过）。
	// 超时的语义是「这条命令执行了多久」，不是「这条命令等了多久」。
	s.cmdMu.Lock()
	defer s.cmdMu.Unlock()

	// Stop() 可能在排队期间发生：拿到锁之后重新检查一次，避免停止后仍有命令执行。
	if !s.Available() {
		return nil, errors.New("沙盒未启用或已暂停（检查 computer.enabled）")
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, fmt.Errorf("命令执行被取消: %w", ctxErr)
	}

	// ⚠️ **超时时钟必须在拿到锁之后才起** ✓✓ —— 这条是上面那段注释的**实现** ✓。
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// 登记取消函数：Stop 会用它终止**正在执行**的这条命令。
	// （登记点必须在拿到 cmdMu 之后 —— 否则排队中的命令会把正在跑的那条的
	// 取消函数覆盖掉，Stop 就会取消错的对象。）
	s.mu.Lock()
	s.activeCancel = cancel
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.activeCancel = nil
		s.mu.Unlock()
	}()

	result, runErr := exec.RunCommand(runCtx, command, timeout)

	// 记录活动并持久化（对应 Python 版 service.persist 的 activity 字段）。
	s.mu.Lock()
	s.state.LastCommand = command
	s.state.CommandCount++
	if result != nil {
		s.state.LastExitCode = result.ExitCode
	}
	s.state.UpdatedAt = nowF()
	if err := s.saveStateLocked(); err != nil {
		s.log.Warnf("持久化沙盒状态失败: %v", err)
	}
	s.mu.Unlock()
	return result, runErr
}

// loadStateLocked 读取 runtime.json（不存在时保持默认值）。
func (s *Service) loadStateLocked() {
	data, err := os.ReadFile(s.statePath())
	if err != nil {
		if !os.IsNotExist(err) {
			s.log.Warnf("读取沙盒状态失败: %v", err)
		}
		return
	}
	var state SandboxState
	if err := json.Unmarshal(data, &state); err != nil {
		s.log.Warnf("解析沙盒状态失败: %v", err)
		return
	}
	s.state = state
}

// saveStateLocked 原子写入 runtime.json（先写临时文件再重命名）。
func (s *Service) saveStateLocked() error {
	if !s.cfg.SaveState {
		return nil
	}
	if err := paths.EnsureDir(s.root); err != nil {
		return fmt.Errorf("创建沙盒目录失败: %w", err)
	}
	data, err := json.MarshalIndent(s.state, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化沙盒状态失败: %w", err)
	}
	target := s.statePath()
	// 写到不可猜的 spill 临时文件（独占创建 O_EXCL + 0600），再改名提交。
	// 旧实现用固定的 "<目标>.tmp" + os.WriteFile（跟随符号链接、权限 0644）——
	// 同目录下预埋一个同名符号链接就能把状态写到别处。
	temp, err := writeSpillFile(s.root, "runtime", data)
	if err != nil {
		return fmt.Errorf("写入沙盒状态失败: %w", err)
	}
	// 优先直接重命名（POSIX 上是原子替换）。
	if err := os.Rename(temp, target); err != nil {
		// Windows 上 Rename 不能覆盖已存在的目标文件，需要先删除再重命名。
		if removeErr := os.Remove(target); removeErr != nil && !os.IsNotExist(removeErr) {
			_ = os.Remove(temp)
			return fmt.Errorf("提交沙盒状态失败: %w", err)
		}
		if renameErr := os.Rename(temp, target); renameErr != nil {
			_ = os.Remove(temp)
			return fmt.Errorf("提交沙盒状态失败: %w", renameErr)
		}
	}
	return nil
}

// resolveInWorkspace 解析工作目录内的路径，并阻止目录穿越与符号链接逃逸。
func (s *Service) resolveInWorkspace(path string) (string, error) {
	path = strings.TrimSpace(path)
	var full string
	switch {
	case path == "":
		full = s.workspace
	case filepath.IsAbs(path):
		full = filepath.Clean(path)
	default:
		full = filepath.Join(s.workspace, path)
	}
	relative, err := filepath.Rel(s.workspace, full)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", errors.New("路径越界：只能访问沙盒工作目录内的文件")
	}
	if err := s.ensureNoSymlinkEscape(full); err != nil {
		return "", err
	}
	return full, nil
}

// ensureNoSymlinkEscape 逐级解析路径中的链接（符号链接 / Windows 目录联接），
// 确认解析后仍然位于工作目录内。
//
// 工作目录内的链接可能指向目录之外，只做字面路径检查会被绕过。
func (s *Service) ensureNoSymlinkEscape(full string) error {
	return s.checkPathWithinWorkspace(s.workspace, full, 0)
}

// canonicalPathForContainment 把路径规范化为真实路径；Windows 上 t.TempDir() 可能返回
// 8.3 短路径（RUNNER~1），而目录联接/符号链接解析后返回长路径（runneradmin），
// 直接做 filepath.Rel 会把同一目录误判成越界。对尚不存在的尾部逐级向上解析父目录。
func canonicalPathForContainment(p string) string {
	p = filepath.Clean(p)
	if real, err := filepath.EvalSymlinks(p); err == nil {
		return real
	}
	parent := filepath.Dir(p)
	if parent == p {
		return p
	}
	return filepath.Join(canonicalPathForContainment(parent), filepath.Base(p))
}

// checkPathWithinWorkspace 检查 path（位于 base 之内）的每一级组件是否是指向外部的链接。
func (s *Service) checkPathWithinWorkspace(base, path string, depth int) error {
	if depth > maxSymlinkDepth {
		return errors.New("路径越界：符号链接嵌套层级过深")
	}
	base = canonicalPathForContainment(base)
	path = canonicalPathForContainment(path)
	relative, err := filepath.Rel(base, path)
	if err != nil {
		return errors.New("路径越界：只能访问沙盒工作目录内的文件")
	}
	if relative == "." {
		return nil
	}
	if relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return errors.New("路径越界：只能访问沙盒工作目录内的文件")
	}
	current := base
	for _, part := range strings.Split(relative, string(filepath.Separator)) {
		current = filepath.Join(current, part)
		target, linkErr := os.Readlink(current)
		if linkErr != nil {
			// 不是链接（或路径尚不存在）：继续检查下一级。
			continue
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(current), target)
		}
		target = filepath.Clean(target)
		if real, evalErr := filepath.EvalSymlinks(target); evalErr == nil {
			target = real
		}
		// 链接目标必须仍位于工作目录内，并继续检查目标内部是否还藏着链接。
		if err := s.checkPathWithinWorkspace(base, target, depth+1); err != nil {
			return err
		}
	}
	return nil
}

// nowF 返回与 Python 版 time.time() 对齐的浮点秒时间戳。
func nowF() float64 {
	return float64(time.Now().UnixNano()) / 1e9
}
