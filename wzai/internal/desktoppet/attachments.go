// 本文件对应 Python 版 src/desktop_pet/attachments.py 的数据结构部分。
//
// Python 版把大附件写入临时 JSON 文件，避免经过按行读取的进程管道；
// Go 版页面直接通过 HTTP JSON 提交，因此这里只保留请求模型与上限校验。

package desktoppet

import (
	"encoding/base64"
	"errors"
	"fmt"
)

// 附件大小与数量上限，与 Python 版一致。
const (
	MaxImageBytes        = 8 * 1024 * 1024
	MaxRequestBytes      = 48 * 1024 * 1024
	MaxRequestTextLength = 10000
	MaxRequestImages     = 4
)

// ImageAttachment 是一张 base64 图片附件。
type ImageAttachment struct {
	Base64   string `json:"base64"`
	MIMEType string `json:"mime_type,omitempty"`
}

// AttachmentRequest 是桌宠图文消息请求。
type AttachmentRequest struct {
	Text   string            `json:"text"`
	Images []ImageAttachment `json:"images,omitempty"`
}

// Validate 校验文本与图片数量/大小。
func (r *AttachmentRequest) Validate() error {
	if len([]rune(r.Text)) > MaxRequestTextLength {
		return fmt.Errorf("最多 %d 字", MaxRequestTextLength)
	}
	if len(r.Images) > MaxRequestImages {
		return fmt.Errorf("最多 %d 张图片", MaxRequestImages)
	}
	if len([]rune(r.Text)) == 0 && len(r.Images) == 0 {
		return errors.New("消息不能为空")
	}
	for _, image := range r.Images {
		data, err := base64.StdEncoding.DecodeString(image.Base64)
		if err != nil {
			return fmt.Errorf("解析图片 base64 失败: %w", err)
		}
		if len(data) > MaxImageBytes {
			return fmt.Errorf("每张图片不能超过 %d 字节", MaxImageBytes)
		}
	}
	return nil
}
