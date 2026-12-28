//go:build !windows && (!unix || !cgo)

// 本文件为「没有原生加载器」的平台提供占位实现，使 pluginhost 包在
// 任何平台都能编译（例如 CGO_ENABLED=0 的 Linux、darwin/amd64 等）。
//
// 注意构建约束：unix && cgo 的平台由 loader_unix.go 提供真实实现，
// 因此这里必须排除 unix && cgo，否则会与 loader_unix.go 重复声明
// dlopen / close 等符号。

package pluginhost

import "fmt"

// errNotSupported 表示当前平台不支持加载原生插件。
// Unix without cgo builds cannot dlopen/dlclose; build with CGO_ENABLED=1 and
// a C toolchain to load native plugins.
var errNotSupported = fmt.Errorf("pluginhost: native plugin loading requires cgo on this platform (build with CGO_ENABLED=1 and a C toolchain)")

// nativeLib 是占位句柄：所有方法都返回 errNotSupported。
type nativeLib struct {
	// path 保留插件路径，仅用于错误信息（占位实现没有真实模块）。
	path string
}

func dlopen(path string) (*nativeLib, error) { return nil, errNotSupported }

func (l *nativeLib) close() {}

// lookup 返回符号地址；占位实现永远失败。
func (l *nativeLib) lookup(name string) (uintptr, error) { return 0, errNotSupported }

// callInit 执行 ABI 握手；占位实现永远失败。
func (l *nativeLib) callInit(hostAPI *hostAPIRaw) (*pluginAPIRaw, error) {
	return nil, errNotSupported
}

// callPlugin 调用插件；占位实现永远失败。
//
// 这里同样经过插件调用边界，保持与真实加载器一致的 panic 语义。
func (l *nativeLib) callPlugin(api *pluginAPIRaw, method, payload string) (string, error) {
	return pluginBoundary(l.path, method, nil, func() (string, error) {
		return "", errNotSupported
	})
}

// callShutdown 通知插件关停；占位实现直接返回。
func (l *nativeLib) callShutdown(api *pluginAPIRaw) {}
