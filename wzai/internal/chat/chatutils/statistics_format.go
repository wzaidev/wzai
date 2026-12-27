package chatutils

import (
	"encoding/json"
	"sort"
	"strings"
)

// FormatOnlineTime 格式化在线时间。
//
// 对应 Python：statistic._format_online_time。
func FormatOnlineTime(onlineSeconds int) string {
	if onlineSeconds < 0 {
		onlineSeconds = 0
	}
	days := onlineSeconds / 86400
	remain := onlineSeconds % 86400
	hours := remain / 3600
	minutes := (remain % 3600) / 60
	seconds := remain % 60
	if days > 0 {
		return itoa(days) + "天" + itoa(hours) + "小时" + itoa(minutes) + "分钟" + itoa(seconds) + "秒"
	}
	if hours > 0 {
		return itoa(hours) + "小时" + itoa(minutes) + "分钟" + itoa(seconds) + "秒"
	}
	return itoa(minutes) + "分钟" + itoa(seconds) + "秒"
}

// FormatLargeNumber 格式化大数字，超过 9999 时使用 K 后缀。
//
// 对应 Python：statistic._format_large_number。
func FormatLargeNumber(num float64, html bool) string {
	if num >= 10000 {
		value := num / 1000.0
		numberPart := ""
		if value >= 10 {
			numberPart = itoa(int(value))
		} else {
			numberPart = formatFloat(value)
		}
		if html {
			return numberPart + "<span style='color: var(--statistics-primary); font-weight: bold;'>K</span>"
		}
		return numberPart + "K"
	}
	if num != float64(int64(num)) {
		return formatFloat(num)
	}
	return itoa(int(num))
}

// NormalizePromptCacheTokens 将 provider 返回的 prompt cache token 统计规范化为可聚合值。
//
// 对应 Python：statistic._normalize_prompt_cache_tokens。
func NormalizePromptCacheTokens(promptTokens, hitTokens, missTokens int) (int, int) {
	if hitTokens < 0 {
		hitTokens = 0
	}
	if missTokens < 0 {
		missTokens = 0
	}
	if missTokens == 0 && hitTokens > 0 {
		missTokens = promptTokens - hitTokens
		if missTokens < 0 {
			missTokens = 0
		}
	}
	if hitTokens+missTokens == 0 && promptTokens > 0 {
		missTokens = promptTokens
	}
	return hitTokens, missTokens
}

// FormatCacheHitRate 格式化缓存命中率。
//
// 对应 Python：statistic._format_cache_hit_rate。
func FormatCacheHitRate(hitTokens, missTokens int) string {
	total := hitTokens + missTokens
	if total <= 0 {
		return "N/A"
	}
	rate := float64(hitTokens) / float64(total) * 100
	return formatFloat(rate) + "%"
}

// JSONForHTMLScript 生成可安全嵌入 HTML <script> 的 JSON 文本。
//
// 对应 Python：statistic._json_for_html_script。
func JSONForHTMLScript(value any) (string, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	text := string(raw)
	replacer := strings.NewReplacer(
		"&", "\\u0026",
		"<", "\\u003c",
		">", "\\u003e",
		"\u2028", "\\u2028",
		"\u2029", "\\u2029",
	)
	return replacer.Replace(text), nil
}

// BuildLLMOwnerDistribution 按调用来源聚合花费或 Token，区分本体与各插件。
//
// 对应 Python：statistic._build_llm_owner_distribution。
func BuildLLMOwnerDistribution(valuesByType map[string]float64) map[string]float64 {
	ownerCosts := make(map[string]float64)
	for requestType, cost := range valuesByType {
		normalized := strings.TrimSpace(requestType)
		label := "本体"
		if strings.HasPrefix(normalized, "plugin.") {
			pluginID := strings.TrimSpace(strings.TrimPrefix(normalized, "plugin."))
			pluginID = strings.TrimSpace(strings.TrimSuffix(pluginID, ".asr"))
			if pluginID != "" {
				label = "插件 " + pluginID
			} else {
				label = "插件（未知）"
			}
		}
		ownerCosts[label] += cost
	}

	labels := make([]string, 0, len(ownerCosts))
	for label, cost := range ownerCosts {
		if cost > 0 {
			labels = append(labels, label)
		}
	}
	sort.SliceStable(labels, func(i, j int) bool {
		if (labels[i] == "本体") != (labels[j] == "本体") {
			return labels[i] == "本体"
		}
		return labels[i] < labels[j]
	})

	out := make(map[string]float64, len(labels))
	for _, label := range labels {
		out[label] = ownerCosts[label]
	}
	return out
}
