//go:build !cgo

// 非 cgo 构建：提供一个空的 main，让示例包仍然是一个可构建、可测试的
// main 包（`go build ./...` / `go test ./...` 在 CGO_ENABLED=0 时也能过）。
//
// 真正的插件入口在 cgo_main.go（`//go:build cgo`）：c-shared 构建依赖 cgo，
// 没有 cgo 工具链本来也生成不了动态库。
package main

func main() {}
