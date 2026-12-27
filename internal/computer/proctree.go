// 本文件实现沙盒命令的**进程树**终止（对应 Hermes tools/process_registry_termination.py:32-120）。
//
// 现状问题：exec.CommandContext 超时时只杀**直接子进程**，
// shell 派生的孙进程会活下来 —— 它们继续运行，还能继续改写工作目录里的文件，
// 沙盒的超时语义就形同虚设。
//
// 终止顺序（与 Hermes 一致）：
//  1. 先只对**父进程**发终止信号 —— 自管理进程（如浏览器）需要机会优雅收尾，
//     先杀子孙会把优雅退出变成崩溃转储；
//  2. 等一个 grace 窗口；
//  3. 再对子孙发终止信号；
//  4. 再等一个窗口；
//  5. 仍不退出就强杀。
//
// Windows 没有 SIGTERM，Hermes 也用同一条命令：taskkill /PID <pid> /T /F
// （按父子关系杀整棵树）。POSIX 用进程组（Setpgid）+ 进程组信号。
package computer

import (
	"os/exec"
	"time"
)

// processTreeTermGrace 是终止进程树时每一阶段的宽限窗口。
//
// 刻意取小值：沙盒命令的超时语义要求“超时后尽快停下来”，
// 宽限太久会让调用方一直等着。
var processTreeTermGrace = 200 * time.Millisecond

// terminateProcessTree 终止命令的整棵进程树。
//
// cmd 必须是已经 Start 成功的命令；未启动或已退出时什么都不做。
func terminateProcessTree(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	terminateProcessTreePlatform(cmd)
}
