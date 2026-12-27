// Package htmlrender 提供 HTML 渲染服务的接口定义。
//
// 对应 Python 版 src/services/html_render_service.py：
// Python 版使用 Playwright 浏览器渲染 HTML 为 PNG。
// Go 版只定义接口与请求/结果结构，具体浏览器集成由 webui 或 desktop 层实现。
package htmlrender

import (
	"context"
	"errors"
)

// ErrNotConfigured 表示没有可用的 HTML 渲染器（未配置浏览器）。
var ErrNotConfigured = errors.New("htmlrender: 未配置浏览器渲染器")

// RenderRequest 描述一次 HTML 转 PNG 请求，对应 Python 版 HtmlRenderRequest。
type RenderRequest struct {
	HTML              string
	Selector          string
	ViewportWidth     int
	ViewportHeight    int
	DeviceScaleFactor float64
	FullPage          bool
	OmitBackground    bool
	WaitUntil         string
	WaitForSelector   string
	WaitForTimeoutMs  int
	TimeoutMs         int
	AllowNetwork      bool
}

// RenderResult 描述一次 HTML 转 PNG 的输出，对应 Python 版 HtmlRenderResult。
type RenderResult struct {
	ImageBase64 string
	MimeType    string
	Width       int
	Height      int
	RenderMs    int64
}

// Renderer 是 HTML 渲染接口。
type Renderer interface {
	Render(ctx context.Context, req *RenderRequest) (*RenderResult, error)
	Available(ctx context.Context) bool
}

// NoopRenderer 是空实现，用于未配置浏览器时。
type NoopRenderer struct{}

// Render 返回未实现错误。
//
// 之前这里返回的是 (nil, nil)：既没有结果也没有错误，
// 调用方只判断 err 的话就会拿到一个 nil 的 *RenderResult 并解引用它 ——
// panic。与函数自己的注释（「返回未实现错误」）也不符。
func (n *NoopRenderer) Render(ctx context.Context, req *RenderRequest) (*RenderResult, error) {
	return nil, ErrNotConfigured
}

// Available 返回 false。
func (n *NoopRenderer) Available(ctx context.Context) bool { return false }
