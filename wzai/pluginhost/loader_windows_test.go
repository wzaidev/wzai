//go:build windows && !race

// race 构建下不能加载 Go c-shared 插件：宿主与插件各带一套 Go 运行时，
// race 插桩的宿主与非插桩的插件共存会在进程退出时触发 0xC0000005 访问冲突。
// 因此用 !race 构建标签把原生 DLL 测试排除在 race 构建之外。
//
// （wzai/plugins_ext/echo.dll 正是用 -buildmode=c-shared 编译的 Go 插件；
//  而 wzai/examples/bot/plugins_ext/echo.dll 是纯 C 插件，可以安全地在 race 下加载。）

package pluginhost_test

import (
	"fmt"
	"strings"
	"syscall"
	"testing"
	"unsafe"

	"github.com/wzai/wzai/pluginhost"
)

// TestNativeDLL tests the real DLL directly.
func TestNativeDLL(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping native DLL test")
	}
	dll, err := syscall.LoadDLL("../plugins_ext/echo.dll")
	if err != nil {
		t.Skipf("echo.dll not found: %v", err)
	}
	// **不要**调用 dll.Release()。
	//
	// echo.dll 是用 -buildmode=c-shared 编译的 Go 插件，自带一整套 Go 运行时。
	// syscall.DLL.Release() 内部会调用 FreeLibrary，把这个仍在运行的 Go 运行时
	// 从进程里 unmap 掉；插件运行时残留的线程 / finalizer / TLS 回调随后会执行
	// 已 unmap 的代码，进程退出时以 0xC0000005（访问冲突）崩溃。
	//
	// 与生产加载器的策略一致：Go c-shared 插件保持映射直到进程退出。
	// 这里由测试进程退出时统一回收模块。

	// Test 1: wzai_plugin_init
	initProc, err := dll.FindProc("wzai_plugin_init")
	if err != nil {
		t.Fatalf("wzai_plugin_init not found: %v", err)
	}

	type hostAPI struct {
		abi    uint64
		callFn uintptr
		slot   uint64
	}
	type pluginAPI struct {
		abi    uint64
		callFn uintptr
		shutFn uintptr
	}

	host := &hostAPI{abi: 1, callFn: 0, slot: 0}
	var out *pluginAPI
	ret, _, _ := initProc.Call(uintptr(unsafe.Pointer(host)), uintptr(unsafe.Pointer(&out)))
	if ret != 0 {
		t.Fatalf("wzai_plugin_init returned %d", ret)
	}
	if out == nil {
		t.Fatal("out is nil")
	}
	t.Logf("plugin api: abi=%d callFn=%x shutFn=%x", out.abi, out.callFn, out.shutFn)

	// Test 2: plugin_call via symbol lookup (not through out.callFn)
	callProc, err := dll.FindProc("plugin_call")
	if err != nil {
		t.Fatalf("plugin_call not found: %v", err)
	}

	method, _ := syscall.BytePtrFromString("plugin.register")
	ret2, _, _ := callProc.Call(uintptr(unsafe.Pointer(method)), 0)
	if ret2 == 0 {
		t.Fatal("plugin_call returned nil")
	}

	// Convert result.
	//
	// 与生产加载器保持同一套读法（见 loader_windows.go 的 callPlugin）：
	// 插件返回的 C 字符串归插件所有、下一次调用前有效。
	// CopyCString 全程把该地址当作 uintptr 处理，不在 Go 侧还原成 unsafe.Pointer，
	// 因此既符合 vet 的 unsafeptr 规则，也不会读到已被回收的内存。
	res, err := pluginhost.CopyCString(ret2)
	if err != nil {
		t.Fatalf("decode plugin.register result: %v", err)
	}
	if res == "" {
		t.Fatal("plugin.register returned empty string")
	}
	if !strings.Contains(res, `"name"`) || !strings.Contains(res, `"echo"`) {
		t.Fatalf("unexpected plugin.register result: %s", res)
	}
	t.Logf("plugin.register result: %s", res)
	fmt.Println("DLL test passed")
}
