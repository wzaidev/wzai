package maisaka

// 投递失败的模型回执。
//
// 只消费结构化 DeliveryOutcome，不把平台原始 error 文本交给模型：
// 原始错误可能带 URL token、Bearer key 或连接串密码。Reason 仍再过一次
// contracts.RedactSensitive，防止上层自定义文本越过共享脱敏口径。

import (
	"fmt"
	"strings"

	"github.com/maibot/maibot/internal/contracts"
)

// formatDeliveryFailureForModel 把失败类别、分段进度与能否重发写成明确的工具结果。
func formatDeliveryFailureForModel(outcome contracts.DeliveryOutcome) string {
	if !outcome.Failed() {
		return ""
	}
	parts := []string{"[reply 投递结果]"}
	switch outcome.Kind {
	case contracts.DeliveryFailedDefinite:
		parts = append(parts, "本次回复确定未送达")
	case contracts.DeliveryFailedAmbiguous:
		parts = append(parts, "投递结果不确定，可能已经送达")
	default:
		parts = append(parts, "投递未成功")
	}
	if reason := strings.TrimSpace(contracts.RedactSensitive(outcome.Reason)); reason != "" {
		parts = append(parts, "原因："+reason)
	}
	if total := outcome.TotalSegments(); total > 0 || outcome.Segments > 0 {
		if total <= 0 {
			total = outcome.Segments
		}
		parts = append(parts, fmt.Sprintf("分段进度：已送达 %d/%d 段；已送达部分禁止重复发送", outcome.Segments, total))
	}
	if outcome.CanResend() {
		parts = append(parts, "处置：错误可恢复且确定未送达，可稍后重试一次；不要连续重发或反复发送相同内容")
	} else {
		parts = append(parts, "处置：禁止自动重发同一内容")
		if outcome.Kind == contracts.DeliveryFailedAmbiguous {
			parts = append(parts, "为避免重复送达，必须保留当前去重占位")
		} else if !outcome.Retryable {
			parts = append(parts, "该错误不是暂时性错误，重试没有意义")
		}
	}
	return strings.Join(parts, "；")
}
