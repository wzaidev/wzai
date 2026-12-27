// 本文件对应 Python 版 src/services/telemetry_platform_service.py：
// 采集当前接入的平台/协议列表（Python 版从 platform_io 驱动注册表收集）。
package telemetry

import (
	"unicode/utf8"
)

// PlatformInfo 是一个接入平台及其协议，对应 Python 版 collect_telemetry_adapters 的输出项。
type PlatformInfo struct {
	Platform string `json:"platform"`
	Protocol string `json:"protocol"`
}

const (
	// maxPlatforms 限制上报的平台数量，避免异常配置让遥测载荷无限膨胀。
	maxPlatforms = 64
	// maxPlatformFieldLength 限制平台名与协议名的字节长度。
	maxPlatformFieldLength = 128
)

// Platforms 返回平台列表副本；未配置时返回空切片（JSON 序列化为 []）。
//
// 平台数量与单个字段长度都有上限，保证遥测载荷大小可控。
func (s *Service) Platforms() []PlatformInfo {
	platforms := s.deps.Platforms
	if len(platforms) == 0 {
		return []PlatformInfo{}
	}
	if len(platforms) > maxPlatforms {
		platforms = platforms[:maxPlatforms]
	}
	result := make([]PlatformInfo, 0, len(platforms))
	for _, item := range platforms {
		result = append(result, PlatformInfo{
			Platform: truncateField(item.Platform),
			Protocol: truncateField(item.Protocol),
		})
	}
	return result
}

// truncateField 截断过长字段，并保证不会切断 UTF-8 字符。
func truncateField(value string) string {
	if len(value) <= maxPlatformFieldLength {
		return value
	}
	cut := maxPlatformFieldLength
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut]
}
