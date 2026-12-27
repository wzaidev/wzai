// Package runtime 插件包上传暂存与领取。
//
// 对应 Python 版 plugin_runtime/upload_store.py：
// 上传文件先暂存在 temp/webui-uploads，凭 token 单次领取到插件 data/uploads；
// zip 解包时做路径穿越防护（zip slip）。
package runtime

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// 上传预算常量，与 Python 版一致。
const (
	// MaxUploadBytes 是单文件 20 MiB 上限。
	MaxUploadBytes = 20 * 1024 * 1024
	// MaxPendingPerPlugin 是单个插件最大未领取数。
	MaxPendingPerPlugin = 8
	// MaxPendingTotal 是全局最大未领取数。
	MaxPendingTotal = 32
	// UploadTTL 是暂存文件有效期。
	UploadTTL = time.Hour
)

// UploadCapacityError 表示上传接收或暂存预算已用尽，调用者应返回 429。
type UploadCapacityError struct{ Message string }

// Error 实现 error 接口。
func (e *UploadCapacityError) Error() string { return e.Message }

// UploadRecord 是一条暂存记录。
type UploadRecord struct {
	Token   string
	Owner   string
	Suffix  string
	Expires time.Time
	Claimed bool
	SHA     string
}

// UploadStore 是基于文件系统的上传暂存库（Go 版用 JSON 索引替代 sqlite）。
type UploadStore struct {
	mu      sync.Mutex
	root    string
	records []UploadRecord
}

// NewUploadStore 打开（必要时创建）上传暂存库。
func NewUploadStore(root string) (*UploadStore, error) {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, fmt.Errorf("创建上传暂存目录失败: %w", err)
	}
	s := &UploadStore{root: root}
	_ = s.loadIndex()
	return s, nil
}

func (s *UploadStore) indexPath() string { return filepath.Join(s.root, "uploads.json") }

func (s *UploadStore) loadIndex() error {
	raw, err := os.ReadFile(s.indexPath())
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	return json.Unmarshal(raw, &s.records)
}

func (s *UploadStore) saveIndexLocked() error {
	data, err := json.MarshalIndent(s.records, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(s.indexPath(), data, 0o644)
}

// Stage 暂存一份上传内容，返回领取 token。
func (s *UploadStore) Stage(owner string, raw []byte) (string, error) {
	if len(owner) == 0 {
		return "", fmt.Errorf("owner 不能为空")
	}
	// owner 同时作为插件 ID 校验。
	if _, err := ValidatePluginIDForPath(owner); err != nil {
		return "", err
	}
	if len(raw) == 0 || len(raw) > MaxUploadBytes {
		return "", fmt.Errorf("文件为空或超过 20 MiB")
	}
	suffix := ".bin"
	sum := sha256.Sum256(raw)
	token := hex.EncodeToString(sum[:16]) + fmt.Sprintf("%d", time.Now().UnixNano())

	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanupLocked()
	total, owned := 0, 0
	for _, r := range s.records {
		if !r.Claimed {
			total++
			if r.Owner == owner {
				owned++
			}
		}
	}
	if total >= MaxPendingTotal || owned >= MaxPendingPerPlugin {
		return "", &UploadCapacityError{Message: "未领取图片过多，请领取或等待暂存文件过期"}
	}
	if err := os.WriteFile(filepath.Join(s.root, token), raw, 0o644); err != nil {
		return "", fmt.Errorf("写入暂存文件失败: %w", err)
	}
	s.records = append(s.records, UploadRecord{
		Token: token, Owner: owner, Suffix: suffix,
		Expires: time.Now().Add(UploadTTL), SHA: hex.EncodeToString(sum[:]),
	})
	if err := s.saveIndexLocked(); err != nil {
		return "", err
	}
	return token, nil
}

// Claim 领取暂存文件到插件数据目录，返回文件信息。
func (s *UploadStore) Claim(owner, token, projectRoot string) (map[string]any, error) {
	paths, err := BuildPluginPaths(owner, projectRoot)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanupLocked()
	for i, r := range s.records {
		if r.Token != token || r.Owner != owner {
			continue
		}
		if r.Claimed || time.Now().After(r.Expires) {
			return nil, fmt.Errorf("上传凭证不存在、已过期或已领取")
		}
		destDir := filepath.Join(paths.DataDir, "uploads")
		if err := os.MkdirAll(destDir, 0o755); err != nil {
			return nil, err
		}
		dest := filepath.Join(destDir, token+r.Suffix)
		if err := os.Rename(filepath.Join(s.root, token), dest); err != nil {
			// 跨设备时退回复制。
			if err2 := copyFile(filepath.Join(s.root, token), dest); err2 != nil {
				return nil, fmt.Errorf("移动暂存文件失败: %w", err)
			}
			_ = os.Remove(filepath.Join(s.root, token))
		}
		s.records[i].Claimed = true
		if err := s.saveIndexLocked(); err != nil {
			return nil, err
		}
		return map[string]any{"path": dest, "sha256": r.SHA, "upload_id": token}, nil
	}
	return nil, fmt.Errorf("上传凭证不存在、已过期或已领取")
}

// Cleanup 回收过期暂存文件。
func (s *UploadStore) Cleanup() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanupLocked()
	_ = s.saveIndexLocked()
}

func (s *UploadStore) cleanupLocked() {
	now := time.Now()
	kept := s.records[:0]
	for _, r := range s.records {
		if r.Expires.Before(now) && !r.Claimed {
			_ = os.Remove(filepath.Join(s.root, r.Token))
			continue
		}
		kept = append(kept, r)
	}
	s.records = kept
}

// ExtractPluginZip 把插件 zip 包解压到目标目录，做 zip slip 防护。
// 返回解压出的文件数量；目标目录必须已存在或是合法路径。
func ExtractPluginZip(zipPath, destDir string) (int, error) {
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return 0, fmt.Errorf("打开插件包失败: %w", err)
	}
	defer func() { _ = r.Close() }()

	absDest, err := filepath.Abs(destDir)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, f := range r.File {
		name := filepath.ToSlash(f.Name)
		// 拒绝绝对路径与 ..
		if strings.HasPrefix(name, "/") || strings.Contains(name, "..") || strings.Contains(name, "\x00") {
			return count, fmt.Errorf("插件包包含非法路径: %s", f.Name)
		}
		// Windows 保留名与盘符。
		upper := strings.ToUpper(name)
		if strings.Contains(upper, "C:/") || strings.Contains(upper, ":") {
			return count, fmt.Errorf("插件包包含非法路径: %s", f.Name)
		}
		target := filepath.Join(absDest, filepath.FromSlash(name))
		absTarget, err := filepath.Abs(target)
		if err != nil {
			return count, err
		}
		rel, err := filepath.Rel(absDest, absTarget)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return count, fmt.Errorf("插件包路径逃逸: %s", f.Name)
		}
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(absTarget, 0o755); err != nil {
				return count, err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(absTarget), 0o755); err != nil {
			return count, err
		}
		if err := extractZipEntry(f, absTarget); err != nil {
			return count, err
		}
		count++
	}
	return count, nil
}

// maxExtractFileSize 是单个解压条目上限（200 MiB），防御压缩炸弹。
const maxExtractFileSize = 200 * 1024 * 1024

func extractZipEntry(f *zip.File, target string) error {
	src, err := f.Open()
	if err != nil {
		return fmt.Errorf("打开压缩条目失败: %w", err)
	}
	defer func() { _ = src.Close() }()

	dst, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, os.FileMode(f.Mode().Perm()))
	if err != nil {
		return fmt.Errorf("创建解压文件失败: %w", err)
	}
	defer func() { _ = dst.Close() }()

	// 限制解压大小，防御压缩炸弹。
	n, err := io.Copy(dst, io.LimitReader(src, maxExtractFileSize+1))
	if err != nil {
		return fmt.Errorf("解压文件失败: %w", err)
	}
	if n > maxExtractFileSize {
		return fmt.Errorf("压缩条目超过 %d MiB 上限: %s", maxExtractFileSize/(1024*1024), f.Name)
	}
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer func() { _ = out.Close() }()
	_, err = io.Copy(out, in)
	return err
}
