// Package market 的发布解析、下载、安装、卸载与更新检查。
//
// 对应 Python 版 src/plugin_market/releases.py 与
// src/webui/routers/plugin/{management.py,zip_install.py} 中的安装流程：
//   - latest / 指定 tag 的发布解析；
//   - 下载 zip 时限制大小并在声明 sha256 时强校验；
//   - 解压、manifest 校验通过后才发布到运行时加载的插件目录；
//   - 卸载与更新检测。
package market

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"

	pluginruntime "github.com/maibot/maibot/internal/plugin/runtime"
)

// Release 是一个可安装的插件发布版本。
// 对应 Python 版 releases.PluginRelease。
type Release struct {
	Version     string         `json:"version"`
	Tag         string         `json:"tag"`
	Commit      string         `json:"commit,omitempty"`
	Prerelease  bool           `json:"prerelease"`
	Yanked      bool           `json:"yanked"`
	Manifest    map[string]any `json:"manifest,omitempty"`
	DownloadURL string         `json:"download_url,omitempty"`
	SHA256      string         `json:"sha256,omitempty"`
	Notes       string         `json:"release_notes,omitempty"`
	PublishedAt string         `json:"published_at,omitempty"`
}

// DownloadInfo 是插件包下载结果。
type DownloadInfo struct {
	// Path 是下载后的本地路径。
	Path string
	// Size 是文件字节数。
	Size int64
	// SHA256 是实际计算出的摘要。
	SHA256 string
	// URL 是下载地址。
	URL string
}

// InstallResult 是插件安装结果。
type InstallResult struct {
	PluginID string `json:"plugin_id"`
	Name     string `json:"name"`
	Version  string `json:"version"`
	Path     string `json:"path"`
	// Installs 是该插件累计安装次数。
	Installs int `json:"installs"`
}

// UninstallResult 是插件卸载结果。
type UninstallResult struct {
	PluginID string `json:"plugin_id"`
	Path     string `json:"path"`
}

// UpdateInfo 是单个已安装插件的更新检查结果。
type UpdateInfo struct {
	PluginID         string `json:"plugin_id"`
	Name             string `json:"name"`
	InstalledVersion string `json:"installed_version"`
	LatestVersion    string `json:"latest_version,omitempty"`
	UpdateAvailable  bool   `json:"update_available"`
}

// InstalledPlugin 是扫描插件目录得到的已安装插件。
type InstalledPlugin struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Version string `json:"version"`
	Path    string `json:"path"`
}

// ReleaseFromEntry 用清单条目构造发布信息（索引只给出最新版本时使用）。
func ReleaseFromEntry(entry CatalogEntry) Release {
	rel := Release{
		Version:     entry.Version,
		Tag:         firstNonEmpty(entry.Release, entry.Version),
		Manifest:    entry.Manifest,
		DownloadURL: entry.DownloadURL,
		SHA256:      entry.SHA256,
		PublishedAt: entry.PublishedAt,
	}
	if rel.DownloadURL == "" && rel.Tag != "" && entry.Repo != "" {
		rel.DownloadURL = ArchiveDownloadURL(entry.Repo, rel.Tag)
	}
	return rel
}

// ResolveRelease 解析要安装的发布版本。
// version 为 "latest" 时选择最高兼容稳定版本；否则按版本号或 tag 精确匹配。
func ResolveRelease(entry CatalogEntry, version string) (*Release, error) {
	requested := strings.TrimSpace(version)
	if requested == "" {
		requested = "latest"
	}

	candidates := mergeReleases(nil, entry.Releases)
	if len(candidates) == 0 {
		fallback := ReleaseFromEntry(entry)
		if fallback.Version == "" {
			return nil, ErrBadRequest("暂无可安装版本")
		}
		candidates = []Release{fallback}
	}

	if strings.EqualFold(requested, "latest") {
		// 优先稳定版；没有稳定版时退回任意未撤回版本。
		for i := range candidates {
			if candidates[i].Yanked || candidates[i].Prerelease {
				continue
			}
			rel := candidates[i]
			return &rel, nil
		}
		for i := range candidates {
			if candidates[i].Yanked {
				continue
			}
			rel := candidates[i]
			return &rel, nil
		}
		return nil, ErrBadRequest("没有可安装的兼容稳定版本")
	}

	normalized := normalizeTag(requested)
	for i := range candidates {
		rel := candidates[i]
		if normalizeTag(rel.Version) == normalized || normalizeTag(rel.Tag) == normalized {
			if rel.Yanked {
				return nil, ErrBadRequest("该版本已撤回")
			}
			return &rel, nil
		}
	}
	return nil, ErrBadRequest("发布版本不存在")
}

// ArchiveDownloadURL 由仓库地址与 tag 推导 GitHub 源码压缩包地址。
func ArchiveDownloadURL(repo, tag string) string {
	repository := strings.TrimSpace(repo)
	repository = strings.TrimPrefix(repository, "https://github.com/")
	repository = strings.TrimSuffix(repository, ".git")
	repository = strings.Trim(repository, "/")
	if repository == "" || strings.TrimSpace(tag) == "" {
		return ""
	}
	return fmt.Sprintf("https://github.com/%s/archive/refs/tags/%s.zip",
		repository, url.PathEscape(tag))
}

// DownloadRelease 下载发布包到 dest，限制大小并在声明 sha256 时强校验。
// 失败时不会留下目标文件。
func DownloadRelease(ctx context.Context, client *http.Client, rel Release, dest string, maxBytes int64) (DownloadInfo, error) {
	if strings.TrimSpace(rel.DownloadURL) == "" {
		return DownloadInfo{}, ErrBadRequest("发布版本缺少下载地址")
	}
	if client == nil {
		client = &http.Client{}
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxDownloadBytes
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rel.DownloadURL, nil)
	if err != nil {
		return DownloadInfo{}, fmt.Errorf("创建下载请求失败: %w", err)
	}
	req.Header.Set("Accept", "application/zip, application/octet-stream, */*")
	req.Header.Set("User-Agent", UserAgent)

	resp, err := client.Do(req)
	if err != nil {
		return DownloadInfo{}, NewUpstreamError(rel.DownloadURL, 0, "", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return DownloadInfo{}, NewUpstreamError(rel.DownloadURL, resp.StatusCode, strings.TrimSpace(string(body)), nil)
	}
	if resp.ContentLength > maxBytes {
		return DownloadInfo{}, wrapMarket(502, "插件包超过 %d 字节上限: %s", maxBytes, rel.DownloadURL)
	}

	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return DownloadInfo{}, fmt.Errorf("创建下载目录失败: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".market-download-*.tmp")
	if err != nil {
		return DownloadInfo{}, fmt.Errorf("创建下载临时文件失败: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }

	hasher := sha256.New()
	written, err := io.Copy(io.MultiWriter(tmp, hasher), io.LimitReader(resp.Body, maxBytes+1))
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		cleanup()
		return DownloadInfo{}, NewUpstreamError(rel.DownloadURL, resp.StatusCode, "", err)
	}
	if written > maxBytes {
		cleanup()
		return DownloadInfo{}, wrapMarket(502, "插件包超过 %d 字节上限: %s", maxBytes, rel.DownloadURL)
	}

	actual := hex.EncodeToString(hasher.Sum(nil))
	if expected := strings.TrimSpace(rel.SHA256); expected != "" && !strings.EqualFold(expected, actual) {
		cleanup()
		return DownloadInfo{}, wrapMarket(502, "插件包 sha256 校验失败: 期望 %s，实际 %s", expected, actual)
	}
	if err := os.Rename(tmpName, dest); err != nil {
		cleanup()
		return DownloadInfo{}, fmt.Errorf("保存插件包失败: %w", err)
	}
	return DownloadInfo{Path: dest, Size: written, SHA256: actual, URL: rel.DownloadURL}, nil
}

// ParseReleaseIndex 解析 plugin_versions.json 风格的版本索引。
// 返回以插件 ID / manifest_id（小写）为键的发布列表。
func ParseReleaseIndex(data []byte) (map[string][]Release, error) {
	var payload struct {
		SchemaVersion int `json:"schema_version"`
		Plugins       []struct {
			ID            string           `json:"id"`
			ManifestID    string           `json:"manifest_id"`
			RepositoryURL string           `json:"repositoryUrl"`
			Mode          string           `json:"mode"`
			SyncError     string           `json:"sync_error"`
			Versions      []map[string]any `json:"versions"`
		} `json:"plugins"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, fmt.Errorf("解析插件版本索引失败: %w", err)
	}

	out := map[string][]Release{}
	for _, entry := range payload.Plugins {
		seen := map[string]bool{}
		releases := make([]Release, 0, len(entry.Versions))
		for _, raw := range entry.Versions {
			rel := parseReleaseMap(raw)
			if rel.Version == "" {
				return nil, fmt.Errorf("版本索引缺少 version: %s", entry.ID)
			}
			if seen[rel.Version] {
				return nil, fmt.Errorf("版本索引版本重复: %s", entry.ID)
			}
			seen[rel.Version] = true
			if rel.Manifest != nil {
				if manifestVersion := safeString(rel.Manifest["version"]); manifestVersion != "" && manifestVersion != rel.Version {
					return nil, fmt.Errorf("版本索引 manifest 版本不匹配: %s", entry.ID)
				}
			}
			if rel.DownloadURL == "" && entry.RepositoryURL != "" {
				rel.DownloadURL = ArchiveDownloadURL(entry.RepositoryURL, rel.Tag)
			}
			releases = append(releases, rel)
		}
		releases = mergeReleases(nil, releases)
		for _, key := range []string{entry.ID, entry.ManifestID} {
			key = strings.ToLower(strings.TrimSpace(key))
			if key == "" {
				continue
			}
			out[key] = releases
		}
	}
	return out, nil
}

// AttachReleases 把版本索引中的发布列表合并到清单条目。
func AttachReleases(entries []CatalogEntry, index map[string][]Release) []CatalogEntry {
	if len(index) == 0 {
		return entries
	}
	out := make([]CatalogEntry, len(entries))
	for i, entry := range entries {
		out[i] = entry
		if releases, ok := index[strings.ToLower(entry.ID)]; ok {
			out[i].Releases = mergeReleases(out[i].Releases, releases)
		}
	}
	return out
}

// ManifestCompatibility 校验 manifest 并返回错误列表。
// 对应 Python 版 releases.manifest_compatibility。
func ManifestCompatibility(manifest map[string]any, hostVersion, sdkVersion string) []string {
	if manifest == nil {
		return nil
	}
	_, errs, _ := pluginruntime.ParseManifest(manifest, hostVersion, sdkVersion, false)
	return errs
}

// parseReleaseMap 把索引中的发布对象转换为 Release。
func parseReleaseMap(raw map[string]any) Release {
	rel := Release{
		Version:     safeString(raw["version"]),
		Tag:         safeString(raw["tag"]),
		Commit:      safeString(raw["commit"]),
		Prerelease:  safeBool(raw["prerelease"]),
		Yanked:      safeBool(raw["yanked"]),
		Manifest:    mapValue(raw["manifest"]),
		DownloadURL: firstNonEmpty(safeString(raw["download_url"]), safeString(raw["asset_url"]), safeString(raw["url"])),
		SHA256:      firstNonEmpty(safeString(raw["sha256"]), safeString(raw["checksum"])),
		Notes:       firstNonEmpty(safeString(raw["release_notes"]), safeString(raw["notes"])),
		PublishedAt: safeString(raw["published_at"]),
	}
	if rel.Version == "" {
		rel.Version = safeString(rel.Manifest["version"])
	}
	if rel.Tag == "" {
		rel.Tag = rel.Version
	}
	return rel
}

// normalizeTag 去掉 tag 的 v 前缀并转小写，用于版本匹配。
func normalizeTag(tag string) string {
	return strings.ToLower(strings.TrimPrefix(strings.TrimSpace(tag), "v"))
}

// pluginFolderName 把插件 ID 映射为安装目录名。
// 与 Python 版 get_plugin_candidate_paths 的 folder_name 一致（点号转下划线），
// 并额外把横线转下划线，避免与 runtime 的插件数据目录 <data/plugins>/<plugin_id> 冲突。
func pluginFolderName(pluginID string) string {
	return strings.NewReplacer(".", "_", "-", "_").Replace(pluginID)
}

// sanitizeFileName 生成安全的临时文件名片段。
func sanitizeFileName(name string) string {
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "plugin"
	}
	return b.String()
}

// findManifestRoot 在解压目录中定位包含 _manifest.json 的根目录。
// 兼容 zip 包内再套一层仓库目录的情况（对应 zip_install.py 的 root 判定）。
func findManifestRoot(root string) (string, error) {
	if _, err := os.Stat(filepath.Join(root, "_manifest.json")); err == nil {
		return root, nil
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return "", fmt.Errorf("读取解压目录失败: %w", err)
	}
	candidates := []string{}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if strings.HasPrefix(entry.Name(), ".") || strings.HasPrefix(entry.Name(), "__") {
			continue
		}
		dir := filepath.Join(root, entry.Name())
		if _, err := os.Stat(filepath.Join(dir, "_manifest.json")); err == nil {
			candidates = append(candidates, dir)
		}
	}
	switch len(candidates) {
	case 0:
		return "", fmt.Errorf("插件包根目录或唯一一层插件目录中必须包含 _manifest.json")
	case 1:
		return candidates[0], nil
	default:
		return "", fmt.Errorf("插件包必须只包含一个插件目录")
	}
}

// readManifestFile 读取并解析 manifest JSON 对象（上限 1 MiB）。
func readManifestFile(path string) (map[string]any, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("读取 _manifest.json 失败: %w", err)
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, 1<<20+1))
	if err != nil {
		return nil, fmt.Errorf("读取 _manifest.json 失败: %w", err)
	}
	if len(raw) > 1<<20 {
		return nil, fmt.Errorf("_manifest.json 超过 1 MiB")
	}
	var manifest map[string]any
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return nil, fmt.Errorf("解析 _manifest.json 失败: %w", err)
	}
	if manifest == nil {
		return nil, fmt.Errorf("_manifest.json 顶层必须为 JSON 对象")
	}
	return manifest, nil
}

// InstalledPlugins 扫描运行时插件目录，返回可解析的已安装插件。
func (s *Service) InstalledPlugins() ([]InstalledPlugin, error) {
	entries, err := os.ReadDir(s.pluginsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("读取插件目录失败: %w", err)
	}
	out := []InstalledPlugin{}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(s.pluginsDir, entry.Name())
		if pluginruntime.IsReservedPluginDirectory(dir) {
			continue
		}
		info, err := entry.Info()
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		manifest, err := readManifestFile(filepath.Join(dir, "_manifest.json"))
		if err != nil {
			continue
		}
		// 只列出**真正受支持**（可被加载）的 manifest 版本。
		//
		// 这里用「受支持集合」而不是「最低版本下限」：
		// 未来的 manifest 版本（> 当前支持版本）虽然可以出现在**市场目录**里
		// （那是给使用者看的信号：「有更新版本可用」），
		// 但它**装进来也加载不了** —— 把它列进「已安装」只会让人困惑：
		// 明明显示已安装，却一调用就失败。
		// 与 Python 参考实现 `src/webui/routers/plugin/release_install.py`
		// 的 `!= 2` 判断一致。
		if !pluginruntime.IsSupportedManifestVersion(safeInt(manifest["manifest_version"], 0)) {
			continue
		}
		id := safeString(manifest["id"])
		if id == "" {
			continue
		}
		out = append(out, InstalledPlugin{
			ID:      id,
			Name:    safeString(manifest["name"]),
			Version: safeString(manifest["version"]),
			Path:    dir,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		return strings.ToLower(out[i].ID) < strings.ToLower(out[j].ID)
	})
	return out, nil
}

// findInstalled 按插件 ID 查找已安装插件；先精确匹配再大小写不敏感匹配。
func (s *Service) findInstalled(pluginID string) (*InstalledPlugin, error) {
	list, err := s.InstalledPlugins()
	if err != nil {
		return nil, err
	}
	reference := strings.TrimSpace(pluginID)
	var folded []InstalledPlugin
	for _, item := range list {
		if item.ID == reference {
			found := item
			return &found, nil
		}
		if strings.EqualFold(item.ID, reference) {
			folded = append(folded, item)
		}
	}
	if len(folded) > 1 {
		return nil, ErrConflict(fmt.Sprintf("多个本地插件匹配该 ID，请指定准确 ID: %s", pluginID))
	}
	if len(folded) == 1 {
		found := folded[0]
		return &found, nil
	}
	return nil, nil
}

// Install 下载并安装指定版本的插件。
// version 为空或 "latest" 时安装最新稳定版。
func (s *Service) Install(ctx context.Context, pluginID, version string) (*InstallResult, error) {
	if err := s.ensure(); err != nil {
		return nil, err
	}
	entry, err := s.Get(ctx, pluginID)
	if err != nil {
		return nil, err
	}
	if _, err := pluginruntime.ValidatePluginIDForPath(entry.ID); err != nil {
		return nil, ErrBadRequest(fmt.Sprintf("非法插件 ID: %s", entry.ID))
	}
	release, err := ResolveRelease(*entry, version)
	if err != nil {
		return nil, err
	}

	installed, err := s.findInstalled(entry.ID)
	if err != nil {
		return nil, err
	}
	if installed != nil {
		return nil, ErrConflict(fmt.Sprintf("插件 %s 已安装，请先卸载后再安装", entry.ID))
	}

	if err := os.MkdirAll(s.pluginsDir, 0o755); err != nil {
		return nil, fmt.Errorf("创建插件目录失败: %w", err)
	}
	tempDir := filepath.Join(s.rootDir, "temp", "market")
	if err := os.MkdirAll(tempDir, 0o755); err != nil {
		return nil, fmt.Errorf("创建插件下载目录失败: %w", err)
	}
	downloadPath := filepath.Join(tempDir, fmt.Sprintf("%s-%d.zip", sanitizeFileName(entry.ID), s.now().UnixNano()))
	defer func() { _ = os.Remove(downloadPath) }()

	info, err := DownloadRelease(ctx, s.client, *release, downloadPath, s.maxDownloadBytes)
	if err != nil {
		return nil, err
	}

	// 通过 runtime 上传暂存库中转：暂存会再次校验插件 ID 与大小，
	// 领取后的文件位于该插件的数据目录，便于统一回收。
	// 超过上传上限的插件包直接使用下载文件，避免受 20 MiB 暂存限制。
	archivePath := downloadPath
	if info.Size <= pluginruntime.MaxUploadBytes {
		raw, err := os.ReadFile(downloadPath)
		if err != nil {
			return nil, fmt.Errorf("读取插件包失败: %w", err)
		}
		store, err := pluginruntime.NewUploadStore(filepath.Join(s.rootDir, "temp", "webui-uploads"))
		if err != nil {
			return nil, err
		}
		token, err := store.Stage(entry.ID, raw)
		if err != nil {
			return nil, err
		}
		claimed, err := store.Claim(entry.ID, token, s.rootDir)
		if err != nil {
			return nil, err
		}
		if path, ok := claimed["path"].(string); ok && path != "" {
			archivePath = path
			defer func() { _ = os.Remove(path) }()
		}
	}

	// 解压到与目标同文件系统的临时目录，校验通过后再重命名发布，
	// 避免安装失败留下半截插件目录。
	stagingRoot := filepath.Join(s.pluginsDir, fmt.Sprintf(".market-install-%s-%d",
		sanitizeFileName(entry.ID), s.now().UnixNano()))
	if err := os.MkdirAll(stagingRoot, 0o755); err != nil {
		return nil, fmt.Errorf("创建安装临时目录失败: %w", err)
	}
	defer func() { _ = os.RemoveAll(stagingRoot) }()

	if _, err := pluginruntime.ExtractPluginZip(archivePath, stagingRoot); err != nil {
		return nil, ErrBadRequest(fmt.Sprintf("插件包解压失败: %v", err))
	}
	manifestRoot, err := findManifestRoot(stagingRoot)
	if err != nil {
		return nil, ErrBadRequest(err.Error())
	}
	rawManifest, err := readManifestFile(filepath.Join(manifestRoot, "_manifest.json"))
	if err != nil {
		return nil, ErrBadRequest(err.Error())
	}
	manifest, errs, _ := pluginruntime.ParseManifest(rawManifest, s.hostVersion, s.sdkVersion, false)
	if manifest == nil {
		return nil, ErrBadRequest("插件校验失败: " + strings.Join(errs, "；"))
	}
	if !strings.EqualFold(manifest.ID, entry.ID) {
		return nil, ErrConflict(fmt.Sprintf("插件包 ID 与市场条目不一致: 期望 %s，实际 %s", entry.ID, manifest.ID))
	}

	target := filepath.Join(s.pluginsDir, pluginFolderName(manifest.ID))
	if _, err := os.Stat(target); err == nil {
		return nil, ErrConflict(fmt.Sprintf("插件 %s 已安装，请先卸载后再安装", manifest.ID))
	}
	if err := os.Rename(manifestRoot, target); err != nil {
		return nil, fmt.Errorf("发布插件目录失败: %w", err)
	}

	installs, err := s.engagement.RecordInstall(manifest.ID)
	if err != nil {
		return nil, fmt.Errorf("记录插件安装次数失败: %w", err)
	}
	return &InstallResult{
		PluginID: manifest.ID,
		Name:     manifest.Name,
		Version:  manifest.Version,
		Path:     target,
		Installs: installs,
	}, nil
}

// Uninstall 删除已安装插件目录。
// 与 Python 版一致：只删除插件代码目录，保留 data/plugins/<plugin_id> 下的持久数据。
func (s *Service) Uninstall(ctx context.Context, pluginID string) (*UninstallResult, error) {
	if err := s.ensure(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(pluginID) == "" {
		return nil, ErrBadRequest("plugin_id 不能为空")
	}
	installed, err := s.findInstalled(pluginID)
	if err != nil {
		return nil, err
	}
	if installed == nil {
		return nil, ErrNotFound(fmt.Sprintf("插件未安装: %s", pluginID))
	}

	rel, err := filepath.Rel(s.pluginsDir, installed.Path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, ErrBadRequest("拒绝删除插件目录之外的路径")
	}
	if err := os.RemoveAll(installed.Path); err != nil {
		return nil, fmt.Errorf("卸载插件失败: %w", err)
	}
	return &UninstallResult{PluginID: installed.ID, Path: installed.Path}, nil
}

// CheckUpdates 对比已安装 manifest 版本与市场清单中的最新版本。
func (s *Service) CheckUpdates(ctx context.Context) ([]UpdateInfo, error) {
	if err := s.ensure(); err != nil {
		return nil, err
	}
	installed, err := s.InstalledPlugins()
	if err != nil {
		return nil, err
	}
	catalog, err := s.loadCatalog(ctx, false)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]CatalogEntry, len(catalog))
	for _, entry := range catalog {
		byID[strings.ToLower(entry.ID)] = entry
	}

	out := make([]UpdateInfo, 0, len(installed))
	for _, plugin := range installed {
		info := UpdateInfo{
			PluginID:         plugin.ID,
			Name:             plugin.Name,
			InstalledVersion: plugin.Version,
		}
		if entry, ok := byID[strings.ToLower(plugin.ID)]; ok {
			latest := entry.Version
			// 版本索引可能比清单条目更新，优先使用解析出的最新发布版本。
			if release, err := ResolveRelease(entry, "latest"); err == nil && release.Version != "" {
				latest = release.Version
			}
			info.LatestVersion = latest
			info.UpdateAvailable = latest != "" &&
				pluginruntime.CompareVersions(latest, plugin.Version) > 0
		}
		out = append(out, info)
	}
	return out, nil
}

// safeBool 读取布尔字段。
func safeBool(v any) bool {
	b, _ := v.(bool)
	return b
}
