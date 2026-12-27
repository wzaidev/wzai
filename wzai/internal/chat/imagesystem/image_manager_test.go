package imagesystem

import (
	"context"
	"testing"
)

// mockVLMClient 是测试用 VLMClient。
type mockVLMClient struct {
	desc string
	err  error
}

func (m *mockVLMClient) GenerateImageDescription(ctx context.Context, imageBase64, imageFormat, prompt string) (string, error) {
	return m.desc, m.err
}

// mockVLMConfig 是测试用 VLMConfigProvider。
type mockVLMConfig struct {
	configured bool
}

func (m *mockVLMConfig) IsVLMTaskConfigured() bool { return m.configured }

func TestDetectImageFormat(t *testing.T) {
	cases := []struct {
		data []byte
		want string
	}{
		{[]byte{0x89, 0x50, 0x4E, 0x47}, "png"},
		{[]byte{0xFF, 0xD8, 0xFF, 0xE0}, "jpg"},
		{[]byte{0x47, 0x49, 0x46, 0x38}, "gif"},
		{[]byte("RIFF\x00\x00\x00\x00WEBP"), "webp"},
		{[]byte{0x42, 0x4D, 0x00, 0x00}, "bmp"},
		{[]byte("\x00\x00\x00\x0cftypavif"), "avif"},
		{[]byte("unknown"), "png"},
		{[]byte{}, "png"},
	}
	for _, c := range cases {
		if got := detectImageFormat(c.data); got != c.want {
			t.Fatalf("detectImageFormat(%v) = %q, want %q", c.data, got, c.want)
		}
	}
}

func TestSha256Hex(t *testing.T) {
	hex := sha256Hex([]byte("test"))
	if len(hex) != 64 {
		t.Fatalf("SHA256 hex 应为 64 字符, 实际 %d", len(hex))
	}
}

func TestHashNormalize(t *testing.T) {
	if got := hashNormalize("  abc  "); got != "abc" {
		t.Fatalf("应去除空白, 实际 %q", got)
	}
	if got := hashNormalize(""); got != "" {
		t.Fatalf("空字符串应返回空, 实际 %q", got)
	}
}

func TestTrimSpaces(t *testing.T) {
	if got := trimSpaces("  hello  "); got != "hello" {
		t.Fatalf("应去除空白, 实际 %q", got)
	}
}

func TestFileExists_NotExists(t *testing.T) {
	if fileExists("/nonexistent/path/that/should/not/exist") {
		t.Fatal("不存在的路径应返回 false")
	}
}

func TestImageCacheCleanupResult_Changed(t *testing.T) {
	var r ImageCacheCleanupResult
	if r.Changed() {
		t.Fatal("空结果不应有变更")
	}
	r.RemovedFiles = 1
	if !r.Changed() {
		t.Fatal("有变更时应返回 true")
	}
}

func TestIntervalSeconds(t *testing.T) {
	// 24 小时应返回 86400 秒。
	cfg := imageCacheCleanupConfig(24, true, 30, 7)
	if got := IntervalSeconds(cfg); got != 86400 {
		t.Fatalf("24 小时应为 86400 秒, 实际 %v", got)
	}
	// 小于 60 秒应返回 60。
	cfg = imageCacheCleanupConfig(0.001, true, 30, 7)
	if got := IntervalSeconds(cfg); got != 60 {
		t.Fatalf("最小应为 60 秒, 实际 %v", got)
	}
}

func TestMaiImage_Defaults(t *testing.T) {
	img := &MaiImage{FileHash: "abc"}
	if img.VLMProcessed {
		t.Fatal("默认不应已处理")
	}
}

func TestImageManager_GetCachedImageDescription_EmptyHash(t *testing.T) {
	m := NewImageManager(nil, &mockVLMConfig{configured: false}, "")
	// 空哈希应返回空字符串。
	if desc := m.GetCachedImageDescription(context.Background(), ""); desc != "" {
		t.Fatalf("空哈希应返回空, 实际 %q", desc)
	}
}

func TestImageManager_Shutdown(t *testing.T) {
	m := NewImageManager(nil, &mockVLMConfig{configured: false}, "")
	// 不应 panic。
	m.Shutdown(context.Background())
}
