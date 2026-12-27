// 本文件对应 Python 版 src/agent/images.py：
// 双向附图（聊天图片、工作目录图片、显式截图）的格式校验、哈希命名与
// ACP base64 内容块转换。
//
// Python 版用 PIL 校验图片；Go 版不引入图像编解码依赖，只通过文件头识别
// PNG/JPEG/GIF/WebP，并保留原始字节。

package agent

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	message "github.com/maibot/maibot/internal/common/datamodel"
)

// MaxImageBytes 与 Python 版附件上限一致（8 MiB）。
const MaxImageBytes = 8 * 1024 * 1024

// ImageAttachment 是一张已经过格式识别的图片附件。
type ImageAttachment struct {
	Hash     string
	Path     string
	MIMEType string
	Format   string
	Data     []byte
}

// NewImageAttachment 校验图片字节并构造附件。
func NewImageAttachment(data []byte, mimeType string) (*ImageAttachment, error) {
	if len(data) == 0 {
		return nil, errors.New("图片内容为空")
	}
	if len(data) > MaxImageBytes {
		return nil, fmt.Errorf("每张图片不能超过 %d 字节", MaxImageBytes)
	}
	detected := DetectImageMIME(data)
	if detected == "" {
		return nil, errors.New("无法识别的图片格式，仅支持 PNG/JPEG/GIF/WebP")
	}
	if mimeType == "" {
		mimeType = detected
	}
	sum := sha256.Sum256(data)
	return &ImageAttachment{
		Hash:     hex.EncodeToString(sum[:]),
		MIMEType: mimeType,
		Format:   imageFormat(detected),
		Data:     append([]byte(nil), data...),
	}, nil
}

// LoadImageAttachment 读取工作目录中的图片文件。
func LoadImageAttachment(path string) (*ImageAttachment, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("读取图片失败: %w", err)
	}
	if info.IsDir() {
		return nil, errors.New("目标路径是目录")
	}
	if info.Size() > MaxImageBytes {
		return nil, fmt.Errorf("每张图片不能超过 %d 字节", MaxImageBytes)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取图片失败: %w", err)
	}
	attachment, err := NewImageAttachment(data, "")
	if err != nil {
		return nil, err
	}
	attachment.Path = path
	return attachment, nil
}

// SaveImageAttachment 把图片保存到 dir，文件名使用内容哈希。
//
// 对应 Python 版 save()：原始字节保真保存，附件路径回填到消息内容。
func SaveImageAttachment(dir string, data []byte) (*ImageAttachment, error) {
	attachment, err := NewImageAttachment(data, "")
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("创建附图目录失败: %w", err)
	}
	path := filepath.Join(dir, attachment.Hash+"."+attachment.Format)
	if err := os.WriteFile(path, attachment.Data, 0o644); err != nil {
		return nil, fmt.Errorf("保存附图失败: %w", err)
	}
	attachment.Path = path
	return attachment, nil
}

// Component 转换为共享图片组件。
func (a *ImageAttachment) Component() *message.ImageComponent {
	if a == nil {
		return nil
	}
	return &message.ImageComponent{ByteComponent: message.ByteComponent{
		Content:    fmt.Sprintf("[传话图片 hash=%s，附件文件=%s]", a.Hash, a.Path),
		BinaryHash: a.Hash,
		BinaryData: append([]byte(nil), a.Data...),
	}}
}

// PromptPart 转换为 ACP 图片内容块（base64）。
func (a *ImageAttachment) PromptPart() PromptPart {
	if a == nil {
		return PromptPart{}
	}
	return ImagePromptPart(a.MIMEType, base64.StdEncoding.EncodeToString(a.Data))
}

// AttachmentFromComponent 从共享图片组件还原附件。
func AttachmentFromComponent(component message.Component) (*ImageAttachment, error) {
	image, ok := component.(*message.ImageComponent)
	if !ok {
		return nil, errors.New("不是图片组件")
	}
	return NewImageAttachment(image.BinaryData, "")
}

// DetectImageMIME 通过文件头识别图片 MIME；无法识别时返回空字符串。
func DetectImageMIME(data []byte) string {
	if len(data) == 0 {
		return ""
	}
	switch {
	case len(data) >= 8 && string(data[:8]) == "\x89PNG\r\n\x1a\n":
		return "image/png"
	case len(data) >= 3 && data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF:
		return "image/jpeg"
	case len(data) >= 6 && (string(data[:6]) == "GIF87a" || string(data[:6]) == "GIF89a"):
		return "image/gif"
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return "image/webp"
	}
	// 兜底使用标准库探测，但只接受 image/* 结果。
	detected := http.DetectContentType(data)
	if strings.HasPrefix(detected, "image/") {
		return detected
	}
	return ""
}

func imageFormat(mimeType string) string {
	switch mimeType {
	case "image/png":
		return "png"
	case "image/jpeg":
		return "jpg"
	case "image/gif":
		return "gif"
	case "image/webp":
		return "webp"
	default:
		if idx := strings.IndexByte(mimeType, '/'); idx >= 0 {
			return mimeType[idx+1:]
		}
		return "bin"
	}
}
