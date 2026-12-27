package pluginhost

import (
	"fmt"
	"log/slog"
)

// 本文件是「宿主 -> 第三方插件」调用边界的公共兜底逻辑。
//
// 第三方插件可能来自两类来源：
//   - 进程内实现（InMemoryPlugin 等 Go 插件）；
//   - 原生动态库（Go c-shared / C / C++ / Rust）。
//
// 无论哪一种，插件侧的异常都不允许冒泡到事件总线与主循环，
// 否则整个 bot 进程会被掀翻。因此所有插件调用边界都必须 recover，
// 并把 panic 转换成 error 上报给调用方（同时写日志）。
//
// 能力边界（必须说清楚）：
// Go c-shared 插件在**它自己的 Go 运行时**里 panic，属于插件进程内的致命错误，
// 宿主无法跨运行时 recover（那种情况会直接终止整个进程）。
// 本边界能兜住的是：
//  1. 进程内插件实现（Go 插件 / 测试替身）的 panic；
//  2. 宿主侧在调用前后执行的代码（符号解析、C 字符串拷贝、载荷编码等）的 panic。
//
// 这两类恰好覆盖了宿主真正能控制的部分：宿主不能替插件的运行时兜底，
// 但可以保证「宿主自己的代码」不会因为插件的异常而崩掉。

// pluginBoundary 在插件调用边界兜住 panic，并把 panic 转换成 error。
//
// 返回值语义：
//   - out 为零值：panic 发生前的部分结果一律作废（插件可能只写了一半）；
//   - err 非 nil：调用方可以正常处理，不会有 panic 继续冒泡。
//
// 插件路径与调用方法都会写进错误信息与日志，方便定位是哪个插件、哪个方法炸了。
// logger 为 nil 时回退到 slog.Default()，保证日志不会被静默丢弃。
func pluginBoundary[T any](pluginPath, method string, logger *slog.Logger, fn func() (T, error)) (out T, err error) {
	if logger == nil {
		logger = slog.Default()
	}
	defer func() {
		if r := recover(); r != nil {
			// panic 被兜住：清零返回值并转成 error，让调用方能正常处理。
			var zero T
			out = zero
			err = fmt.Errorf("plugin %s call %q panicked: %v", pluginPath, method, r)
			logger.Error("plugin call panic contained",
				"plugin", pluginPath, "method", method, "err", r)
		}
	}()
	return fn()
}
