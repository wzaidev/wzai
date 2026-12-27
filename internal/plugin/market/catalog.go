// Package market 的插件清单（catalog）规范化、合并、筛选与排序。
//
// 对应 Python 版 src/plugin_market/catalog.py：
//   - 把不同信息源的条目统一成 dashboard 展示口径；
//   - 按插件 ID 去重，保留最高 semver；
//   - 关键词 / 分类筛选、统计排序与分页。
package market

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	pluginruntime "github.com/maibot/maibot/internal/plugin/runtime"
)

// 与 Python 版 catalog.PLUGIN_STATS_SORTS 对齐的排序字段。
// Go 版本地市场没有远端点赞 / 飙升数据，保留 name/downloads/updated 三个可用字段。
const (
	SortByName      = "name"
	SortByDownloads = "downloads"
	SortByUpdated   = "updated"
)

// EntryStats 是市场条目的本地统计信息。
// 对应 Python 版 catalog 中条目的 stats 字段（Go 版只统计本地安装量）。
type EntryStats struct {
	// Installs 是本地安装次数。
	Installs int `json:"installs"`
	// Downloads 是远端索引声明的下载量。
	Downloads int `json:"downloads"`
	// UpdatedAt 是条目最后更新时间。
	UpdatedAt string `json:"updated_at,omitempty"`
}

// CatalogEntry 是规范化后的插件市场条目。
// 对应 Python 版 _normalize_plugin_catalog_item 的返回值。
type CatalogEntry struct {
	ID          string         `json:"id"`
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Version     string         `json:"version"`
	Author      string         `json:"author,omitempty"`
	License     string         `json:"license,omitempty"`
	Repo        string         `json:"repo,omitempty"`
	Homepage    string         `json:"homepage,omitempty"`
	Release     string         `json:"release,omitempty"`
	DownloadURL string         `json:"download_url,omitempty"`
	SHA256      string         `json:"sha256,omitempty"`
	Tags        []string       `json:"tags,omitempty"`
	Permissions []string       `json:"permissions,omitempty"`
	UpdatedAt   string         `json:"updated_at,omitempty"`
	PublishedAt string         `json:"published_at,omitempty"`
	Downloads   int            `json:"downloads,omitempty"`
	Manifest    map[string]any `json:"manifest,omitempty"`
	Releases    []Release      `json:"releases,omitempty"`
	// Sources 记录提供该条目的信息源 ID（合并时取并集）。
	Sources []string `json:"sources,omitempty"`
	// Stats 是本地统计（安装次数等）。
	Stats EntryStats `json:"stats"`
}

// ParseIndex 解析插件索引。
//
// 支持两种布局（与官方 plugin-repo 风格一致）：
//   - 顶层 JSON 数组：[{id, name, description, version, repo, release, download_url, tags, permissions}, ...]
//   - 顶层对象：{"plugins": [...]} 或 {"data": [...]}
//
// 无法规范化的条目会被跳过（对应 Python 版返回 None 的条目）。
func ParseIndex(data []byte) ([]CatalogEntry, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("插件索引为空")
	}

	var items []map[string]any
	switch trimmed[0] {
	case '[':
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, fmt.Errorf("解析插件索引失败: %w", err)
		}
	case '{':
		var obj map[string]any
		if err := json.Unmarshal(trimmed, &obj); err != nil {
			return nil, fmt.Errorf("解析插件索引失败: %w", err)
		}
		for _, key := range []string{"plugins", "data"} {
			if raw, ok := obj[key]; ok {
				list, ok := raw.([]any)
				if !ok {
					return nil, fmt.Errorf("插件索引字段 %s 必须为数组", key)
				}
				items = make([]map[string]any, 0, len(list))
				for _, item := range list {
					m, ok := item.(map[string]any)
					if !ok {
						return nil, fmt.Errorf("插件索引字段 %s 中存在非对象条目", key)
					}
					items = append(items, m)
				}
				break
			}
		}
		if items == nil {
			// 单条对象也允许，便于自定义源只暴露一个插件。
			if _, ok := obj["id"]; ok {
				items = []map[string]any{obj}
			} else {
				return nil, fmt.Errorf("插件索引缺少 plugins 数组")
			}
		}
	default:
		return nil, fmt.Errorf("插件索引必须是 JSON 数组或对象")
	}

	entries := make([]CatalogEntry, 0, len(items))
	for _, item := range items {
		entry, ok := NormalizeEntry(item)
		if !ok {
			continue
		}
		entries = append(entries, *entry)
	}
	return entries, nil
}

// NormalizeEntry 把索引中的原始条目规范化为 CatalogEntry。
// 返回 false 表示该条目缺少必要字段或 manifest 版本过低，应当跳过。
func NormalizeEntry(raw map[string]any) (*CatalogEntry, bool) {
	manifest := mapValue(raw["manifest"])
	if manifest != nil {
		if safeInt(manifest["manifest_version"], 0) < pluginruntime.MinPluginManifestVersion {
			return nil, false
		}
	}
	urls := mapValue(manifest["urls"])
	authorMap := mapValue(manifest["author"])

	id := firstNonEmpty(
		safeString(manifest["id"]),
		safeString(raw["id"]),
		safeString(raw["marketplace_id"]),
	)
	name := firstNonEmpty(safeString(manifest["name"]), safeString(raw["name"]))
	version := firstNonEmpty(safeString(manifest["version"]), safeString(raw["version"]))
	if id == "" || name == "" || version == "" {
		return nil, false
	}

	entry := &CatalogEntry{
		ID:          id,
		Name:        name,
		Description: firstNonEmpty(safeString(manifest["description"]), safeString(raw["description"])),
		Version:     version,
		Author:      firstNonEmpty(safeString(authorMap["name"]), safeString(raw["author"])),
		License:     firstNonEmpty(safeString(manifest["license"]), safeString(raw["license"])),
		Repo: firstNonEmpty(
			safeString(raw["repo"]),
			safeString(raw["repository_url"]),
			safeString(urls["repository"]),
		),
		Homepage:    firstNonEmpty(safeString(raw["homepage"]), safeString(urls["homepage"])),
		UpdatedAt:   firstNonEmpty(safeString(raw["updated_at"]), safeString(raw["published_at"])),
		PublishedAt: safeString(raw["published_at"]),
		Downloads:   safeInt(raw["downloads"], 0),
		Manifest:    manifest,
	}
	if stats := mapValue(raw["stats"]); stats != nil {
		entry.Downloads = safeInt(stats["downloads"], entry.Downloads)
	}

	// release 既可能是字符串（tag），也可能是对象（官方市场风格）。
	rawRelease := raw["release"]
	switch v := rawRelease.(type) {
	case string:
		entry.Release = strings.TrimSpace(v)
	case map[string]any:
		rel := parseReleaseMap(v)
		if rel.Version != "" {
			entry.Releases = append(entry.Releases, rel)
		}
		entry.Release = firstNonEmpty(rel.Tag, entry.Release)
		entry.DownloadURL = firstNonEmpty(rel.DownloadURL, entry.DownloadURL)
		entry.SHA256 = firstNonEmpty(rel.SHA256, entry.SHA256)
	}

	// 顶层 release 对象 / releases 数组。
	if list, ok := raw["releases"].([]any); ok {
		for _, item := range list {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			rel := parseReleaseMap(m)
			if rel.Version != "" {
				entry.Releases = append(entry.Releases, rel)
			}
		}
	}

	entry.DownloadURL = firstNonEmpty(
		safeString(raw["download_url"]),
		safeString(raw["download"]),
		entry.DownloadURL,
	)
	entry.SHA256 = firstNonEmpty(
		safeString(raw["sha256"]),
		safeString(raw["checksum"]),
		entry.SHA256,
	)
	entry.Tags = stringList(raw["tags"])
	if len(entry.Tags) == 0 {
		entry.Tags = append(stringList(manifest["keywords"]), stringList(manifest["categories"])...)
	}
	entry.Tags = unionStrings(nil, entry.Tags)
	entry.Permissions = unionStrings(nil, stringList(raw["permissions"]))
	if len(entry.Permissions) == 0 {
		entry.Permissions = unionStrings(nil, stringList(manifest["capabilities"]))
	}

	entry.Releases = mergeReleases(nil, entry.Releases)
	return entry, true
}

// MergeCatalogs 合并多个信息源的条目：按插件 ID（大小写不敏感）去重，
// 保留最高 semver；版本相同时优先保留带下载地址的条目。
func MergeCatalogs(lists ...[]CatalogEntry) []CatalogEntry {
	merged := map[string]*CatalogEntry{}
	for _, list := range lists {
		for _, item := range list {
			key := strings.ToLower(strings.TrimSpace(item.ID))
			if key == "" {
				continue
			}
			current, exists := merged[key]
			if !exists {
				copyItem := item
				merged[key] = &copyItem
				continue
			}
			cmp := pluginruntime.CompareVersions(item.Version, current.Version)
			preferNew := cmp > 0
			if cmp == 0 && current.DownloadURL == "" && item.DownloadURL != "" {
				preferNew = true
			}
			if preferNew {
				combined := item
				combined.Sources = unionStrings(current.Sources, item.Sources)
				combined.Tags = unionStrings(current.Tags, item.Tags)
				combined.Permissions = unionStrings(current.Permissions, item.Permissions)
				combined.Releases = mergeReleases(current.Releases, item.Releases)
				if combined.DownloadURL == "" {
					combined.DownloadURL = current.DownloadURL
				}
				if combined.SHA256 == "" {
					combined.SHA256 = current.SHA256
				}
				merged[key] = &combined
			} else {
				current.Sources = unionStrings(current.Sources, item.Sources)
				current.Tags = unionStrings(current.Tags, item.Tags)
				current.Permissions = unionStrings(current.Permissions, item.Permissions)
				current.Releases = mergeReleases(current.Releases, item.Releases)
				if current.DownloadURL == "" {
					current.DownloadURL = item.DownloadURL
				}
				if current.SHA256 == "" {
					current.SHA256 = item.SHA256
				}
			}
		}
	}

	out := make([]CatalogEntry, 0, len(merged))
	for _, entry := range merged {
		out = append(out, *entry)
	}
	sort.SliceStable(out, func(i, j int) bool {
		ni := strings.ToLower(out[i].Name)
		nj := strings.ToLower(out[j].Name)
		if ni != nj {
			return ni < nj
		}
		return strings.ToLower(out[i].ID) < strings.ToLower(out[j].ID)
	})
	return out
}

// FilterEntries 按关键词筛选插件。
// 关键词按空白拆分，全部命中才算匹配；匹配范围与 Python 版 _plugin_search_text 一致。
func FilterEntries(entries []CatalogEntry, query string) []CatalogEntry {
	terms := strings.Fields(strings.ToLower(strings.TrimSpace(query)))
	if len(terms) == 0 {
		return append([]CatalogEntry(nil), entries...)
	}
	out := make([]CatalogEntry, 0, len(entries))
	for _, entry := range entries {
		text := entrySearchText(entry)
		matched := true
		for _, term := range terms {
			if !strings.Contains(text, term) {
				matched = false
				break
			}
		}
		if matched {
			out = append(out, entry)
		}
	}
	return out
}

// FilterByCategory 按分类（标签）筛选；空分类表示不过滤。
func FilterByCategory(entries []CatalogEntry, category string) []CatalogEntry {
	normalized := strings.ToLower(strings.TrimSpace(category))
	if normalized == "" {
		return append([]CatalogEntry(nil), entries...)
	}
	out := make([]CatalogEntry, 0, len(entries))
	for _, entry := range entries {
		for _, tag := range entry.Tags {
			if strings.Contains(strings.ToLower(tag), normalized) {
				out = append(out, entry)
				break
			}
		}
	}
	return out
}

// SortEntries 按指定字段排序；支持 name / downloads / updated。
// 对应 Python 版 _sort_stat_plugins 的排序语义：缺失指标不参与排序。
func SortEntries(entries []CatalogEntry, sortBy string) ([]CatalogEntry, error) {
	out := append([]CatalogEntry(nil), entries...)
	switch sortBy {
	case "", SortByName:
		sort.SliceStable(out, func(i, j int) bool {
			ni := strings.ToLower(out[i].Name)
			nj := strings.ToLower(out[j].Name)
			if ni != nj {
				return ni < nj
			}
			return strings.ToLower(out[i].ID) < strings.ToLower(out[j].ID)
		})
	case SortByDownloads:
		filtered := out[:0]
		for _, entry := range out {
			if entry.Downloads > 0 {
				filtered = append(filtered, entry)
			}
		}
		out = filtered
		sort.SliceStable(out, func(i, j int) bool {
			if out[i].Downloads != out[j].Downloads {
				return out[i].Downloads > out[j].Downloads
			}
			return strings.ToLower(out[i].ID) < strings.ToLower(out[j].ID)
		})
	case SortByUpdated:
		filtered := out[:0]
		for _, entry := range out {
			if strings.TrimSpace(entry.UpdatedAt) != "" {
				filtered = append(filtered, entry)
			}
		}
		out = filtered
		sort.SliceStable(out, func(i, j int) bool {
			if out[i].UpdatedAt != out[j].UpdatedAt {
				return out[i].UpdatedAt > out[j].UpdatedAt
			}
			return strings.ToLower(out[i].ID) < strings.ToLower(out[j].ID)
		})
	default:
		return nil, ErrBadRequest(fmt.Sprintf("sort_by 必须是 name、downloads 或 updated: %s", sortBy))
	}
	return out, nil
}

// SearchResult 是搜索 / 分页结果。
type SearchResult struct {
	Query       string         `json:"query"`
	SortBy      string         `json:"sort_by"`
	Page        int            `json:"page"`
	Size        int            `json:"size"`
	Total       int            `json:"total"`
	Matched     int            `json:"matched"`
	TotalPages  int            `json:"total_pages"`
	HasNext     bool           `json:"has_next"`
	HasPrevious bool           `json:"has_previous"`
	Categories  []string       `json:"available_categories"`
	Items       []CatalogEntry `json:"plugins"`
}

// SearchCatalog 执行筛选、排序与分页。
// page 从 1 开始；size 范围为 1..50，缺省 20（与 Python 版 MarketSearch 一致）。
func SearchCatalog(entries []CatalogEntry, query string, page, size int, sortBy string) (*SearchResult, error) {
	if page < 1 {
		return nil, ErrBadRequest("page 必须大于等于 1")
	}
	if size <= 0 {
		size = 20
	}
	if size > 50 {
		return nil, ErrBadRequest("limit 必须小于等于 50")
	}

	sorted, err := SortEntries(entries, sortBy)
	if err != nil {
		return nil, err
	}
	matched := FilterEntries(sorted, query)
	totalPages := (len(matched) + size - 1) / size
	start := (page - 1) * size
	end := start + size
	if start > len(matched) {
		start = len(matched)
	}
	if end > len(matched) {
		end = len(matched)
	}
	items := append([]CatalogEntry(nil), matched[start:end]...)
	if items == nil {
		items = []CatalogEntry{}
	}

	categories := map[string]bool{}
	for _, entry := range entries {
		for _, tag := range entry.Tags {
			if tag != "" {
				categories[tag] = true
			}
		}
	}
	categoryList := make([]string, 0, len(categories))
	for tag := range categories {
		categoryList = append(categoryList, tag)
	}
	sort.Strings(categoryList)

	return &SearchResult{
		Query:       query,
		SortBy:      firstNonEmpty(sortBy, SortByName),
		Page:        page,
		Size:        size,
		Total:       len(entries),
		Matched:     len(matched),
		TotalPages:  totalPages,
		HasNext:     page < totalPages,
		HasPrevious: page > 1 && totalPages > 0,
		Categories:  categoryList,
		Items:       items,
	}, nil
}

// entrySearchText 构建插件搜索文本，对应 Python 版 _plugin_search_text。
func entrySearchText(entry CatalogEntry) string {
	parts := []string{
		entry.ID, entry.Name, entry.Description, entry.Repo, entry.Homepage, entry.Author,
	}
	parts = append(parts, entry.Tags...)
	parts = append(parts, entry.Permissions...)
	return strings.ToLower(strings.Join(parts, " "))
}

// mergeReleases 合并两个发布列表：按版本去重并保留较高版本。
func mergeReleases(a, b []Release) []Release {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	byVersion := map[string]Release{}
	order := []string{}
	add := func(rel Release) {
		key := strings.ToLower(firstNonEmpty(rel.Version, rel.Tag))
		if key == "" {
			return
		}
		current, exists := byVersion[key]
		if !exists {
			byVersion[key] = rel
			order = append(order, key)
			return
		}
		if pluginruntime.CompareVersions(rel.Version, current.Version) > 0 {
			byVersion[key] = rel
		}
	}
	for _, rel := range a {
		add(rel)
	}
	for _, rel := range b {
		add(rel)
	}
	out := make([]Release, 0, len(byVersion))
	for _, key := range order {
		out = append(out, byVersion[key])
	}
	sort.SliceStable(out, func(i, j int) bool {
		return pluginruntime.CompareVersions(out[i].Version, out[j].Version) > 0
	})
	return out
}

// —— 通用类型转换辅助，对应 Python 版 _safe_string / _safe_int / _string_list ——

func safeString(v any) string {
	switch value := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(value)
	case json.Number:
		return value.String()
	default:
		return strings.TrimSpace(fmt.Sprintf("%v", value))
	}
}

func safeInt(v any, def int) int {
	switch value := v.(type) {
	case int:
		return value
	case int64:
		return int(value)
	case float64:
		return int(value)
	case json.Number:
		i, err := value.Int64()
		if err != nil {
			return def
		}
		return int(i)
	case string:
		i, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil {
			return def
		}
		return i
	default:
		return def
	}
}

func stringList(v any) []string {
	list, ok := v.([]any)
	if !ok {
		if list, ok := v.([]string); ok {
			out := make([]string, 0, len(list))
			for _, item := range list {
				if s := strings.TrimSpace(item); s != "" {
					out = append(out, s)
				}
			}
			return out
		}
		return nil
	}
	out := make([]string, 0, len(list))
	for _, item := range list {
		if s := safeString(item); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func mapValue(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// unionStrings 合并字符串切片并去重（大小写不敏感），保留首次出现顺序。
func unionStrings(a, b []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(a)+len(b))
	for _, list := range [][]string{a, b} {
		for _, item := range list {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			key := strings.ToLower(item)
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, item)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
