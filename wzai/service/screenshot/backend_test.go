package servicescreenshot

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// decodeDataURL 还原 data:text/html;base64,... 里的 HTML 内容。
func decodeDataURL(t *testing.T, dataURL string) string {
	t.Helper()
	const prefix = "data:text/html;base64,"
	require.True(t, strings.HasPrefix(dataURL, prefix),
		"必须是以 %s 开头的 data URL，实际得到 %q", prefix, dataURL)
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(dataURL, prefix))
	require.NoError(t, err, "data URL 的 base64 部分必须可解码")
	return string(raw)
}

// recordingBackend 记录收到的请求、context 截止时间与后端返回值。
type recordingBackend struct {
	mu       sync.Mutex
	requests []CaptureRequest
	// deadline 是后端收到的 context 截止时间。
	deadline time.Time
	hasDL    bool
	// data 是返回的图片字节；为空且 err 为 nil 时返回空切片。
	data []byte
	// err 是后端返回的错误。
	err error
}

func (b *recordingBackend) Capture(ctx context.Context, req CaptureRequest) ([]byte, error) {
	b.mu.Lock()
	b.requests = append(b.requests, req)
	if dl, ok := ctx.Deadline(); ok {
		b.deadline = dl
		b.hasDL = true
	}
	data, err := b.data, b.err
	b.mu.Unlock()

	if err != nil {
		return nil, err
	}
	return data, nil
}

func (b *recordingBackend) last(t *testing.T) CaptureRequest {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	require.NotEmpty(t, b.requests)
	return b.requests[len(b.requests)-1]
}

// TestBackendReceivesNormalisedRequest 确认后端拿到的请求已经归一化：格式
// 只有 png/jpeg、尺寸已填默认值、超时已生效，HTML 以 data URL 形式给出
// （不落盘、不进命令行）。
func TestBackendReceivesNormalisedRequest(t *testing.T) {
	cases := []struct {
		name      string
		opts      *Options
		html      string
		wantType  string
		wantWidth int
		wantHeigh int
		wantFull  bool
	}{
		{
			name:      "默认选项归一化为 png",
			opts:      nil,
			html:      "<h1>hello</h1>",
			wantType:  "png",
			wantWidth: 800,
			wantHeigh: 600,
		},
		{
			name:      "大写 PNG 归一化为小写",
			opts:      &Options{Type: " PNG "},
			html:      "<p>x</p>",
			wantType:  "png",
			wantWidth: 800,
			wantHeigh: 600,
		},
		{
			name:      "jpg 归一化为 jpeg",
			opts:      &Options{Type: "jpg", Width: 1280, Height: 720, FullPage: true},
			html:      "<p>y</p>",
			wantType:  "jpeg",
			wantWidth: 1280,
			wantHeigh: 720,
			wantFull:  true,
		},
		{
			name:      "jpeg 保持不变",
			opts:      &Options{Type: "jpeg"},
			html:      "<p>z</p>",
			wantType:  "jpeg",
			wantWidth: 800,
			wantHeigh: 600,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := New(t.TempDir())
			backend := &recordingBackend{data: []byte("fake-image")}
			svc.SetBackend(backend)
			const timeout = 7 * time.Second
			svc.SetTimeout(timeout)

			before := time.Now()
			path, err := svc.Screenshot(context.Background(), tc.html, tc.opts)
			require.NoError(t, err)

			req := backend.last(t)

			// 格式：只能是 png|jpeg，绝不能带路径分隔符。
			assert.Equal(t, tc.wantType, req.Type)
			assert.Contains(t, []string{"png", "jpeg"}, req.Type)
			assert.NotContains(t, req.Type, "/")
			assert.NotContains(t, req.Type, "\\")

			// 尺寸：缺省值已填好。
			assert.Equal(t, tc.wantWidth, req.Width)
			assert.Equal(t, tc.wantHeigh, req.Height)
			assert.Equal(t, tc.wantFull, req.FullPage)

			// 超时：后端拿到的 context 必须带截止时间。
			backend.mu.Lock()
			hasDL, deadline := backend.hasDL, backend.deadline
			backend.mu.Unlock()
			require.True(t, hasDL, "后端必须收到带截止时间的 context")
			assert.WithinDuration(t, before.Add(timeout), deadline, 2*time.Second,
				"截止时间应约等于调用时刻 + 配置的超时")

			// HTML 以 data URL 形式交给后端。
			assert.Empty(t, req.URL, "HTML 截图不应带 URL")
			assert.Equal(t, tc.html, decodeDataURL(t, req.DataURL),
				"data URL 必须还原出原始 HTML")

			// HTML 没有落盘：输出目录里只有最终那张图片。
			entries, err := os.ReadDir(svc.Dir())
			require.NoError(t, err)
			require.Len(t, entries, 1, "输出目录里只能有最终图片，不能有 HTML 临时文件")
			assert.Equal(t, filepath.Base(path), entries[0].Name())
			assert.NotContains(t, entries[0].Name(), ".html")

			// 原始 HTML 不会以明文出现在任何落盘文件里。
			stored, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.NotContains(t, string(stored), tc.html)
		})
	}
}

// TestBackendErrorIsPropagatedWithContext 确认后端报错时，错误信息里带着
// 失败阶段（capture / decode / write），而不是一个笼统的 "failed"。
func TestBackendErrorIsPropagatedWithContext(t *testing.T) {
	cases := []struct {
		name string
		// setup 负责构造服务并让指定阶段失败。
		setup func(t *testing.T, svc *Service, backend *recordingBackend)
		// wantStage 是期望出现在错误信息里的阶段标记。
		wantStage string
		// wantDetail 是期望出现在错误信息里的细节。
		wantDetail string
	}{
		{
			name: "渲染阶段失败",
			setup: func(t *testing.T, svc *Service, backend *recordingBackend) {
				backend.err = errors.New("chrome crashed")
			},
			wantStage:  "capture",
			wantDetail: "chrome crashed",
		},
		{
			name: "解码阶段失败",
			setup: func(t *testing.T, svc *Service, backend *recordingBackend) {
				// 后端返回空图片：解码阶段必须报错。
				backend.data = []byte{}
			},
			wantStage:  "decode",
			wantDetail: "empty image",
		},
		{
			name: "写盘阶段失败",
			setup: func(t *testing.T, svc *Service, backend *recordingBackend) {
				// 把输出目录占成一个普通文件，落盘必然失败。
				require.NoError(t, os.RemoveAll(svc.Dir()))
				require.NoError(t, os.WriteFile(svc.Dir(), []byte("block"), 0o644))
			},
			wantStage:  "write",
			wantDetail: "output dir",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := New(t.TempDir())
			backend := &recordingBackend{data: []byte("fake-image")}
			svc.SetBackend(backend)
			tc.setup(t, svc, backend)

			_, err := svc.Screenshot(context.Background(), "<h1>x</h1>", nil)
			require.Error(t, err, "失败必须以错误形式返回")

			msg := err.Error()
			// 必须能看出是哪一步失败。
			assert.Contains(t, msg, tc.wantStage,
				"错误信息必须标明失败阶段 %q，实际得到 %q", tc.wantStage, msg)
			// 必须带上底层细节，不能只有一句笼统的 "failed"。
			assert.Contains(t, msg, tc.wantDetail,
				"错误信息必须带上底层细节 %q，实际得到 %q", tc.wantDetail, msg)
			assert.NotContains(t, strings.ToLower(msg), "failed",
				"错误信息不能只是一个没有信息量的 \"failed\"")
			// 原始错误仍然要能被上层识别（errors.Is 依然可用）。
			if tc.wantStage == "capture" {
				assert.True(t, errors.Is(err, backend.err),
					"后端原始错误必须被保留，便于上层用 errors.Is 判断")
			}
		})
	}
}
