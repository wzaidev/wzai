package chatutils

import (
	"testing"
	"time"
)

func TestTranslateTimestampToHumanReadable(t *testing.T) {
	ts := float64(time.Date(2024, 1, 15, 14, 30, 0, 0, time.UTC).Unix())
	local := time.Unix(int64(ts), 0).Local()

	if got := TranslateTimestampToHumanReadable(ts, "normal"); got != local.Format("2006-01-02 15:04:05") {
		t.Fatalf("normal 模式格式错误: %q", got)
	}
	if got := TranslateTimestampToHumanReadable(ts, "normal_no_YMD"); got != local.Format("15:04:05") {
		t.Fatalf("normal_no_YMD 模式格式错误: %q", got)
	}
	if got := TranslateTimestampToHumanReadable(ts, "lite"); got != local.Format("15:04:05") {
		t.Fatalf("lite 模式格式错误: %q", got)
	}
}

func TestTranslateTimestampToHumanReadable_Relative(t *testing.T) {
	now := float64(time.Now().Unix())
	if got := TranslateTimestampToHumanReadable(now, "relative"); got != "刚刚" {
		t.Fatalf("刚刚 应返回 刚刚, 实际 %q", got)
	}

	past := float64(time.Now().Add(-120 * time.Second).Unix())
	if got := TranslateTimestampToHumanReadable(past, "relative"); got != "2分钟前" {
		t.Fatalf("2 分钟前应返回 2分钟前, 实际 %q", got)
	}
}

func TestTruncateMessage(t *testing.T) {
	if got := TruncateMessage("短消息", 20); got != "短消息" {
		t.Fatalf("短消息不应截断: %q", got)
	}
	long := "这是一条很长的消息需要被截断掉"
	got := TruncateMessage(long, 5)
	if len([]rune(got)) != 8 { // 5 字符 + "..."
		t.Fatalf("截断后长度应为 8, 实际 %d: %q", len([]rune(got)), got)
	}
}

func TestGetWesternRatio(t *testing.T) {
	if r := GetWesternRatio("hello world"); r != 1.0 {
		t.Fatalf("纯英文比例应为 1.0, 实际 %v", r)
	}
	if r := GetWesternRatio("你好世界"); r != 0.0 {
		t.Fatalf("纯中文比例应为 0.0, 实际 %v", r)
	}
	r := GetWesternRatio("hello 你好")
	if r <= 0 || r >= 1 {
		t.Fatalf("混合文本比例应在 (0,1), 实际 %v", r)
	}
}

func TestCalculateTypingTime_SingleChinese(t *testing.T) {
	// 单个中文字符使用 3 倍时间 + 0.3 回车。
	p := DefaultTypingParams()
	got := CalculateTypingTime("你", false, false, p)
	expected := p.ChineseTime*3 + 0.3
	if got != expected {
		t.Fatalf("单字时间应为 %v, 实际 %v", expected, got)
	}
}

func TestCalculateTypingTime_Emoji(t *testing.T) {
	p := DefaultTypingParams()
	got := CalculateTypingTime("anything", true, false, p)
	if got != p.TypingSpeed {
		t.Fatalf("emoji 固定 1 秒再乘速度, 实际 %v", got)
	}
}

func TestCalculateTypingTime_ZeroSpeed(t *testing.T) {
	p := DefaultTypingParams()
	p.TypingSpeed = 0
	if got := CalculateTypingTime("你好", false, false, p); got != 0 {
		t.Fatalf("typing_speed <= 0 应返回 0, 实际 %v", got)
	}
}

func TestParsePlatformAccounts(t *testing.T) {
	result := ParsePlatformAccounts([]string{"tg:123456789", "wx:wxid123", "invalid", "qq:"})
	if result["tg"] != "123456789" {
		t.Fatalf("tg 账号应为 123456789, 实际 %q", result["tg"])
	}
	if result["wx"] != "wxid123" {
		t.Fatalf("wx 账号应为 wxid123, 实际 %q", result["wx"])
	}
	if _, ok := result["invalid"]; ok {
		t.Fatal("无冒号的条目不应出现")
	}
	if _, ok := result["qq"]; ok {
		t.Fatal("空账号不应出现")
	}
}

func TestProtectAndRecoverKaomoji(t *testing.T) {
	text := "你好(≧▽≦)世界"
	protected, mapping := ProtectKaomoji(text)
	if len(mapping) == 0 {
		t.Fatal("应识别到颜文字")
	}
	for _, v := range mapping {
		if v == "" {
			t.Fatal("颜文字不应为空")
		}
	}
	recovered := RecoverKaomoji([]string{protected}, mapping)
	if recovered[0] != text {
		t.Fatalf("恢复后应与原文一致: %q != %q", recovered[0], text)
	}
}

func TestProtectKaomoji_SkipEmojiPlaceholder(t *testing.T) {
	// [表情包: xxx] 不应被当作颜文字保护。
	text := "这是[表情包: 开心]消息"
	_, mapping := ProtectKaomoji(text)
	for _, v := range mapping {
		if v == "[表情包: 开心]" {
			t.Fatal("表情包占位符不应被保护")
		}
	}
}

func TestFormatOnlineTime(t *testing.T) {
	if got := FormatOnlineTime(65); got != "1分钟5秒" {
		t.Fatalf("65 秒应为 1分钟5秒, 实际 %q", got)
	}
	if got := FormatOnlineTime(3661); got != "1小时1分钟1秒" {
		t.Fatalf("3661 秒应为 1小时1分钟1秒, 实际 %q", got)
	}
	if got := FormatOnlineTime(90000); got != "1天1小时0分钟0秒" {
		t.Fatalf("90000 秒应为 1天1小时0分钟0秒, 实际 %q", got)
	}
}

func TestFormatLargeNumber(t *testing.T) {
	if got := FormatLargeNumber(9999, false); got != "9999" {
		t.Fatalf("9999 应原样返回, 实际 %q", got)
	}
	if got := FormatLargeNumber(10000, false); got != "10K" {
		t.Fatalf("10000 应为 10K, 实际 %q", got)
	}
	if got := FormatLargeNumber(12000, false); got != "12K" {
		t.Fatalf("12000 应为 12K, 实际 %q", got)
	}
}

func TestNormalizePromptCacheTokens(t *testing.T) {
	hit, miss := NormalizePromptCacheTokens(100, 80, 0)
	if hit != 80 || miss != 20 {
		t.Fatalf("应补齐 miss, hit=%d miss=%d", hit, miss)
	}
	hit, miss = NormalizePromptCacheTokens(100, 0, 0)
	if miss != 100 {
		t.Fatalf("无缓存时应全部算 miss, miss=%d", miss)
	}
}

func TestFormatCacheHitRate(t *testing.T) {
	if got := FormatCacheHitRate(0, 0); got != "N/A" {
		t.Fatalf("无数据应为 N/A, 实际 %q", got)
	}
	if got := FormatCacheHitRate(80, 20); got != "80%" {
		t.Fatalf("80/20 应为 80%%, 实际 %q", got)
	}
}

func TestBuildLLMOwnerDistribution(t *testing.T) {
	values := map[string]float64{
		"replyer":        1.0,
		"plugin.foo":     2.0,
		"plugin.bar.asr": 3.0,
	}
	result := BuildLLMOwnerDistribution(values)
	if result["本体"] != 1.0 {
		t.Fatalf("本体应为 1.0, 实际 %v", result["本体"])
	}
	if result["插件 foo"] != 2.0 {
		t.Fatalf("插件 foo 应为 2.0, 实际 %v", result["插件 foo"])
	}
	if result["插件 bar"] != 3.0 {
		t.Fatalf("plugin.bar.asr 应归为 插件 bar, 实际 %v", result["插件 bar"])
	}
}

func TestCollectTimeSeries_Basic(t *testing.T) {
	now := time.Now()
	usage := []StatisticsUsageRecord{
		{
			Timestamp:        now.Add(-1 * time.Hour),
			Cost:             0.5,
			PromptTokens:     100,
			CompletionTokens: 50,
			ModelAssignName:  "test-model",
			RequestType:      "replyer",
		},
	}
	messages := []StatisticsMessageRow{
		{
			StatisticsTime: now.Add(-1 * time.Hour),
			Platform:       "qq",
			UserID:         "bot",
			UserNickname:   "bot",
		},
	}
	online := []OnlineInterval{
		{Start: now.Add(-2 * time.Hour), End: now},
	}
	isBotSelf := func(platform, userID string) bool { return userID == "bot" }

	charts, metrics := CollectTimeSeries(now, now, usage, messages, online, isBotSelf)
	if charts == nil || metrics == nil {
		t.Fatal("应返回非空的图表与指标")
	}
	if _, ok := charts["6h"]; !ok {
		t.Fatal("应包含 6h 图表")
	}
	if _, ok := metrics["24h"]; !ok {
		t.Fatal("应包含 24h 指标")
	}
}
