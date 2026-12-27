//go:build windows

package pluginhost_test

import (
	"testing"
	"unsafe"

	"github.com/wzai/wzai/pluginhost"
)

// TestCopyCString 验证 Windows C 字符串读取助手的边界行为。
func TestCopyCString(t *testing.T) {
	// 空地址 -> 错误。
	if _, err := pluginhost.CopyCString(0); err == nil {
		t.Fatal("空指针应返回错误")
	}

	// 构造一个含 NUL 的 C 字符串缓冲区并读取它。
	// 这里用 syscall.BytePtrFromString 风格的 Go 缓冲区，
	// 其地址取自 Go 堆（Go 指针 -> uintptr 的安全方向）。
	buf := append([]byte("hello wzai"), 0)
	addr := uintptr(unsafe.Pointer(&buf[0]))
	got, err := pluginhost.CopyCString(addr)
	if err != nil {
		t.Fatalf("读取 C 字符串失败: %v", err)
	}
	if got != "hello wzai" {
		t.Fatalf("读到的内容异常: %q", got)
	}

	// 空字符串（首字节就是 NUL）-> 空串且无错误。
	empty := []byte{0}
	got, err = pluginhost.CopyCString(uintptr(unsafe.Pointer(&empty[0])))
	if err != nil {
		t.Fatalf("读取空 C 字符串失败: %v", err)
	}
	if got != "" {
		t.Fatalf("应读到空串，实际 %q", got)
	}
}
