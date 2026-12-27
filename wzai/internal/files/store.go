// 本文件对应 Python 版 src/files/store.py 的底层存储部分：
// blob 路径校验、文件名归一化、哈希校验与错误类型。
package files

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

// 文件资产状态机（与 Python 版 models.py 的 state 字段取值一致）：
// remote → downloading/uploading → ready；失败落 failed；管理员删除落 deleted。
const (
	StateRemote      = "remote"
	StateDownloading = "downloading"
	StateUploading   = "uploading"
	StateReady       = "ready"
	StateFailed      = "failed"
	StateDeleted     = "deleted"
)

// 文件来源（与 Python 版 models.py 的 origin 字段一致）。
const (
	OriginRemote = "remote"
	OriginLocal  = "local"
)

// 可判定的错误类型，对应 Python 版 FileLimitError / FileBusyError / FileNotFoundError / PermissionError。
var (
	// ErrFileTooLarge 表示文件大小或存储配额不足。
	ErrFileTooLarge = errors.New("文件超过大小限制")
	// ErrFileBusy 表示文件正在传输或读取。
	ErrFileBusy = errors.New("文件正被占用")
	// ErrNotFound 表示文件资产不存在。
	ErrNotFound = errors.New("文件不存在")
	// ErrDenied 表示操作被安全策略拒绝。
	ErrDenied = errors.New("文件操作被拒绝")
)

// refPattern 校验 file_ref 必须是 32 位小写十六进制，对应 FileStore.path 的正则检查。
var refPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// newFileRef 生成 32 位十六进制文件引用，对应 Python 版 secrets.token_hex(16)。
func newFileRef() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("生成文件引用失败: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// newTransferToken 生成传输凭证，对应 Python 版 secrets.token_hex(32)。
func newTransferToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("生成传输凭证失败: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// validateRef 校验文件引用格式，对应 FileStore.path 中的正则检查。
func validateRef(ref string) error {
	if !refPattern.MatchString(ref) {
		return fmt.Errorf("%w: 无效的文件引用", ErrDenied)
	}
	return nil
}

// normalizeName 归一化原始文件名（仅用于展示，不参与路径拼接），
// 对应 FileStore.normalize_name。
func normalizeName(name string) (string, error) {
	name = strings.ReplaceAll(name, "\\", "/")
	if index := strings.LastIndex(name, "/"); index >= 0 {
		name = name[index+1:]
	}
	var builder strings.Builder
	for _, r := range name {
		// 丢弃控制字符（Python 版过滤 c < " " 与 \x7f）。
		if r >= 0x20 && r != 0x7f {
			builder.WriteRune(r)
		}
	}
	name = strings.TrimSpace(builder.String())
	if name == "" || utf8.RuneCountInString(name) > maxNameLen {
		return "", fmt.Errorf("%w: 文件名不能为空或超过 %d 个字符", ErrDenied, maxNameLen)
	}
	return name, nil
}

// normalizeMime 归一化 MIME 类型，对应 Python 版 mime_type 默认值。
func normalizeMime(mime string) string {
	mime = strings.TrimSpace(mime)
	if mime == "" {
		return "application/octet-stream"
	}
	return mime
}

// truncateRunes 截断字符串（按字符数），对应 Python 版 error[:2000]。
func truncateRunes(value string, limit int) string {
	if utf8.RuneCountInString(value) <= limit {
		return value
	}
	runes := []rune(value)
	return string(runes[:limit])
}

// blobPath 返回完整 blob 的路径，对应 FileStore.path(partial=False)。
func (s *Service) blobPath(fileRef string) (string, error) {
	return s.path(fileRef, false)
}

// partPath 返回传输中半成品的路径，对应 FileStore.path(partial=True)。
func (s *Service) partPath(fileRef string) (string, error) {
	return s.path(fileRef, true)
}

// path 解析存储目录下的文件路径并做安全检查，对应 FileStore.path：
// 拒绝符号链接与非普通文件，避免存储目录被恶意条目劫持。
func (s *Service) path(fileRef string, partial bool) (string, error) {
	if err := validateRef(fileRef); err != nil {
		return "", err
	}
	suffix := ".blob"
	if partial {
		suffix = ".part"
	}
	path := filepath.Join(s.root, fileRef+suffix)
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return path, nil
		}
		return "", fmt.Errorf("检查文件存储条目失败: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%w: 文件存储中不允许符号链接", ErrDenied)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%w: 存储条目不是普通文件", ErrDenied)
	}
	return path, nil
}

// writeAtomic 以 .part → rename 的方式原子写入 blob，对应 store.finish 的 os.replace。
func (s *Service) writeAtomic(fileRef string, data []byte) (string, int64, error) {
	part, err := s.partPath(fileRef)
	if err != nil {
		return "", 0, err
	}
	if err := os.WriteFile(part, data, 0o644); err != nil {
		return "", 0, fmt.Errorf("写入临时文件失败: %w", err)
	}
	blob, err := s.blobPath(fileRef)
	if err != nil {
		_ = os.Remove(part)
		return "", 0, err
	}
	if err := os.Rename(part, blob); err != nil {
		_ = os.Remove(part)
		return "", 0, fmt.Errorf("提交文件失败: %w", err)
	}
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:]), int64(len(data)), nil
}
