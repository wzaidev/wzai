//go:build unix && cgo

package pluginhost

/*
#include <dlfcn.h>
#include <stdint.h>
#include <stdlib.h>

// 与 Go 侧 hostAPIRaw / pluginAPIRaw 一一对应的 C 结构体。
// 布局必须完全一致，否则插件会读到错位的字段。
typedef struct {
	uint64_t abi;
	uintptr_t call_fn;
	uint64_t slot;
} host_api_t;

typedef struct {
	uint64_t abi;
	uintptr_t call_fn;
	uintptr_t shut_fn;
} plugin_api_t;

typedef int (*wzai_init_fn)(const host_api_t*, plugin_api_t**);
typedef const char* (*wzai_call_fn)(const char* method, const char* payload);
typedef void (*wzai_shutdown_fn)(void);

// 下面三个包装把「整数地址 -> 函数指针」的转换留在 C 语言内部完成。
//
// 为什么必须在 C 侧做：
// uintptr 只是地址的整数形式，不携带 GC 可见的指针信息。在 Go 侧执行
// unsafe.Pointer(uintptrValue) 会得到一个 GC 无法追踪的悬垂指针，
// go vet 的 unsafeptr 规则也会因此报警。
// 由 C 接收 uintptr_t 并在 C 内部转成函数指针，Go 侧全程只有
// 「Go 指针 -> uintptr」这一个安全方向。

static int call_via_ptr(uintptr_t fn, uintptr_t host_addr, uintptr_t* out) {
	wzai_init_fn f = (wzai_init_fn)fn;
	return f((const host_api_t*)host_addr, (plugin_api_t**)out);
}

static const char* call_plugin(uintptr_t fn, const char* method, const char* payload) {
	wzai_call_fn f = (wzai_call_fn)fn;
	return f(method, payload);
}

static void call_shutdown(uintptr_t fn) {
	wzai_shutdown_fn f = (wzai_shutdown_fn)fn;
	f();
}
*/
import "C"

import (
	"fmt"
	"unsafe"
)

type nativeLib struct {
	handle unsafe.Pointer
	initFn uintptr
	// goShared 标记该库是 Go c-shared 构建产物（自带 Go 运行时，不可 dlclose）。
	goShared bool
	// path 是插件路径，仅用于错误信息与日志。
	path string
}

func dlopen(path string) (*nativeLib, error) {
	// 先判断是不是 Go c-shared：**必须**在 dlopen 之前判定，
	// 因为下面每一条错误路径都涉及「要不要 dlclose」的决定，
	// 而 Go c-shared 插件永远不能被 dlclose。
	goShared := isGoSharedLibrary(path)

	cPath := C.CString(path)
	defer C.free(unsafe.Pointer(cPath))
	h := C.dlopen(cPath, C.RTLD_NOW|C.RTLD_LOCAL)
	if h == nil {
		return nil, fmt.Errorf("dlopen failed for %s", path)
	}
	cName := C.CString("wzai_plugin_init")
	defer C.free(unsafe.Pointer(cName))
	ptr := C.dlsym(h, cName)
	if ptr == nil {
		// 错误路径同样不能卸载 Go c-shared 插件：
		// 它的 Go 运行时已经被装载进本进程，unmap 掉同样会导致退出时崩溃。
		if !goShared {
			C.dlclose(h)
		}
		return nil, fmt.Errorf("export wzai_plugin_init not found in %s", path)
	}
	return &nativeLib{handle: h, initFn: uintptr(ptr), goShared: goShared, path: path}, nil
}

// close 释放动态库。
//
// Go c-shared 插件自带一整套 Go 运行时，dlclose 之后它残留的线程 / finalizer
// 可能继续执行已 unmap 的代码，把宿主进程打崩（0xC0000005 / SIGSEGV）。
// 因此这类插件只做逻辑关闭、保持模块映射直到进程退出（Go c-shared 推荐做法）；
// 普通 C/C++/Rust 插件照常 dlclose。
func (l *nativeLib) close() {
	if l == nil || l.handle == nil {
		return
	}
	if l.goShared {
		// 关键不变式：**绝不**对 Go c-shared 插件调用 dlclose。
		l.handle = nil
		return
	}
	C.dlclose(l.handle)
	l.handle = nil
}

func (l *nativeLib) callInit(hostAPI *hostAPIRaw) (api *pluginAPIRaw, err error) {
	if l == nil {
		return nil, fmt.Errorf("plugin library is nil")
	}
	// 握手同样走插件调用边界：宿主侧的指针运算一旦出错，
	// 不允许把整个 bot 进程带崩。
	return pluginBoundary(l.path, "wzai_plugin_init", nil, func() (*pluginAPIRaw, error) {
		return l.callInitUnsafe(hostAPI)
	})
}

// callInitUnsafe 是 callInit 的真实实现（假定 panic 已由边界处理）。
func (l *nativeLib) callInitUnsafe(hostAPI *hostAPIRaw) (*pluginAPIRaw, error) {
	var out *pluginAPIRaw
	ret := C.call_via_ptr(C.uintptr_t(l.initFn), C.uintptr_t(uintptr(unsafe.Pointer(hostAPI))), (*C.uintptr_t)(unsafe.Pointer(&out)))
	if ret != 0 {
		return nil, fmt.Errorf("wzai_plugin_init returned %d", ret)
	}
	if out == nil {
		return nil, fmt.Errorf("plugin returned nil api")
	}
	// callFn == 0 is valid: Go -buildmode=c-shared plugins export
	// plugin_call / plugin_shutdown and rely on symbol lookup by the Handle.
	return out, nil
}

func (l *nativeLib) callPlugin(api *pluginAPIRaw, method, payload string) (res string, err error) {
	if l == nil {
		return "", fmt.Errorf("plugin library is nil")
	}
	// 插件调用边界：任何 panic（宿主侧代码、进程内插件实现）都在这里兜住，
	// 转成 error 返回给调用方，绝不让它掀翻宿主进程。
	// 注意：Go c-shared 插件在**它自己的 Go 运行时**里 panic 属于插件进程内的
	// 致命错误，宿主无法跨运行时 recover，那种情况会直接终止整个进程。
	return pluginBoundary(l.path, method, nil, func() (string, error) {
		return l.callPluginUnsafe(api, method, payload)
	})
}

// callPluginUnsafe 是 callPlugin 的真实实现（假定 panic 已由边界处理）。
func (l *nativeLib) callPluginUnsafe(api *pluginAPIRaw, method, payload string) (string, error) {
	if api == nil {
		return "", fmt.Errorf("plugin %s returned nil api", l.path)
	}
	callFn := api.callFn
	if callFn == 0 {
		// Go c-shared plugins export plugin_call / plugin_shutdown; resolve
		// them through the module handle (same as the Windows loader).
		addr, err := l.lookup("plugin_call")
		if err != nil {
			return "", fmt.Errorf("plugin_call not found: %w", err)
		}
		callFn = addr
	}
	m := C.CString(method)
	defer C.free(unsafe.Pointer(m))
	var p *C.char
	if payload != "" {
		p = C.CString(payload)
		defer C.free(unsafe.Pointer(p))
	}
	ret := C.call_plugin(C.uintptr_t(callFn), m, p)
	if ret == nil {
		return "", nil
	}
	return C.GoString(ret), nil
}

func (l *nativeLib) callShutdown(api *pluginAPIRaw) {
	if l == nil || api == nil {
		return
	}
	shutFn := api.shutFn
	if shutFn == 0 {
		if addr, err := l.lookup("plugin_shutdown"); err == nil {
			shutFn = addr
		}
	}
	if shutFn == 0 {
		return
	}
	// 关闭插件同样在边界内执行，panic 不允许冒泡。
	_, _ = pluginBoundary(l.path, "plugin_shutdown", nil, func() (struct{}, error) {
		C.call_shutdown(C.uintptr_t(shutFn))
		return struct{}{}, nil
	})
}

func (l *nativeLib) lookup(name string) (uintptr, error) {
	if l == nil {
		return 0, fmt.Errorf("plugin library is nil")
	}
	if l.handle == nil {
		return 0, fmt.Errorf("plugin library is closed: %s", l.path)
	}
	cName := C.CString(name)
	defer C.free(unsafe.Pointer(cName))
	ptr := C.dlsym(l.handle, cName)
	if ptr == nil {
		msg := ""
		if derr := C.dlerror(); derr != nil {
			msg = C.GoString(derr)
		}
		if msg != "" {
			return 0, fmt.Errorf("symbol %q not found in %s: %s", name, l.path, msg)
		}
		return 0, fmt.Errorf("symbol %q not found in %s", name, l.path)
	}
	return uintptr(ptr), nil
}
