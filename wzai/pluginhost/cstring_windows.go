//go:build windows

package pluginhost

import (
	"fmt"
	"runtime"
	"syscall"
	"unsafe"
)

// maxCStringLen 限制单个插件返回 C 字符串的最大长度（64 KiB），
// 防止异常插件返回超长/未终止字符串时导致宿主分配过大内存。
const maxCStringLen = 64 << 10

var (
	ntdll             = syscall.NewLazyDLL("ntdll.dll")
	procRtlMoveMemory = ntdll.NewProc("RtlMoveMemory")
	procLstrlenA      = kernel32.NewProc("lstrlenA")
)

// CopyCString 复制位于 addr 的、以 NUL 结尾的 C 字符串并返回其 Go 副本。
//
// 该函数仅在 Windows 构建中存在，导出是为了让外部测试包
// （package pluginhost_test）能够复用与生产加载器完全一致的读串逻辑。
//
// 为什么全程不把 uintptr 还原成 unsafe.Pointer：
//  1. go vet 的 unsafeptr 规则禁止把来自外部的 uintptr 直接转成 unsafe.Pointer，
//     因为 uintptr 不携带 GC 可见的指针信息，转出来之后就是悬垂指针；
//  2. 插件返回的字符串地址由插件自己分配和管理（其生命周期只到下一次调用），
//     Go 堆的 GC 既看不到它、也无法为它保活；
//  3. 因此这里始终把地址当作“整数地址”传递：用 lstrlenA 取长度（该 API 接受
//     地址整数），再用 RtlMoveMemory 把内容拷贝到 Go 分配的缓冲区
//     （目标缓冲区是 Go 堆上的真实指针，方向为 Go 指针 -> uintptr，属于安全用法）。
//
// 调用方需保证 addr 在本次调用期间仍然有效（例如插件在下一次调用前不会释放该字符串）。
func CopyCString(addr uintptr) (string, error) {
	if addr == 0 {
		return "", fmt.Errorf("nil C string pointer")
	}
	n, _, _ := procLstrlenA.Call(addr)
	if n == 0 {
		return "", nil
	}
	if n > maxCStringLen {
		return "", fmt.Errorf("C string too long: %d bytes (limit %d)", n, maxCStringLen)
	}
	buf := make([]byte, n)
	// 目标缓冲区是 Go 堆上的真实指针，取地址得到 uintptr 供 RtlMoveMemory 使用；
	// 这是安全的方向（Go 指针 -> uintptr），不存在悬垂问题。
	dst := uintptr(unsafe.Pointer(&buf[0]))
	procRtlMoveMemory.Call(dst, addr, n)
	// 拷贝期间 GC 不移动对象，这里显式保活目标缓冲区。
	runtime.KeepAlive(buf)
	return string(buf), nil
}
