package chatutils

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/maibot/maibot/internal/config"
)

func TestBanFilter_CheckBanWords(t *testing.T) {
	filter, err := NewBanFilter(config.MessageReceiveConfig{
		BanWords:     []string{"垃圾", "广告"},
		BanMsgsRegex: []string{},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	banned, word := filter.CheckBanWords("这是一条垃圾消息")
	if !banned || word != "垃圾" {
		t.Fatalf("应命中过滤词 垃圾, banned=%v word=%q", banned, word)
	}

	banned, word = filter.CheckBanWords("正常消息")
	if banned {
		t.Fatalf("不应命中过滤词: word=%q", word)
	}

	// 空文本直接放行。
	banned, _ = filter.CheckBanWords("")
	if banned {
		t.Fatal("空文本不应命中过滤词")
	}
}

func TestBanFilter_CheckBanRegex(t *testing.T) {
	filter, err := NewBanFilter(config.MessageReceiveConfig{
		BanWords:     []string{},
		BanMsgsRegex: []string{`https?://`},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	banned, pattern := filter.CheckBanRegex("访问 http://example.com")
	if !banned || pattern != `https?://` {
		t.Fatalf("应命中正则, banned=%v pattern=%q", banned, pattern)
	}

	banned, _ = filter.CheckBanRegex("纯文本消息")
	if banned {
		t.Fatal("不应命中正则")
	}
}

func TestBanFilter_InvalidRegex(t *testing.T) {
	_, err := NewBanFilter(config.MessageReceiveConfig{
		BanMsgsRegex: []string{`(`}, // 非法正则
	})
	if err == nil {
		t.Fatal("非法正则应返回错误")
	}
}

func TestBanFilter_Check(t *testing.T) {
	filter, _ := NewBanFilter(config.MessageReceiveConfig{
		BanWords:     []string{"垃圾"},
		BanMsgsRegex: []string{`https?://`},
	})

	banned, hit, kind := filter.Check("垃圾消息")
	assert.True(t, banned)
	assert.Equal(t, "垃圾", hit)
	assert.Equal(t, "word", kind)

	banned, hit, kind = filter.Check("http://x.com")
	assert.True(t, banned)
	assert.Equal(t, `https?://`, hit)
	assert.Equal(t, "regex", kind)

	banned, _, _ = filter.Check("正常")
	assert.False(t, banned)
}

func TestBanFilter_NilSafe(t *testing.T) {
	var filter *BanFilter
	banned, _ := filter.CheckBanWords("任意文本")
	assert.False(t, banned)
}
