// 本文件对应 Python 版 src/computer/bridge.py 的命令执行内核：
// 在工作目录内启动进程、按超时终止、分别捕获 stdout/stderr 并截断。
package computer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"time"

	"github.com/maibot/maibot/internal/safenv"
)

// ErrProcessTreeTermination 表示超时/取消后的进程树终止失败。
//
// 它不等于“已经确定还有子进程活着”，而是**不能证明已经清空**：
// 例如已有 Job 但 TerminateJobObject 返回失败时，taskkill 只能尽力兜底，
// 已 reparent 的孙进程可能仍在运行。调用方必须据此告警/升级处理，
// 不能把这次结果当成普通的安全超时。
var ErrProcessTreeTermination = errors.New("进程树终止失败且可能仍有子进程")

// Result 是一次沙盒命令执行的结果，对应 Python 版 perform 返回的载荷。
type Result struct {
	Command    string `json:"command"`
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	ExitCode   int    `json:"exit_code"`
	DurationMs int64  `json:"duration_ms"`
	Truncated  bool   `json:"truncated"`
	// TerminationFailed 表示超时/取消后不能证明进程树已清空。
	TerminationFailed bool `json:"termination_failed,omitempty"`
}

// cappedBuffer 只保留前 max 字节，但始终消费全部输入，
// 避免子进程因管道写满而阻塞（对应 Python 版有界读取的语义）。
type cappedBuffer struct {
	buffer    bytes.Buffer
	max       int
	truncated bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	room := c.max - c.buffer.Len()
	if room < len(p) {
		if room > 0 {
			_, _ = c.buffer.Write(p[:room])
		}
		c.truncated = true
		return len(p), nil
	}
	return c.buffer.Write(p)
}

func (c *cappedBuffer) String() string { return c.buffer.String() }

// execute 在沙盒工作目录内执行命令（对应 bridge.py 的 perform 执行部分）。
func (s *Service) execute(ctx context.Context, command string, timeout time.Duration) (*Result, error) {
	start := time.Now()
	shell, prefix := resolveShell(s.cfg.Shell)
	var cmd *exec.Cmd
	if shell == "" {
		tokens, err := splitCommand(command)
		if err != nil {
			return nil, err
		}
		if len(tokens) == 0 {
			return nil, errors.New("命令不能为空")
		}
		cmd = exec.Command(tokens[0], tokens[1:]...)
	} else {
		args := append(append([]string{}, prefix...), command)
		cmd = exec.Command(shell, args...)
	}
	cmd.Dir = s.workspace
	// 子进程环境走清洗：只保留安全前缀与平台必需变量，凭据类变量一律剔除。
	// 不设 cmd.Env 时 Go 默认继承父进程的**全部**环境变量，
	// 模型执行一条 `env` 就能把宿主的 API key 读出来（对应 Hermes code_execution_env.py）。
	cmd.Env = scrubEnv(safenv.EnvironMap())
	// POSIX 上让子进程自成进程组，进程树终止才能一次覆盖整组。
	prepareProcessGroup(cmd)
	stdout := &cappedBuffer{max: maxOutputBytes}
	stderr := &cappedBuffer{max: maxOutputBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	// 子进程被终止后，其子进程可能仍持有 stdout/stderr 管道，
	// cmd.Wait 会一直阻塞在管道关闭上；WaitDelay 保证超时后能及时返回并回收管道。
	cmd.WaitDelay = 3 * time.Second

	// 这里**不用** exec.CommandContext：它只杀直接子进程，
	// 孙进程会活下来继续跑、继续改写工作目录里的文件。
	// 超时/取消的收尾由下面的看门狗按“先父后子孙”的顺序自己做。
	//
	// 登记“在途 spawn” ✓✓（对应 Hermes 的 `_spawns_in_flight` ✓
	// tools/environments/base.py:64,69-73 ✓✓）：
	// 收尾栅栏会等它落定 ⇒ 不会有命令从收尾窗口里溜出去 ✓✓。
	if !s.fence.beginSpawn() {
		return nil, errors.New("沙盒正在收尾，暂不接受新命令")
	}
	spawnSettled := false
	defer func() {
		if !spawnSettled {
			s.fence.endSpawn()
		}
	}()
	// Windows 上先以 CREATE_SUSPENDED 启动，在进程执行第一条指令前挂进 Job，
	// 再恢复主线程。这样即使是启动即派生孙进程的命令，也没有逃逸窗口。
	// 非 Windows 平台则沿用普通 Start + POSIX 进程组。
	var job *jobHandle
	var err error
	if s.attachToJob != nil {
		job, err = startAndAttachWith(cmd, s.attachToJob, nil, resumeProcess)
	} else {
		job, err = startAndAttachToJob(cmd)
	}
	if err != nil {
		return nil, fmt.Errorf("命令启动失败: %w", err)
	}
	// 启动、Job 绑定与恢复全部落定后，才结束“在途”登记。
	spawnSettled = true
	s.fence.endSpawn()

	// Windows 命令已保证 job != nil（Job 不可用会在首条指令前失败关闭）。
	// POSIX 用 job==nil 的空类型表示进程组模型。
	defer func() {
		if job != nil {
			// 关闭 Job 的**唯一目的**是「清掉可能残留的子孙进程」✓。
			//
			// ⚠️ **不要在正常成功时关它** ✗：Job 设了 `KILL_ON_JOB_CLOSE` ✓ ⇒
			// 关 Job = **立刻杀掉 Job 里的所有进程** ✓ ⇒
			// 如果命令**刚刚正常退出**、但它的子进程还持有 stdout 管道 ✓，
			// 关 Job 会**额外多等**（等管道关闭 ✓）⇒ 把 25ms 的快命令拖成几秒 ✗
			// （实测抓到过：`TestRunCommandStillWorksAfterTimeout` 的
			// 第二条命令 `cmd /c echo hi` 在 5 秒预算里超时 ✗）。
			//
			// ⇒ 正常退出的路径**不需要** Job 收尾 ✓（父进程已退出 ✓，
			// 且没有任何「有界」证据说还有残留 ⇒ 交还给 WaitDelay 的常规收尾 ✓）。
			// ⇒ 只有**超时/取消**路径才需要 Job 去杀残留 ✓（那条路径在下面显式 terminate ✓）。
			job.Close()
		}
	}()
	watcherDone := make(chan struct{})
	watcherFinished := make(chan struct{})
	// terminationErr 由 watcher 写入，main 在 <-watcherFinished 后读取。
	var terminationErr error
	go func() {
		// ⚠️ **必须关闭 watcherFinished** ✓ —— 主流程要**等它收尾完**才能返回 ✓
		// （见下面 `close(watcherDone)` 之后的等待 ✓ —— 少了这一步 ⇒ **栅栏可能还抬着**就返回 ✗✗）。
		defer close(watcherFinished)
		select {
		case <-ctx.Done():
			// **收尾栅栏** ✓✓：先抬起栅栏并**有界等待**在途 spawn 落定 ✓，
			// 再杀整棵树 ⇒ 收尾前后起的命令都跑不掉 ✓✓
			// （Hermes 同款语义 ✓ base.py:110-121 ✓✓）。
			// ⚠️ 等不到时栅栏**自己记日志** ✓✓（不能静默 ✗✗）⇒ 这里只管往下走 ✓。
			_, _ = s.fence.raise(spawnBarrierBudget)
			// ⚠️ **先杀 Job** ✓✓：Job 里的进程**不依赖父子关系** ⇒
			// 一次 terminate 就能干掉**整棵树** ✓✓（含父进程先退出的情形 ✓）。
			if job != nil {
				if job.Terminate() {
					// Job 已经把整棵树收掉了 ✓ ⇒ 不需要再 taskkill ✓。
				} else {
					// ⚠️ **Job 已存在但 Terminate 失败**是罕见但危险的路径：
					// taskkill 只是尽力兜底，不能证明已 reparent 的孙进程死了。
					s.log.Errorf(
						"Job Object 终止失败（pid=%d）；taskkill 仅作兜底，无法证明已 reparent 的孙进程已被终止",
						cmd.Process.Pid)
					terminateProcessTree(cmd)
					terminationErr = ErrProcessTreeTermination
				}
			} else {
				// POSIX：进程组 kill(-pgid) 是主路径。
				terminateProcessTree(cmd)
			}
			// 栅栏成对 ✓：杀完之后沙盒继续可用 ✓✓（Hermes 是单向的，因为它紧接着退出 ✓）。
			s.fence.lower()
		case <-watcherDone:
		}
	}()
	runErr := cmd.Wait()
	close(watcherDone)
	// ⚠️⚠️ **必须等看门狗收尾完再返回** ✓✓ ——
	// `ctx.Done()` 与 `watcherDone` 可能**同时**就绪 ✓ ⇒ select 选了 `ctx.Done()` 分支 ✓ ⇒
	// ⇒ 栅栏被**抬起** ✓ ⇒ 杀树 ✓ ⇒ **才放下** ✓ ⇒
	// ⇒ 而 `cmd.Wait()` 会在**杀树完成之前**就返回 ✓ ⇒
	// ⇒ **如果不等** ⇒ 函数带着「**栅栏还抬着**」的状态返回 ✗✗ ⇒
	// ⇒ ⇒ **下一个命令立刻被「沙盒正在收尾，暂不接受新命令」拒掉** ✗✗✗
	// ⇒ ⇒ **这是真 bug** ✓（2026-11-14 由 `TestRunCommandStillWorksAfterTimeout` 抓到 ✓ ✓）。
	// ⇒ ⇒ **等待是有界的** ✓ ⇒ 不会变成新的挂死点 ✓（杀树本身有宽限期 ✓ ✓）。
	<-watcherFinished
	result := &Result{
		Command:    command,
		Stdout:     stdout.String(),
		Stderr:     stderr.String(),
		DurationMs: time.Since(start).Milliseconds(),
		Truncated:  stdout.truncated || stderr.truncated,
	}
	if terminationErr != nil {
		result.TerminationFailed = true
	}
	if cmd.ProcessState != nil {
		result.ExitCode = cmd.ProcessState.ExitCode()
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			// 超时后仍返回已捕获的部分输出，便于模型判断执行到哪一步。
			if terminationErr != nil {
				return result, fmt.Errorf("命令执行超时（%s）: %w：%w", timeout, ctxErr, terminationErr)
			}
			return result, fmt.Errorf("命令执行超时（%s）: %w", timeout, ctxErr)
		}
		if terminationErr != nil {
			return result, fmt.Errorf("命令执行被取消: %w：%w", ctxErr, terminationErr)
		}
		return result, fmt.Errorf("命令执行被取消: %w", ctxErr)
	}
	if terminationErr != nil {
		return result, terminationErr
	}
	var exitErr *exec.ExitError
	if runErr != nil && !errors.As(runErr, &exitErr) {
		return result, fmt.Errorf("命令启动失败: %w", runErr)
	}
	return result, nil
}
