//go:build cgo

// 这个文件只在 cgo 构建里参与编译 —— 它包含 `import "C"` 与 C 结构体类型，
// 没有 cgo 工具链时不可用。
//
// 为什么把 cgo 入口单独放一个文件：`main.go`（无构建约束）承载插件的全部纯 Go
// 逻辑，因此 `CGO_ENABLED=0` 时示例包**仍然可以编译与测试**（ABI 契约的行为层
// 断言不依赖 cgo）；c-shared 构建（宿主的真实装载路径）才有本文件。
//
// 以前所有东西都在 main.go 里：没有 cgo 时整个 main.go 被 Go 忽略，测试文件成为
// 包里唯一的源文件，表现为 「undefined: handleCall / pluginName / pluginVersion」。
package main

/*
#include <stdlib.h>
#include <stdint.h>

// Host API struct — mirrors the Go side exactly.
typedef struct {
	uint64_t abi;
	uintptr_t callFn;
	uint64_t slot;
} host_api_t;

typedef struct {
	uint64_t abi;
	uintptr_t callFn;
	uintptr_t shutFn;
} plugin_api_t;
*/
import "C"

import (
	"github.com/wzai/wzai/pluginabi"
)

// gHost 是宿主在 wzai_plugin_init 里传入的函数指针表（cgo 直调路径用）。
var gHost *C.host_api_t

//export wzai_plugin_init
func wzai_plugin_init(host *C.host_api_t, out **C.plugin_api_t) C.int {
	gHost = host
	// Allocate via C so the pointer stays valid across the Go GC.
	api := (*C.plugin_api_t)(C.calloc(1, C.size_t(C.sizeof_plugin_api_t)))
	// ABI 版本必须与宿主一致（pluginabi.ABIVersion）。
	//
	// 以前这里是硬编码的 1：宿主加了一次版本校验（pluginabi.Negotiate）之后，
	// 一旦宿主升级 ABI 版本，这个示例插件就会因为版本对不上而**装不上**，
	// 而示例代码恰恰是最容易被忘记同步的地方。
	// 改成引用 pluginabi.ABIVersion，宿主升级时编译期就会暴露出来。
	api.abi = pluginabi.ABIVersion
	// Host resolves plugin_call / plugin_shutdown by symbol lookup; these
	// pointers are informational.
	*out = api
	return 0
}

//export plugin_call
func plugin_call(method, payload *C.char) *C.char {
	m := C.GoString(method)
	p := C.GoString(payload)
	res := handleCall(m, p)
	if res == "" {
		return nil
	}
	return C.CString(res)
}

//export plugin_shutdown
func plugin_shutdown() {}

// callHostFn calls through the host function pointer (cgo builds only).
func callHostFn(fn, slot uintptr, method, payload string) {
	callPtr(fn, slot, method, payload)
}

// 把 cgo 直调路径接到纯 Go 的逻辑上：只有宿主真的给了 callFn 才启用；
// 否则保持 nil / 返回 false ⇒ 走 {"host":[...]} 响应信封（与无 cgo 时同一口径）。
// ⚠️ 返回 false 时必须让调用方**回落到信封** —— 否则在测试进程里
// （gHost 为 nil）ping 事件会被静默丢掉，回复根本发不出去。
func init() {
	hostCaller = func(method, payload string) bool {
		if gHost == nil || gHost.callFn == 0 {
			return false
		}
		callHostFn(uintptr(gHost.callFn), uintptr(gHost.slot), method, payload)
		return true
	}
}

func main() {}
