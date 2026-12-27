// Package market 的 README / 更新日志读取与 zip manifest 元信息提取。
//
// 对应 Python 版 src/plugin_market/documents.py：
//   - 已安装插件优先读取本地文档，且路径必须留在插件目录内；
//   - 未安装插件从仓库 raw 地址读取 README / CHANGELOG；
//   - 正文按 max_chars 截断，避免把超大文档塞进前端。
//
// 另外提供 InspectZip：只读取 zip 中的 _manifest.json，不落盘安装。
package market

import (
	"archive/zip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	pluginruntime "github.com/maibot/maibot/internal/plugin/runtime"
)

// DocumentKind 是文档类型。
type DocumentKind string

const (
	// DocumentReadme 是 README 文档。
	DocumentReadme DocumentKind = "readme"
	// DocumentChangelog 是更新日志。
	DocumentChangelog DocumentKind = "changelog"
)

const (
	// MaxDocumentChars 是文档最大字符数（与 Python 版上限一致）。
	MaxDocumentChars = 200000
	// MinDocumentChars 是文档最小字符数。
	MinDocumentChars = 500
	// defaultReadmeChars 是 README 默认截断长度（与 Python 版一致）。
	defaultReadmeChars = 8000
	// defaultChangelogChars 是更新日志默认截断长度（与 Python 版一致）。
	defaultChangelogChars = 200000
	// maxLocalDocumentBytes 是本地文档读取上限。
	maxLocalDocumentBytes = 4 << 20
)

// DocumentResult 是文档读取结果。
// 对应 Python 版 get_document 的返回值。
type DocumentResult struct {
	Success    bool         `json:"success"`
	PluginID   string       `json:"plugin_id"`
	Name       string       `json:"name"`
	Kind       DocumentKind `json:"kind"`
	Content    string       `json:"content"`
	Chars      int          `json:"chars"`
	Truncated  bool         `json:"truncated"`
	Source     string       `json:"source"`
	SourceType string       `json:"source_type"`
}

// ZipInspection 是 zip 包的 manifest 元信息。
type ZipInspection struct {
	// Manifest 是解析后的强类型 manifest。
	Manifest *pluginruntime.PluginManifest `json:"manifest"`
	// Raw 是原始 manifest 对象。
	Raw map[string]any `json:"raw"`
	// Root 是 zip 内插件根目录前缀（根目录为空字符串）。
	Root string `json:"root"`
	// Entries 是 zip 条目数。
	Entries int `json:"entries"`
	// TotalBytes 是解压后总字节数。
	TotalBytes int64 `json:"total_bytes"`
	// Warnings 是 manifest 兼容性警告。
	Warnings []string `json:"warnings,omitempty"`
}

// Readme 读取插件 README。
func (s *Service) Readme(ctx context.Context, pluginID string, maxChars int) (*DocumentResult, error) {
	return s.Document(ctx, pluginID, DocumentReadme, maxChars)
}

// Changelog 读取插件更新日志。
func (s *Service) Changelog(ctx context.Context, pluginID string, maxChars int) (*DocumentResult, error) {
	return s.Document(ctx, pluginID, DocumentChangelog, maxChars)
}

// Document 读取已安装或远端插件的 README / 更新日志。
func (s *Service) Document(ctx context.Context, pluginID string, kind DocumentKind, maxChars int) (*DocumentResult, error) {
	if err := s.ensure(); err != nil {
		return nil, err
	}
	reference := strings.TrimSpace(pluginID)
	if reference == "" {
		return nil, ErrBadRequest("plugin_id 不能为空")
	}
	if kind != DocumentReadme && kind != DocumentChangelog {
		return nil, ErrBadRequest("文档类型必须是 readme 或 changelog")
	}
	if maxChars == 0 {
		if kind == DocumentReadme {
			maxChars = defaultReadmeChars
		} else {
			maxChars = defaultChangelogChars
		}
	}
	if maxChars < MinDocumentChars || maxChars > MaxDocumentChars {
		return nil, ErrBadRequest(fmt.Sprintf("max_chars 必须在 %d 到 %d 之间", MinDocumentChars, MaxDocumentChars))
	}

	// 本地已安装插件优先，与 Python 版 prefer_local=True 一致。
	installed, err := s.findInstalled(reference)
	if err != nil {
		return nil, err
	}
	if installed != nil {
		manifest, err := readManifestFile(filepath.Join(installed.Path, "_manifest.json"))
		if err != nil {
			return nil, err
		}
		content, ok, err := readLocalDocument(installed.Path, manifest, kind)
		if err != nil {
			return nil, err
		}
		if ok {
			return buildDocumentResult(installed.ID, installed.Name, kind, content, installed.Path, "local", maxChars), nil
		}
	}

	entry, err := s.Get(ctx, reference)
	if err != nil {
		return nil, err
	}

	// manifest 内联 changelog（含换行或 Markdown 标记）直接返回。
	declared := ""
	if entry.Manifest != nil {
		declared = safeString(entry.Manifest["changelog"])
	}
	if kind == DocumentChangelog {
		if declared != "" && (strings.Contains(declared, "\n") || strings.HasPrefix(declared, "#") || strings.HasPrefix(declared, "- ")) {
			return buildDocumentResult(entry.ID, entry.Name, kind, declared, "manifest", "inline", maxChars), nil
		}
		if declared == "" {
			return buildDocumentResult(entry.ID, entry.Name, kind, "", "manifest", "missing", maxChars), nil
		}
	}

	var rawURL string
	if declared != "" && (strings.HasPrefix(declared, "https://") || strings.HasPrefix(declared, "http://")) {
		rawURL = declared
	} else {
		fileName := "README.md"
		if kind == DocumentChangelog {
			fileName = declared
		}
		resolved, err := githubRawURL(entry.Repo, "main", fileName)
		if err != nil {
			return nil, ErrBadRequest(err.Error())
		}
		rawURL = resolved
	}

	loader := NewHTTPLoader(s.client, rawURL, s.timeout, DefaultMaxDocumentBytes)
	result, err := s.cache.Get(ctx, "doc:"+rawURL, DefaultCatalogTTL, false, loader)
	if err != nil {
		if upstream, ok := AsUpstreamError(err); ok && upstream.StatusCode == 404 {
			return buildDocumentResult(entry.ID, entry.Name, kind, "", rawURL, "missing", maxChars), nil
		}
		return nil, err
	}
	return buildDocumentResult(entry.ID, entry.Name, kind, string(result.Body), rawURL, "remote", maxChars), nil
}

// InspectZip 从 zip 包中读取 _manifest.json 并解析，不安装任何文件。
// 对应 zip_install.py 中“先读取完整目录表并校验 manifest”的步骤。
func InspectZip(zipPath, hostVersion, sdkVersion string) (*ZipInspection, error) {
	reader, err := zip.OpenReader(zipPath)
	if err != nil {
		return nil, ErrBadRequest(fmt.Sprintf("打开插件包失败: %v", err))
	}
	defer func() { _ = reader.Close() }()

	inspection := &ZipInspection{Entries: len(reader.File)}
	var manifestFile *zip.File
	for _, file := range reader.File {
		name := filepath.ToSlash(file.Name)
		if strings.HasPrefix(name, "/") || strings.Contains(name, "..") || strings.Contains(name, "\x00") {
			return nil, ErrBadRequest(fmt.Sprintf("插件包包含非法路径: %s", file.Name))
		}
		inspection.TotalBytes += int64(file.UncompressedSize64)
		parts := strings.Split(strings.TrimSuffix(name, "/"), "/")
		if file.FileInfo().IsDir() {
			continue
		}
		if len(parts) == 1 && parts[0] == "_manifest.json" {
			manifestFile = file
			inspection.Root = ""
			continue
		}
		if len(parts) == 2 && parts[1] == "_manifest.json" {
			if manifestFile != nil && inspection.Root != parts[0] {
				return nil, ErrBadRequest("插件包必须只包含一个插件目录")
			}
			manifestFile = file
			inspection.Root = parts[0]
		}
	}
	if manifestFile == nil {
		return nil, ErrBadRequest("插件包根目录或唯一一层插件目录中必须包含 _manifest.json")
	}

	src, err := manifestFile.Open()
	if err != nil {
		return nil, ErrBadRequest(fmt.Sprintf("读取 _manifest.json 失败: %v", err))
	}
	defer func() { _ = src.Close() }()
	raw, err := io.ReadAll(io.LimitReader(src, 1<<20+1))
	if err != nil {
		return nil, ErrBadRequest(fmt.Sprintf("读取 _manifest.json 失败: %v", err))
	}
	if len(raw) > 1<<20 {
		return nil, ErrBadRequest("_manifest.json 超过 1 MiB")
	}
	var manifest map[string]any
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return nil, ErrBadRequest(fmt.Sprintf("解析 _manifest.json 失败: %v", err))
	}
	if manifest == nil {
		return nil, ErrBadRequest("_manifest.json 顶层必须为 JSON 对象")
	}

	parsed, errs, warns := pluginruntime.ParseManifest(manifest, hostVersion, sdkVersion, false)
	if parsed == nil {
		return nil, ErrBadRequest("插件校验失败: " + strings.Join(errs, "；"))
	}
	inspection.Manifest = parsed
	inspection.Raw = manifest
	inspection.Warnings = warns
	return inspection, nil
}

// readLocalDocument 读取插件目录内的 README / CHANGELOG。
// 对应 Python 版 read_local_document：所有路径都必须留在插件目录内。
func readLocalDocument(folder string, manifest map[string]any, kind DocumentKind) (string, bool, error) {
	declared := ""
	if kind == DocumentChangelog {
		declared = safeString(manifest["changelog"])
	}
	if declared != "" && (strings.Contains(declared, "\n") || strings.HasPrefix(declared, "#") || strings.HasPrefix(declared, "- ")) {
		return declared, true, nil
	}

	var path string
	if declared != "" && !strings.HasPrefix(declared, "https://") && !strings.HasPrefix(declared, "http://") {
		path = filepath.Join(folder, filepath.FromSlash(declared))
	} else {
		fileName := "readme.md"
		if kind == DocumentChangelog {
			fileName = "changelog.md"
		}
		entries, err := os.ReadDir(folder)
		if err != nil {
			return "", false, fmt.Errorf("读取插件目录失败: %w", err)
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			if strings.EqualFold(entry.Name(), fileName) {
				path = filepath.Join(folder, entry.Name())
				break
			}
		}
	}
	if path == "" {
		return "", false, nil
	}

	rel, err := filepath.Rel(folder, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false, ErrBadRequest("插件文档路径超出插件目录")
	}
	file, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("读取插件文档失败: %w", err)
	}
	defer func() { _ = file.Close() }()
	raw, err := io.ReadAll(io.LimitReader(file, maxLocalDocumentBytes+1))
	if err != nil {
		return "", false, fmt.Errorf("读取插件文档失败: %w", err)
	}
	if len(raw) > maxLocalDocumentBytes {
		return "", false, ErrBadRequest("插件文档超过 4 MiB")
	}
	return string(raw), true, nil
}

// buildDocumentResult 按 maxChars 截断文档。
func buildDocumentResult(pluginID, name string, kind DocumentKind, content, source, sourceType string, maxChars int) *DocumentResult {
	chars := len([]rune(content))
	truncated := chars > maxChars
	if truncated {
		content = string([]rune(content)[:maxChars])
	}
	return &DocumentResult{
		Success:    true,
		PluginID:   pluginID,
		Name:       name,
		Kind:       kind,
		Content:    content,
		Chars:      chars,
		Truncated:  truncated,
		Source:     source,
		SourceType: sourceType,
	}
}

// githubRawURL 把仓库地址转换为 raw.githubusercontent.com 文档地址。
func githubRawURL(repo, branch, filePath string) (string, error) {
	repository := strings.TrimSpace(repo)
	repository = strings.TrimPrefix(repository, "https://github.com/")
	repository = strings.TrimPrefix(repository, "http://github.com/")
	repository = strings.TrimSuffix(repository, ".git")
	repository = strings.Trim(repository, "/")
	parts := strings.Split(repository, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", fmt.Errorf("插件仓库必须是 https://github.com/owner/repo 地址: %s", repo)
	}
	if strings.TrimSpace(filePath) == "" {
		return "", fmt.Errorf("文档文件名不能为空")
	}
	return rawURL("https://raw.githubusercontent.com", repository, branch, filePath)
}
