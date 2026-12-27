package message

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"strings"
)

// HashBytes 返回内容的 SHA256 十六进制摘要，用于图片/表情/文件的内容寻址。
func HashBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// DecodeBase64Safe 解析 base64 数据，兼容 data URL 前缀与 URL-safe 变体。
// 解析失败时返回空字节切片而不是错误，便于消息链路“尽力而为”地还原二进制。
func DecodeBase64Safe(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	// 去掉 data:image/png;base64, 之类的前缀。
	if idx := strings.Index(s, ";base64,"); idx >= 0 {
		s = s[idx+len(";base64,"):]
	}
	// 统一换行与空白。
	s = strings.ReplaceAll(s, "\n", "")
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, " ", "")

	if data, err := base64.StdEncoding.DecodeString(s); err == nil {
		return data, nil
	}
	if data, err := base64.RawStdEncoding.DecodeString(s); err == nil {
		return data, nil
	}
	if data, err := base64.URLEncoding.DecodeString(s); err == nil {
		return data, nil
	}
	return nil, errBase64
}

type base64Error struct{}

func (base64Error) Error() string { return "无法解析 base64 数据" }

var errBase64 error = base64Error{}
