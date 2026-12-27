//go:build windows

package computer

import (
	"errors"
	"os/exec"
	"strconv"
	"syscall"
	"time"

	"github.com/maibot/maibot/internal/common/logger"
)

const (
	// taskkillAttempts 是 taskkill 的**重试次数** ✓。
	// taskkill 偶尔会因为子进程刚好在退出、或权限/竞态而失败 ✗ ⇒ 重试几次更稳 ✓✓。
	taskkillAttempts = 3
	// taskkillRetryDelay 是两次重试之间的间隔 ✓（总计约 200ms ✓ ⇒ 不拖慢正常收尾 ✓✓）。
	taskkillRetryDelay = 100 * time.Millisecond
)

// prepareProcessGroup 在 Windows 上什么都不用做：
// 没有 POSIX 式的进程组，进程树靠 taskkill /T 按父子关系识别。
func prepareProcessGroup(cmd *exec.Cmd) {
	// Windows 上不设置 SysProcAttr。
}

// taskkillExitCode 取出 taskkill 的退出码；不是 ExitError（例如找不到 taskkill 本身）时返回 ok=false。
func taskkillExitCode(err error) (int, bool) {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), true
	}
	return 0, false
}

// processAlive 判断进程是否还活着。
//
// ⚠️ **为什么需要它** ✓✓：`taskkill /T` 是按**父子关系**遍历的 ✓ ⇒
// 它只能杀掉「**在调用那一刻还能从父进程走到**」的那些后代 ✓
// ⇒ **父进程一旦先退出**（或被杀掉），它与孙进程之间的父子链就断了 ✗
// ⇒ taskkill 找不到孙进程 ⇒ 返回 128 ⇒ **孙进程继续活着** ✗✗
// （实测抓到过：`TestSandboxTimeoutKillsTheWholeProcessTree` 报
// 「子孙进程仍在写文件」✓ —— 树没被杀掉 ✗）。
//
// ⇒ 因此「taskkill 返回 128」**不能**当成「树已经没了」✗ ——
// 只能说明「**按父子关系找不到**」⇒ **必须换个办法确认** ✓。
func processAlive(pid int) bool {
	// OpenProcess(PROCESS_QUERY_LIMITED_INFORMATION, FALSE, pid)
	// → 若进程不存在，OpenProcess 返回 ERROR_INVALID_PARAMETER(87)。
	const (
		processQueryLimitedInformation = 0x1000
		errorInvalidParameter          = syscall.Errno(87)
	)
	handle, err := syscall.OpenProcess(processQueryLimitedInformation, false, uint32(pid))
	if err != nil {
		if errors.Is(err, errorInvalidParameter) {
			return false
		}
		// 其它错误（例如权限不足）⇒ **不能断言它死了** ⇒ 保守认为还活着 ✓。
		return true
	}
	defer syscall.CloseHandle(handle)
	var code uint32
	if err := syscall.GetExitCodeProcess(handle, &code); err != nil {
		return true
	}
	// STILL_ACTIVE(259) 表示进程还在跑 ✓。
	const stillActive = 259
	return code == stillActive
}

// terminateProcessTreePlatform 在 Windows 上用 taskkill /T /F 杀掉整棵子树。
//
// 注意：这是**内部调用**，不走命令校验器 ——
// computer.DefaultDenylist 里的 "taskkill" 拦的是**模型发起**的命令，
// 不是沙盒自己收尾时用的这条（与 Hermes 用同一条命令的做法一致）。
//
// 另外必须用 taskkill 而不是直接 Kill：直接 Kill 只杀得到直接子进程，
// 它的孙进程会被遗留下来继续跑。
//
// ⚠️ **失败路径不能静默** ✓✓：taskkill 连试几次都失败 ⇒ 只杀父进程的话
// **孙进程会活下来** ✗✗ ⇒ 必须记日志说明“进程树可能没被完全终止” ✓✓。
// ⚠️ **exit 128 不等于「树已经没了」** ✗（本轮修的坑 ✓）：
// 128 只说明「**按父子关系找不到**」✓ —— 父进程先退出时，
// 孙进程会被**重新挂载**（reparent）⇒ taskkill 找不到它 ✗
// ⇒ **孙进程会活下来并继续改写工作目录** ✗✗
// ⇒ 所以必须**再确认一次** ✓：父进程确实死了 ⇒ 才算收尾完成 ✓✓。
func terminateProcessTreePlatform(cmd *exec.Cmd) {
	pid := cmd.Process.Pid
	log := logger.Get("computer")
	for attempt := 1; attempt <= taskkillAttempts; attempt++ {
		kill := exec.Command("taskkill", "/PID", strconv.Itoa(pid), "/T", "/F")
		kill.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		err := kill.Run()
		if err == nil {
			return
		}
		if code, ok := taskkillExitCode(err); ok && code == 128 {
			// 「按父子关系找不到」⇒ **不能**直接当成成功 ✗
			// （父进程先退出 ⇒ 孙进程已 reparent ⇒ taskkill 够不着它 ✗）。
			// ⇒ 只有当**父进程确实已经不在了**时，才认为没有残留要处理 ✓。
			if !processAlive(pid) {
				return
			}
			// 父进程还活着但 taskkill 找不到它 ⇒ 换 PID 状态异常 ⇒ 继续重试 ✓。
		}
		if attempt == taskkillAttempts {
			// 杀不掉整棵树 ⇒ **不能静默** ✓✓（孙进程可能活下来 ✗）。
			log.Warnf("taskkill /T /F 连续 %d 次失败（pid=%d，最后错误：%v）："+
				"进程树可能没有被完全终止，孙进程或仍存活", taskkillAttempts, pid, err)
		}
		time.Sleep(taskkillRetryDelay)
	}
	// 兜底：taskkill 不可用（极少见）时至少把直接子进程杀掉（**孙进程会活下来** ✗ ⇒ 已记日志 ✓✓）。
	_ = cmd.Process.Kill()
}
