package platformio

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"
)

// buildInboundDedupeKey 为入站信封构造去重键。
//
// 对应 Python：manager.py 的 _build_inbound_dedupe_key：
// 优先使用显式 DedupeKey；其次 external_message_id；最后会话消息 ID。
// 拼入路由键的 dedupe scope，避免不同账号/租户之间互相干扰。
func buildInboundDedupeKey(envelope *InboundMessageEnvelope) string {
	if envelope == nil {
		return ""
	}
	var candidate string
	if envelope.DedupeKey != nil && *envelope.DedupeKey != "" {
		candidate = *envelope.DedupeKey
	} else if envelope.ExternalMessageID != nil && *envelope.ExternalMessageID != "" {
		candidate = *envelope.ExternalMessageID
	} else if envelope.SessionMessage != nil {
		candidate = envelope.SessionMessage.MessageID
	}
	if candidate == "" {
		return ""
	}
	return envelope.RouteKey.DedupeScope() + ":" + candidate
}

// randomBytes 包装 crypto/rand.Read（声明为变量以便测试注入失败）。
var randomBytes = rand.Read

// hexEncode 编码为十六进制字符串。
func hexEncode(b []byte) string { return hex.EncodeToString(b) }

// nowFunc 便于测试注入时间。
var nowFunc = time.Now

// fmtErr 是 fmt.Errorf 的内部别名，保持调用点简短。
func fmtErr(format string, args ...any) error { return fmt.Errorf(format, args...) }
