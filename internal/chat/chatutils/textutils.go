// Package chatutils 移植 Python 版 src/chat/utils/* 的纯逻辑工具。
//
// 该包只依赖标准库与冻结的基础包（config/llm），不导入任何其他业务包，
// 因此可以被 messagereceive / replyer / services 等上层安全复用。
package chatutils

import (
	"math"
	"strings"
	"time"
	"unicode"
)

// IsEnglishLetter 判断字符是否为英文字母（忽略大小写）。
//
// 对应 Python：utils.is_english_letter。
func IsEnglishLetter(r rune) bool {
	lr := unicode.ToLower(r)
	return lr >= 'a' && lr <= 'z'
}

// GetWesternRatio 计算段落中字母数字字符的西文比例。
//
// 对应 Python：utils.get_western_ratio。只统计 unicode 字母/数字，
// 忽略标点与空白；没有任何字母数字时返回 0。
func GetWesternRatio(paragraph string) float64 {
	total := 0
	western := 0
	for _, r := range paragraph {
		if !unicode.IsLetter(r) && !unicode.IsNumber(r) {
			continue
		}
		total++
		if IsEnglishLetter(r) {
			western++
		}
	}
	if total == 0 {
		return 0
	}
	return float64(western) / float64(total)
}

// TruncateMessage 截断消息，使其不超过指定长度。
//
// 对应 Python：utils.truncate_message。
func TruncateMessage(message string, maxLength int) string {
	if maxLength < 0 {
		maxLength = 0
	}
	r := []rune(message)
	if len(r) > maxLength {
		return string(r[:maxLength]) + "..."
	}
	return message
}

// TypingParams 是打字时间计算参数。
//
// 对应 Python：utils.calculate_typing_time 的参数与
// response_post_process.typing_speed 配置。
type TypingParams struct {
	ChineseTime float64
	EnglishTime float64
	TypingSpeed float64
}

// DefaultTypingParams 返回与 Python 默认值一致的参数。
func DefaultTypingParams() TypingParams {
	return TypingParams{ChineseTime: 0.3, EnglishTime: 0.15, TypingSpeed: 1}
}

// CalculateTypingTime 计算输入字符串所需时间。
//
// 对应 Python：utils.calculate_typing_time。
//   - 只有一个中文字符时使用 3 倍中文时间，并额外加 0.3 秒回车时间；
//   - emoji/图片消息固定 1 秒，再乘打字速度；
//   - typing_speed <= 0 时返回 0。
func CalculateTypingTime(input string, isEmoji, isImage bool, p TypingParams) float64 {
	chineseChars := 0
	for _, r := range input {
		if r >= '\u4e00' && r <= '\u9fff' {
			chineseChars++
		}
	}

	if !isEmoji && !isImage && chineseChars == 1 && len([]rune(strings.TrimSpace(input))) == 1 {
		return p.ChineseTime*3 + 0.3
	}

	total := 0.0
	for _, r := range input {
		if r >= '\u4e00' && r <= '\u9fff' {
			total += p.ChineseTime
		} else {
			total += p.EnglishTime
		}
	}
	if isEmoji || isImage {
		total = 1
	}

	if p.TypingSpeed <= 0 {
		return 0
	}
	return total * p.TypingSpeed
}

// TranslateTimestampToHumanReadable 把时间戳转换为人类可读格式。
//
// 对应 Python：utils.translate_timestamp_to_human_readable。
func TranslateTimestampToHumanReadable(timestamp float64, mode string) string {
	t := time.Unix(int64(timestamp), int64(math.Mod(timestamp, 1)*1e9)).Local()
	switch mode {
	case "normal":
		return t.Format("2006-01-02 15:04:05")
	case "normal_no_YMD":
		return t.Format("15:04:05")
	case "relative":
		diff := time.Since(t).Seconds()
		switch {
		case diff < 20:
			return "刚刚"
		case diff < 60:
			return itoa(int(diff)) + "秒前"
		case diff < 3600:
			return itoa(int(diff/60)) + "分钟前"
		case diff < 86400:
			return itoa(int(diff/3600)) + "小时前"
		case diff < 86400*2:
			return itoa(int(diff/86400)) + "天前"
		default:
			return t.Format("2006-01-02 15:04:05") + ":"
		}
	default: // lite 或未知模式
		return t.Format("15:04:05")
	}
}

// itoa 是 strconv.Itoa 的本地小包装，避免为单个调用引入额外 import 噪音。
func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// ParsePlatformAccounts 解析 ["platform:account"] 形式的平台账号列表。
//
// 对应 Python：utils.parse_platform_accounts。
func ParsePlatformAccounts(platforms []string) map[string]string {
	result := make(map[string]string)
	for _, entry := range platforms {
		idx := strings.Index(entry, ":")
		if idx < 0 {
			continue
		}
		platform := strings.ToLower(strings.TrimSpace(entry[:idx]))
		account := strings.TrimSpace(entry[idx+1:])
		if platform != "" && account != "" {
			result[platform] = account
		}
	}
	return result
}

// FirstNonEmpty 返回第一个非空字符串（去除首尾空白）。
//
// 对应 Python：utils_message._first_non_empty_string。
func FirstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
