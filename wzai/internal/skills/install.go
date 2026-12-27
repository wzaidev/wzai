package skills

// 本文件实现技能的导入/导出（zip 包）。
//
// 对应 Hermes skills hub 的 install/export 语义：一个技能包是一棵目录树，
// 根目录（或唯一的顶层目录）里含 SKILL.md，其余文件（scripts/、references/、
// templates/）随包保留。安装时必须防止 zip-slip（`../` 或绝对路径逃逸）。

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// maxInstallBytes 是单个技能包解压后的总大小上限（防 zip 炸弹）。
const maxInstallBytes = 32 << 20

// InstallFromDir 从已有目录安装一个技能（复制到技能根目录）。
//
// 目标位置优先使用 source/SKILL.md 的 frontmatter 分类，其次用 fallbackCategory。
func (s *Service) InstallFromDir(sourceDir, fallbackCategory string) (*Skill, error) {
	sourceDir = strings.TrimSpace(sourceDir)
	if sourceDir == "" {
		return nil, fmt.Errorf("源目录不能为空")
	}
	info, err := os.Stat(sourceDir)
	if err != nil {
		return nil, fmt.Errorf("读取源目录失败: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("源路径不是目录: %s", sourceDir)
	}
	if _, err := os.Stat(filepath.Join(sourceDir, "SKILL.md")); err != nil {
		return nil, fmt.Errorf("源目录缺少 SKILL.md: %s", sourceDir)
	}
	return s.installTree(sourceDir, fallbackCategory)
}

// InstallFromZip 从 zip 字节安装技能。
//
// 支持两种包结构：zip 根目录直接含 SKILL.md，或所有文件在一个顶层目录下。
// 含 `..`、绝对路径或盘符的条目一律拒绝。
func (s *Service) InstallFromZip(data []byte, fallbackCategory string) (*Skill, error) {
	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, fmt.Errorf("解析技能包失败: %w", err)
	}
	tmp, err := os.MkdirTemp("", "wzai-skill-*")
	if err != nil {
		return nil, fmt.Errorf("创建临时目录失败: %w", err)
	}
	defer os.RemoveAll(tmp)

	var total int64
	extracted := 0
	for _, file := range reader.File {
		name := file.Name
		// zip-slip 防护：拒绝绝对路径、盘符与任何 `..` 段。
		if err := validateArchivePath(name); err != nil {
			return nil, err
		}
		clean := path.Clean(strings.ReplaceAll(name, "\\", "/"))
		if clean == "." {
			continue
		}
		target := filepath.Join(tmp, filepath.FromSlash(clean))
		if file.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return nil, fmt.Errorf("创建技能目录失败: %w", err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return nil, fmt.Errorf("创建技能目录失败: %w", err)
		}
		rc, openErr := file.Open()
		if openErr != nil {
			return nil, fmt.Errorf("读取技能包条目失败: %w", openErr)
		}
		written, copyErr := copyLimited(target, rc, maxInstallBytes-total)
		rc.Close()
		if copyErr != nil {
			return nil, copyErr
		}
		total += written
		extracted++
	}
	if extracted == 0 {
		return nil, fmt.Errorf("技能包为空")
	}

	root, err := findSkillRoot(tmp)
	if err != nil {
		return nil, err
	}
	return s.installTree(root, fallbackCategory)
}

// validateArchivePath 校验 zip 条目路径。
func validateArchivePath(name string) error {
	normalized := strings.ReplaceAll(name, "\\", "/")
	if normalized == "" {
		return fmt.Errorf("技能包含空文件名")
	}
	if strings.HasPrefix(normalized, "/") {
		return fmt.Errorf("技能包含绝对路径条目，已拒绝: %s", name)
	}
	// Windows 盘符（C:）或 UNC。
	if len(normalized) >= 2 && normalized[1] == ':' {
		return fmt.Errorf("技能包含盘符路径条目，已拒绝: %s", name)
	}
	for _, part := range strings.Split(normalized, "/") {
		if part == ".." {
			return fmt.Errorf("技能包含路径穿越条目，已拒绝: %s", name)
		}
	}
	return nil
}

// copyLimited 复制并限制总字节数。
func copyLimited(target string, src io.Reader, remaining int64) (int64, error) {
	if remaining <= 0 {
		return 0, fmt.Errorf("技能包解压后超过 %d 字节上限", maxInstallBytes)
	}
	out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return 0, fmt.Errorf("写入技能文件失败: %w", err)
	}
	defer out.Close()
	written, err := io.Copy(out, io.LimitReader(src, remaining))
	if err != nil {
		return written, fmt.Errorf("写入技能文件失败: %w", err)
	}
	return written, nil
}

// findSkillRoot 在解压目录里定位含 SKILL.md 的技能根目录。
func findSkillRoot(dir string) (string, error) {
	if _, err := os.Stat(filepath.Join(dir, "SKILL.md")); err == nil {
		return dir, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", fmt.Errorf("读取技能包内容失败: %w", err)
	}
	candidates := make([]string, 0, 2)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		candidate := filepath.Join(dir, entry.Name())
		if _, statErr := os.Stat(filepath.Join(candidate, "SKILL.md")); statErr == nil {
			candidates = append(candidates, candidate)
		} else if nested, nestedErr := findSkillRoot(candidate); nestedErr == nil {
			candidates = append(candidates, nested)
		}
	}
	switch len(candidates) {
	case 1:
		return candidates[0], nil
	case 0:
		return "", fmt.Errorf("技能包里没有找到 SKILL.md")
	default:
		return "", fmt.Errorf("技能包里有多个技能，请一次只安装一个")
	}
}

// installTree 把 sourceDir 整棵树复制到技能根目录。
func (s *Service) installTree(sourceDir, fallbackCategory string) (*Skill, error) {
	// 写操作串行化：避免与并发的 Update/Delete 互相踩踏。
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	parsed, err := loadSkillFile(filepath.Dir(filepath.Join(sourceDir, "SKILL.md")), filepath.Join(sourceDir, "SKILL.md"))
	if err != nil {
		return nil, err
	}
	name := parsed.Name
	if err := validateName(name); err != nil {
		return nil, err
	}
	s.ensureIndex()
	if s.lookup(name) != nil {
		return nil, fmt.Errorf("技能 %q 已存在，请先删除再安装", name)
	}
	category := sanitizeCategory(firstNonEmpty(parsed.Category, parsed.CategoryName, fallbackCategory))
	target := filepath.Join(s.root, filepath.FromSlash(category), slugify(name))
	// 安装路径同样要确认落在技能根目录内（防路径穿越）。
	if err := ensureUnderRoot(s.root, target); err != nil {
		return nil, err
	}
	if err := copyTree(sourceDir, target); err != nil {
		_ = os.RemoveAll(target)
		return nil, err
	}
	if err := s.Reload(); err != nil {
		return nil, err
	}
	return s.lookup(name), nil
}

// copyTree 递归复制目录（跳过隐藏/缓存目录）。
func copyTree(src, dst string) error {
	return filepath.Walk(src, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, relErr := filepath.Rel(src, p)
		if relErr != nil {
			return relErr
		}
		if rel == "." {
			return os.MkdirAll(dst, 0o755)
		}
		if info.IsDir() && shouldSkipDir(info.Name()) {
			return filepath.SkipDir
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		data, readErr := os.ReadFile(p)
		if readErr != nil {
			return fmt.Errorf("读取技能文件失败: %w", readErr)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		// 与 Create/Update 走同一条原子写路径：中途失败不会留下半截文件。
		return writeFileAtomic(target, data, 0o644)
	})
}

// Export 把一个技能打包成 zip 字节。
//
// 包内根目录以技能名命名，便于重新安装。
func (s *Service) Export(name string) ([]byte, error) {
	s.ensureIndex()
	skill := s.lookup(name)
	if skill == nil {
		return nil, fmt.Errorf("没有找到技能 %q", name)
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	base := slugify(skill.Name)
	// 先收集文件，保证输出稳定。
	type item struct{ abs, rel string }
	items := make([]item, 0, 8)
	err := filepath.Walk(skill.Dir, func(p string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, relErr := filepath.Rel(skill.Dir, p)
		if relErr != nil {
			return relErr
		}
		if rel == "." {
			return nil
		}
		if info.IsDir() {
			if shouldSkipDir(info.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		items = append(items, item{abs: p, rel: filepath.ToSlash(rel)})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("打包技能失败: %w", err)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].rel < items[j].rel })
	for _, it := range items {
		writer, createErr := zw.Create(path.Join(base, it.rel))
		if createErr != nil {
			return nil, fmt.Errorf("打包技能失败: %w", createErr)
		}
		data, readErr := os.ReadFile(it.abs)
		if readErr != nil {
			return nil, fmt.Errorf("读取技能文件失败: %w", readErr)
		}
		if _, writeErr := writer.Write(data); writeErr != nil {
			return nil, fmt.Errorf("打包技能失败: %w", writeErr)
		}
	}
	if err := zw.Close(); err != nil {
		return nil, fmt.Errorf("打包技能失败: %w", err)
	}
	return buf.Bytes(), nil
}

// Import 是 InstallFromZip 的别名（WebUI 上传用）。
func (s *Service) Import(data []byte, category string) (*Skill, error) {
	return s.InstallFromZip(data, category)
}
