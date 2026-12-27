// 本文件对应 Python 版 src/files/service.py 的 read_text 与 store.record_parse：
// 文本解析管线（编码检测 → 解码 → 解析状态落 file_parses，parser_version 固定 text-v1）。
package files

import (
	"bytes"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding/simplifiedchinese"
	encunicode "golang.org/x/text/encoding/unicode"

	"github.com/maibot/maibot/internal/db"
)

// textExtensions 是允许按文本解析的扩展名，对应 Python 版 read_text 的检查。
var textExtensions = map[string]struct{}{
	".txt":      {},
	".md":       {},
	".markdown": {},
	".csv":      {},
	".json":     {},
}

// DetectEncoding 根据 BOM 与 UTF-8 合法性推断文本编码。
// 返回值与 Python 版允许的编码集合一致：utf-8-sig / utf-8 / utf-16 / gb18030。
func DetectEncoding(data []byte) string {
	switch {
	case bytes.HasPrefix(data, []byte{0xEF, 0xBB, 0xBF}):
		return "utf-8-sig"
	case bytes.HasPrefix(data, []byte{0xFF, 0xFE}), bytes.HasPrefix(data, []byte{0xFE, 0xFF}):
		return "utf-16"
	case utf8.Valid(data):
		return "utf-8"
	default:
		return "gb18030"
	}
}

// decodeText 按编码解码文本。
func decodeText(data []byte, encoding string) (string, error) {
	switch encoding {
	case "utf-8":
		return string(data), nil
	case "utf-8-sig":
		return string(bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})), nil
	case "utf-16":
		// BOM 决定字节序；无 BOM 时按小端处理，与 Python 版 "utf-16" 行为一致。
		decoded, err := encunicode.UTF16(encunicode.LittleEndian, encunicode.UseBOM).NewDecoder().Bytes(data)
		if err != nil {
			return "", err
		}
		return string(decoded), nil
	case "gb18030":
		decoded, err := simplifiedchinese.GB18030.NewDecoder().Bytes(data)
		if err != nil {
			return "", err
		}
		return string(decoded), nil
	default:
		return "", fmt.Errorf("不支持的文本编码: %s", encoding)
	}
}

// ParseText 解析文本文件，返回文本内容与检测到的编码。
// 对应 Python 版 read_text：大小/扩展名限制、二进制内容检测、解析状态落库。
func (s *Service) ParseText(fileRef string) (string, string, error) {
	asset, err := s.Stat(fileRef)
	if err != nil {
		return "", "", err
	}
	if asset.State != StateReady {
		return "", "", fmt.Errorf("%w: 文件内容尚未就绪", ErrNotFound)
	}
	if asset.Size > maxTextBytes {
		return "", "", fmt.Errorf("%w: 文本文件超过 %d MiB 限制，请下载原文件", ErrFileTooLarge, maxTextBytes>>20)
	}
	if _, ok := textExtensions[strings.ToLower(filepath.Ext(asset.Name))]; !ok {
		return "", "", fmt.Errorf("%w: 仅支持解析 TXT/Markdown/CSV/JSON 文本", ErrDenied)
	}
	data, err := s.Read(fileRef)
	if err != nil {
		return "", "", err
	}
	encoding := DetectEncoding(data)
	text, decodeErr := decodeText(data, encoding)
	if decodeErr != nil {
		s.recordParse(fileRef, encoding, decodeErr.Error())
		return "", encoding, fmt.Errorf("文本解码失败: %w", decodeErr)
	}
	if strings.ContainsRune(text, 0) {
		binaryErr := errors.New("文件包含二进制内容")
		s.recordParse(fileRef, encoding, binaryErr.Error())
		return "", encoding, binaryErr
	}
	s.recordParse(fileRef, encoding, "")
	return text, encoding, nil
}

// recordParse 记录解析状态，对应 Python 版 FileStore.record_parse。
func (s *Service) recordParse(fileRef, encoding, message string) {
	gdb, err := db.Get()
	if err != nil {
		s.log.Warnf("记录文件解析状态失败: %v", err)
		return
	}
	state := "ready"
	if message != "" {
		state = "failed"
	}
	row := db.FileParse{
		FileRef:       fileRef,
		ParserVersion: parserVersion,
		Encoding:      encoding,
		State:         state,
		Error:         truncateRunes(message, 2000),
		UpdatedAt:     nowF(),
	}
	var existing db.FileParse
	findErr := gdb.First(&existing, "file_ref = ?", fileRef).Error
	if findErr != nil && !db.IsNotFound(findErr) {
		s.log.Warnf("查询文件解析状态失败: %v", findErr)
		return
	}
	if findErr != nil {
		if err := gdb.Create(&row).Error; err != nil {
			s.log.Warnf("写入文件解析状态失败: %v", err)
		}
		return
	}
	if err := gdb.Model(&db.FileParse{}).Where("file_ref = ?", fileRef).
		Updates(map[string]any{
			"parser_version": row.ParserVersion,
			"encoding":       row.Encoding,
			"state":          row.State,
			"error":          row.Error,
			"updated_at":     row.UpdatedAt,
		}).Error; err != nil {
		s.log.Warnf("更新文件解析状态失败: %v", err)
	}
}
