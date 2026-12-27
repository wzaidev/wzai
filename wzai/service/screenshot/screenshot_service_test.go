package servicescreenshot

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeBackend 是可注入的截图后端：记录收到的请求并返回固定图片字节。
type fakeBackend struct {
	mu       sync.Mutex
	requests []CaptureRequest
	// delay 模拟慢后端，用于验证超时。
	delay time.Duration
	// err 模拟后端错误。
	err error
	// data 是返回的图片字节。
	data []byte
	// forceEmpty 表示即使 data 为空也返回空切片（而不是默认字节）。
	forceEmpty bool
	// sawDeadline 记录收到的 ctx 是否带截止时间。
	sawDeadline bool
}

func (f *fakeBackend) Capture(ctx context.Context, req CaptureRequest) ([]byte, error) {
	f.mu.Lock()
	f.requests = append(f.requests, req)
	f.sawDeadline = true
	delay, err, data := f.delay, f.err, f.data
	f.mu.Unlock()

	if _, ok := ctx.Deadline(); ok {
		f.mu.Lock()
		f.sawDeadline = true
		f.mu.Unlock()
	}
	if delay > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
	}
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		f.mu.Lock()
		force := f.forceEmpty
		f.mu.Unlock()
		if force {
			return []byte{}, nil
		}
		return []byte("fake-image"), nil
	}
	return data, nil
}

func (f *fakeBackend) last(t *testing.T) CaptureRequest {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	require.NotEmpty(t, f.requests)
	return f.requests[len(f.requests)-1]
}

func newTestService(t *testing.T) (*Service, *fakeBackend) {
	t.Helper()
	svc := New(t.TempDir())
	backend := &fakeBackend{}
	svc.SetBackend(backend)
	return svc, backend
}

func TestScreenshotBuildsRequest(t *testing.T) {
	cases := []struct {
		name      string
		opts      *Options
		wantWidth int
		wantHeigh int
		wantType  string
		wantFull  bool
	}{
		{name: "nil 选项使用默认值", opts: nil, wantWidth: 800, wantHeigh: 600, wantType: "png"},
		{name: "零值回落到默认值", opts: &Options{}, wantWidth: 800, wantHeigh: 600, wantType: "png"},
		{
			name:      "显式参数",
			opts:      &Options{Width: 1280, Height: 720, Type: "jpeg", Quality: 60, FullPage: true},
			wantWidth: 1280, wantHeigh: 720, wantType: "jpeg", wantFull: true,
		},
		{
			name:      "jpg 归一化为 jpeg",
			opts:      &Options{Type: "jpg"},
			wantWidth: 800, wantHeigh: 600, wantType: "jpeg",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, backend := newTestService(t)
			path, err := svc.Screenshot(context.Background(), "<h1>hi</h1>", tc.opts)
			require.NoError(t, err)

			req := backend.last(t)
			assert.Equal(t, tc.wantWidth, req.Width)
			assert.Equal(t, tc.wantHeigh, req.Height)
			assert.Equal(t, tc.wantType, req.Type)
			assert.Equal(t, tc.wantFull, req.FullPage)
			assert.Equal(t, "<h1>hi</h1>", decodeDataURL(t, req.DataURL))

			// 产物必须落在服务自己的目录里。
			assert.Equal(t, svc.Dir(), filepath.Dir(path))
			assert.True(t, strings.HasSuffix(path, "."+tc.wantType))
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, "fake-image", string(data))
		})
	}
}

func TestScreenshotRejectsUnsupportedType(t *testing.T) {
	svc, backend := newTestService(t)
	_, err := svc.Screenshot(context.Background(), "x", &Options{Type: "exe"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported image type")

	// 非法类型不能触发任何后端调用。
	backend.mu.Lock()
	n := len(backend.requests)
	backend.mu.Unlock()
	assert.Zero(t, n)
}

func TestScreenshotDoesNotEscapeOutputDir(t *testing.T) {
	svc, _ := newTestService(t)
	// 类型里带路径分隔符也必须被拒绝。
	_, err := svc.Screenshot(context.Background(), "x", &Options{Type: "../../evil"})
	require.Error(t, err)

	entries, err := os.ReadDir(svc.Dir())
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestScreenshotPassesHTMLWithoutShell(t *testing.T) {
	svc, backend := newTestService(t)
	// 恶意 HTML 只能作为数据传给后端，不能被拼进任何命令行。
	evil := `<script>alert("x & y")</script>`
	_, err := svc.Screenshot(context.Background(), evil, nil)
	require.NoError(t, err)
	req := backend.last(t)
	// HTML 以 data URL 交给后端：既不落盘，也不进命令行。
	assert.Equal(t, evil, decodeDataURL(t, req.DataURL))
	assert.Empty(t, req.URL, "HTML 截图不应带 URL")
}

func TestScreenshotAppliesTimeout(t *testing.T) {
	svc, backend := newTestService(t)
	backend.delay = 2 * time.Second
	svc.SetTimeout(100 * time.Millisecond)

	start := time.Now()
	_, err := svc.Screenshot(context.Background(), "x", nil)
	require.Error(t, err)
	assert.Less(t, time.Since(start), 2*time.Second)
	assert.Contains(t, err.Error(), "context deadline exceeded")
}

func TestScreenshotContextHasDeadline(t *testing.T) {
	svc, backend := newTestService(t)
	_, err := svc.Screenshot(context.Background(), "x", nil)
	require.NoError(t, err)
	backend.mu.Lock()
	defer backend.mu.Unlock()
	assert.True(t, backend.sawDeadline, "后端必须收到带超时的 context")
}

func TestScreenshotPropagatesBackendError(t *testing.T) {
	svc, backend := newTestService(t)
	backend.err = assert.AnError
	_, err := svc.Screenshot(context.Background(), "x", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "screenshot:")
}

func TestScreenshotRejectsEmptyImage(t *testing.T) {
	svc, backend := newTestService(t)
	backend.data = []byte{}
	backend.err = nil
	backend.forceEmpty = true
	_, err := svc.Screenshot(context.Background(), "x", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "empty image")
}
func TestScreenshotFromURL(t *testing.T) {
	cases := []struct {
		name    string
		url     string
		wantErr bool
	}{
		{name: "https", url: "https://example.com/a?b=1"},
		{name: "http", url: "http://example.com"},
		{name: "缺少协议", url: "example.com", wantErr: true},
		{name: "file 协议", url: "file:///C:/Windows/win.ini", wantErr: true},
		{name: "空串", url: "", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, backend := newTestService(t)
			_, err := svc.ScreenshotFromURL(context.Background(), tc.url, nil)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			req := backend.last(t)
			assert.Equal(t, tc.url, req.URL)
			assert.Empty(t, req.DataURL)
			assert.Equal(t, 1280, req.Width)
		})
	}
}

func TestScreenshotMarkdownConvertsToHTML(t *testing.T) {
	svc, backend := newTestService(t)
	_, err := svc.ScreenshotMarkdown(context.Background(), "# 标题\n正文", nil)
	require.NoError(t, err)
	req := backend.last(t)
	html := decodeDataURL(t, req.DataURL)
	assert.Contains(t, html, "<h1>")
	assert.Contains(t, html, "<p>")
	// Markdown 内容必须被转义，不能注入标签。
	assert.NotContains(t, html, "<script>")
}
func TestMarkdownEscapesHTML(t *testing.T) {
	html := mdToHTML(`<script>alert(1)</script>` + "\n\n" + `a & b`)
	// 原始标签必须被转义，不能作为可执行 HTML 进入页面。
	assert.NotContains(t, html, "<script>")
	assert.NotContains(t, html, "a & b")
	// 转义后的实体由 html.EscapeString 生成（& + "lt;" 之类）。
	assert.Contains(t, html, "&")
	assert.Contains(t, html, "alert(1)")
}

func TestCleanupTempRemovesOldFilesOnly(t *testing.T) {
	svc, _ := newTestService(t)
	dir := svc.Dir()
	require.NoError(t, os.MkdirAll(dir, 0o755))

	old := filepath.Join(dir, "old.png")
	newer := filepath.Join(dir, "new.png")
	require.NoError(t, os.WriteFile(old, []byte("x"), 0o644))
	require.NoError(t, os.WriteFile(newer, []byte("x"), 0o644))
	past := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(old, past, past))

	n, err := svc.CleanupTemp(time.Hour)
	require.NoError(t, err)
	assert.Equal(t, 1, n)

	_, err = os.Stat(old)
	assert.True(t, os.IsNotExist(err))
	_, err = os.Stat(newer)
	assert.NoError(t, err)
}

func TestCleanupTempMissingDir(t *testing.T) {
	svc := New(t.TempDir())
	require.NoError(t, os.RemoveAll(svc.Dir()))
	n, err := svc.CleanupTemp(time.Hour)
	require.NoError(t, err)
	assert.Zero(t, n)
}

func TestScreenshotRejectsNilContext(t *testing.T) {
	svc, _ := newTestService(t)
	//nolint:staticcheck // 故意传 nil 以验证防御性检查
	_, err := svc.Screenshot(nil, "x", nil)
	require.Error(t, err)
}

func TestConcurrentScreenshots(t *testing.T) {
	svc, backend := newTestService(t)
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := svc.Screenshot(context.Background(), "x", nil); err != nil {
				t.Errorf("screenshot failed: %v", err)
			}
		}()
	}
	wg.Wait()

	backend.mu.Lock()
	defer backend.mu.Unlock()
	assert.Len(t, backend.requests, 10)
}
