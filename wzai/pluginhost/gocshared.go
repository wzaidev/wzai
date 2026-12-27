package pluginhost

// 本文件识别「Go c-shared 插件」并给出安全卸载策略。
//
// 背景：Go 的 -buildmode=c-shared 会把一整套 Go 运行时链接进动态库。
// 这种插件被宿主 LoadLibrary/dlopen 进来之后，宿主进程里就同时存在两套 Go 运行时。
// 若在插件自己的运行时仍然存活时把动态库卸载（FreeLibrary / dlclose），
// 插件运行时残留的线程、finalizer、TLS 回调可能继续执行已经 unmap 的代码，
// 导致进程以 0xC0000005（访问冲突）崩溃。
//
// 因此策略是：
//   - 纯 C/C++/Rust 插件：正常卸载（FreeLibrary / dlclose），没有这个问题；
//   - Go c-shared 插件：只做「逻辑关闭」（不再接受调用），**不**卸载动态库，
//     让模块一直映射到进程退出为止 —— 这是 Go c-shared 官方支持的做法。

import (
	"debug/buildinfo"
	"strings"
)

// isGoSharedLibrary 判断给定的动态库是否为 Go c-shared 构建产物。
//
// 判定方式：读取 Go 内嵌的 build info，检查 -buildmode 是否为 c-shared。
// 非 Go 动态库没有 build info，buildinfo.ReadFile 会返回错误，此时返回 false
// （按普通 C 插件处理，可以安全卸载）。
//
// 读取失败也按“非 Go c-shared”处理：宁可多卸载一次普通 C 插件，
// 也不要因为检测失败而永久泄漏一个普通插件的模块引用。
func isGoSharedLibrary(path string) bool {
	bi, err := buildinfo.ReadFile(path)
	if err != nil || bi == nil {
		return false
	}
	for _, s := range bi.Settings {
		if s.Key == "-buildmode" && strings.EqualFold(strings.TrimSpace(s.Value), "c-shared") {
			return true
		}
	}
	return false
}
