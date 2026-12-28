//go:build windows

package pluginhost

import (
	"fmt"
	"syscall"
	"unsafe"
)

// Native C ABI on Windows x64 (single calling convention):
//
//	int wzai_plugin_init(const WzaiHostAPI* host, WzaiPluginAPI** out);
//
// WzaiHostAPI  = { uint64 abi_version; host_call_fn call; }
// WzaiPluginAPI = { uint64 abi_version; plugin_call_fn call; free_fn; shutdown_fn; }
// host_call_fn / plugin_call_fn: const char* (*fn)(const char* method, const char* payload)
//
// Strings returned by the plugin are owned by the plugin and valid until the
// next call. Strings we pass are owned by us and valid for the call duration.

type nativeLib struct {
	handle  uintptr
	initPtr uintptr
	path    string

	// goShared 标记该库是 Go c-shared 构建产物。
	// 这类插件自带一整套 Go 运行时，卸载它会连带崩掉宿主（见 gocshared.go）。
	goShared bool
}

func (l *nativeLib) lookup(name string) (uintptr, error) {
	return l.findProc(name)
}

// findProc 从本进程持有的模块句柄上解析导出符号。
//
// 注意这里**不使用** syscall.LoadDLL/FindProc：那会额外增加一次模块引用计数，
// 而 syscall.DLL.Release() 对 Go c-shared 插件等价于一次 FreeLibrary。
// GetProcAddress 直接作用于已有的 handle，不会改变引用计数，也就不会触发
// 「卸载仍在运行的 Go 运行时」这类致命问题。
func (l *nativeLib) findProc(name string) (uintptr, error) {
	if l == nil {
		return 0, fmt.Errorf("plugin library is nil")
	}
	if l.handle == 0 {
		return 0, fmt.Errorf("plugin library is closed: %s", l.path)
	}
	addr, _, _ := procGetProcAddress.Call(l.handle, uintptr(unsafe.Pointer(syscall.StringBytePtr(name))))
	if addr == 0 {
		return 0, fmt.Errorf("symbol %q not found in %s", name, l.path)
	}
	return addr, nil
}

var (
	kernel32           = syscall.NewLazyDLL("kernel32.dll")
	procLoadLibrary    = kernel32.NewProc("LoadLibraryW")
	procGetProcAddress = kernel32.NewProc("GetProcAddress")
	procFreeLibrary    = kernel32.NewProc("FreeLibrary")
)

func dlopen(path string) (*nativeLib, error) {
	// 先判断是不是 Go c-shared：**必须**在 LoadLibrary 之前判定，
	// 因为下面每一条错误路径都涉及「要不要 FreeLibrary」的决定，
	// 而 Go c-shared 插件永远不能被 FreeLibrary。
	goShared := isGoSharedLibrary(path)

	p16, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, _, _ := procLoadLibrary.Call(uintptr(unsafe.Pointer(p16)))
	if h == 0 {
		return nil, fmt.Errorf("LoadLibrary failed for %s", path)
	}
	initPtr, _, _ := procGetProcAddress.Call(h, uintptr(unsafe.Pointer(syscall.StringBytePtr("wzai_plugin_init"))))
	if initPtr == 0 {
		// 错误路径同样不能卸载 Go c-shared 插件：
		// 它的 Go 运行时已经被装载进本进程，unmap 掉同样会导致退出时崩溃。
		// 这里宁可让模块一直映射到进程退出（进程马上要返回错误，代价极小）。
		if !goShared {
			procFreeLibrary.Call(h)
		}
		return nil, fmt.Errorf("export wzai_plugin_init not found in %s", path)
	}
	return &nativeLib{handle: h, initPtr: initPtr, path: path, goShared: goShared}, nil
}

// close 释放动态库。
//
// Go c-shared 插件不能在这里 FreeLibrary：它自带一整套 Go 运行时，
// 运行时里的线程 / finalizer / TLS 回调在模块被 unmap 后仍可能执行代码，
// 会让宿主进程以 0xC0000005 访问冲突崩溃。对这类插件只做逻辑关闭
// （调用方已经把 Handle 标记为 closed，不再接受调用），让模块保持映射
// 直到进程退出 —— 这是 Go c-shared 的推荐做法。
//
// 普通 C/C++/Rust 插件没有这个问题，照常 FreeLibrary 以便释放资源。
func (l *nativeLib) close() {
	if l == nil || l.handle == 0 {
		return
	}
	if l.goShared {
		// 关键不变式：**绝不**对 Go c-shared 插件调用 FreeLibrary。
		// 只清零句柄，模块保持映射直到进程退出。
		l.handle = 0
		return
	}
	procFreeLibrary.Call(l.handle)
	l.handle = 0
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
	ret, _, _ := syscall.SyscallN(l.initPtr, uintptr(unsafe.Pointer(hostAPI)), uintptr(unsafe.Pointer(&out)))
	if ret != 0 {
		return nil, fmt.Errorf("wzai_plugin_init returned %d", ret)
	}
	if out == nil {
		return nil, fmt.Errorf("plugin returned nil api")
	}
	// callFn == 0 means the plugin relies on symbol lookup (Go c-shared exports).
	// We resolve plugin_call and plugin_shutdown by name in that case.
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
	mPtr := unsafe.Pointer(syscall.StringBytePtr(method))
	var pPtr unsafe.Pointer
	if payload != "" {
		pPtr = unsafe.Pointer(syscall.StringBytePtr(payload))
	}

	// 解析 plugin_call 的入口地址。
	//
	// 两种来源：
	//  1. api.callFn != 0：插件在 wzai_plugin_init 里直接给出了函数指针
	//     （纯 C/C++/Rust 插件的常规做法）；
	//  2. api.callFn == 0：插件依赖宿主按名字解析导出符号
	//     （Go c-shared 插件只会导出 plugin_call / plugin_shutdown）。
	//
	// 用 GetProcAddress 从已有句柄上取地址：不额外增加模块引用计数，
	// 也就不会对 Go c-shared 插件产生任何 FreeLibrary 调用。
	//
	// 这里**不做本地缓存**：GetProcAddress 本身很便宜，而缓存会引入
	// 一个需要额外同步的共享字段。宿主侧（Handle.callPlugin）已经在
	// 互斥锁保护下把解析结果写回 api.callFn，因此这里通常不需要再解析。
	callAddr := api.callFn
	if callAddr == 0 {
		addr, err := l.lookup("plugin_call")
		if err != nil {
			return "", fmt.Errorf("plugin_call not found: %w", err)
		}
		callAddr = addr
	}

	retPtr, _, _ := syscall.SyscallN(callAddr, uintptr(mPtr), uintptr(pPtr))
	if retPtr == 0 {
		return "", nil
	}
	// C string -> Go string (owned by the plugin, valid until the next call).
	// 这里通过 CopyCString 读取：插件返回的地址只是 uintptr，Go 侧不把它还原成
	// unsafe.Pointer，而是用 lstrlenA/RtlMoveMemory 以“地址整数”的方式拷贝出来，
	// 从而避免 vet 的 unsafeptr 告警和潜在的悬垂指针。
	return CopyCString(retPtr)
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
		syscall.SyscallN(shutFn)
		return struct{}{}, nil
	})
}

// callAny invokes the plugin's call function with an arbitrary method/payload.
func (l *nativeLib) callAny(api *pluginAPIRaw, method, payload string) (string, error) {
	return l.callPlugin(api, method, payload)
}
