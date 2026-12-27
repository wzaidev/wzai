// 兼容策略集中处理「强制插件兼容」开关。
//
// 对应 Python 版 src/plugin_runtime/compat_policy.py：
// Host 侧从主程序配置读取，Runner 侧从环境变量读取，两侧共用同一套取值编码。
package runtime

import "strings"

// envEnabledValues 是环境变量中表示「开启」的取值集合。
var envEnabledValues = map[string]bool{"1": true, "true": true, "yes": true, "on": true}

// BuildForcePluginCompatibilityEnv 把开关编码为 Runner 环境变量取值。
// 开启时为 "1"，否则为 "0"。
func BuildForcePluginCompatibilityEnv(enabled bool) string {
	if enabled {
		return "1"
	}
	return "0"
}

// ParseForcePluginCompatibilityEnv 解析 Runner 环境变量中的开关取值。
func ParseForcePluginCompatibilityEnv(raw string) bool {
	return envEnabledValues[strings.ToLower(strings.TrimSpace(raw))]
}
