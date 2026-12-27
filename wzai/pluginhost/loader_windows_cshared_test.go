//go:build windows && !race

// race 构建下不能加载 Go c-shared 插件：宿主与插件各带一套 Go 运行时，
// race 插桩的宿主与非插桩的插件共存会在进程退出时触发 0xC0000005 访问冲突。
// 因此用 !race 构建标签把原生 DLL 测试排除在 race 构建之外。
//
// （wzai/plugins_ext/echo.dll 正是用 -buildmode=c-shared 编译的 Go 插件；
//  而 wzai/examples/bot/plugins_ext/echo.dll 是纯 C 插件，可以安全地在 race 下加载。）

package pluginhost_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/wzai/wzai/pluginhost"
)

// TestGoSharedPluginNotUnloaded 验证 Go c-shared 插件在「装载 -> 使用 -> 卸载」
// 之后，宿主进程仍然能干净退出（退出码 0，而不是 0xC0000005 访问冲突）。
//
// 回归背景：Go c-shared 插件自带一整套 Go 运行时。如果宿主在插件运行时
// 仍然存活时调用 FreeLibrary 把模块 unmap 掉，插件运行时残留的线程 /
// finalizer / TLS 回调会继续执行已 unmap 的代码，进程退出时崩溃。
// 因此 loader 必须识别 Go c-shared 插件并跳过卸载。
//
// 由于「退出时的崩溃」只能在进程退出那一刻观察到，本用例用一个子进程来跑
// 真实的装载-使用-卸载流程，然后检查子进程的退出码。
func TestGoSharedPluginNotUnloaded(t *testing.T) {
	dllPath := filepath.Join("..", "plugins_ext", "echo.dll")
	if _, err := os.Stat(dllPath); err != nil {
		t.Skipf("Go c-shared 样例插件不存在: %v", err)
	}

	// 子进程模式：真正跑一遍装载 -> 使用 -> 卸载。
	if os.Getenv("WZAI_TEST_CSHARED_CHILD") == "1" {
		runGoSharedChild(t, dllPath)
		return
	}

	exe := os.Args[0]
	cmd := exec.Command(exe, "-test.run=TestGoSharedPluginNotUnloaded", "-test.v")
	cmd.Env = append(os.Environ(), "WZAI_TEST_CSHARED_CHILD=1")
	out, err := cmd.CombinedOutput()

	t.Logf("子进程输出:\n%s", out)
	if err != nil {
		t.Fatalf("子进程应以退出码 0 正常退出，实际出错: %v", err)
	}
	// 退出码 0 说明没有发生访问冲突。
	if exitErr, ok := err.(*exec.ExitError); ok {
		t.Fatalf("子进程异常退出，退出码 %d（0xC0000005 = 访问冲突）", exitErr.ExitCode())
	}
}

// runGoSharedChild 在子进程里执行真实的装载-使用-卸载流程。
func runGoSharedChild(t *testing.T, dllPath string) {
	host := pluginhost.New(nil)
	handle, err := host.Load(dllPath)
	if err != nil {
		t.Fatalf("装载 Go c-shared 插件失败: %v", err)
	}

	info, err := handle.Register()
	if err != nil {
		t.Fatalf("注册 Go c-shared 插件失败: %v", err)
	}
	if info.Name == "" {
		t.Fatal("插件名不应为空")
	}
	t.Logf("已注册插件: %s %s", info.Name, info.Version)

	if err := handle.Setup(nil); err != nil {
		t.Fatalf("配置 Go c-shared 插件失败: %v", err)
	}

	// 卸载：宿主内部必须跳过 FreeLibrary（Go c-shared 不可卸载）。
	host.UnloadPath(dllPath)
	t.Log("已卸载（Go c-shared 插件保持映射直到进程退出）")
}
