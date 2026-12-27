// 本文件实现 search_files 工具（对应 Hermes tools/file_tools.py 的 SEARCH_FILES_SCHEMA
// 与 tools/file_operations_search.py 的 _search_files / _search_files_rg）。
//
// 两条硬约束比功能本身更重要 ✓：
//
//  1. **不跟随符号链接** ✓ —— 遍历用 filepath.WalkDir ✓（它基于 lstat ✓，
//     永远不会走进链接指向的目录 ✓）⇒ 目录里放一个指向外部的链接，
//     读不到工作目录外的任何内容 ✓✓。
//     唯一例外是**搜索根**：Hermes 的 find -H 会跟随“作为操作数传入”的根链接 ✓，
//     但只跟随根、不跟随遍历途中遇到的链接 ✓；我们照此办理 ✓ ——
//     跟随根之前先确认解析后仍在工作目录内 ✓✓。
//
//  2. **结果有界** ✓ —— 返回条数上限 ✓ + 遍历访问上限 ✓ + 明确标注“已截断” ✓
//     （十万个文件的目录不能把上下文撑爆 ✗）。
//
// 返回形状照 Hermes 的 SearchResult.to_dict ✓：total_count ✓ +
// matches/files/counts ✓ + truncated ✓ + total_count_is_lower_bound ✓ + limit_reason ✓。
package computer

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const (
	// searchDefaultLimit 是 search_files 的默认返回条数（与 Hermes 一致 ✓）。
	searchDefaultLimit = 50
	// searchMaxLimit 是返回条数的硬上限（超过就截断 ✓ —— 结果必须有界 ✓）。
	searchMaxLimit = 200
	// searchMaxVisited 是遍历访问的文件数上限（防止在大目录里跑太久 ✓）。
	searchMaxVisited = 20000
	// searchMaxMatchLine 是单行匹配结果的最大长度（Hermes 截 500 字符 ✓）。
	searchMaxMatchLine = 500
	// searchMaxContext 是命中行上下各带的上下文行数上限 ✓ ——
	// 没有上限的话一个命中能带出几百行 ⇒ 爆上下文 ✗ ⇒ 与 search 的总上限同一量级 ✓。
	searchMaxContext = 20
)

// searchFilesTool 在工作目录内按名字或内容搜索。
type searchFilesTool struct{ svc *Service }

func (t searchFilesTool) Name() string { return "search_files" }

func (t searchFilesTool) Description() string {
	return "在工作目录内搜索：target=files 按文件名 glob 匹配（如 *.py），target=content 按正则匹配文件内容。"
}

func (t searchFilesTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"pattern":     map[string]any{"type": "string"},
			"target":      map[string]any{"type": "string", "enum": []string{"content", "files"}},
			"path":        map[string]any{"type": "string"},
			"file_glob":   map[string]any{"type": "string"},
			"limit":       map[string]any{"type": "integer"},
			"offset":      map[string]any{"type": "integer"},
			"output_mode": map[string]any{"type": "string", "enum": []string{"content", "files_only", "count"}},
			"order":       map[string]any{"type": "string", "enum": []string{"discovery", "modified"}},
			"context":     map[string]any{"type": "integer"},
		},
		"required":             []string{"pattern"},
		"additionalProperties": false,
	}
}

func (t searchFilesTool) Execute(ctx context.Context, args map[string]any) (any, error) {
	if !t.svc.Available() {
		return nil, errors.New("沙盒未启用或已暂停")
	}
	pattern, err := stringArg(args, "pattern")
	if err != nil {
		return nil, err
	}
	target, err := enumArg(args, "target", "content", "content", "files")
	if err != nil {
		return nil, err
	}
	outputMode, err := enumArg(args, "output_mode", "content", "content", "files_only", "count")
	if err != nil {
		return nil, err
	}
	order, err := enumArg(args, "order", "discovery", "discovery", "modified")
	if err != nil {
		return nil, err
	}
	// context：命中行上下各带几行 ✓（Hermes 同款 ✓）——
	// 上限 searchMaxContext ✓ ⇒ 一个命中最多带 2*20+1 = 41 行 ✓，不会爆上下文 ✓。
	context, err := intArg(args, "context", 0)
	if err != nil || context < 0 {
		context = 0
	}
	if context > searchMaxContext {
		context = searchMaxContext
	}
	limit, err := intArg(args, "limit", searchDefaultLimit)
	if err != nil {
		return nil, err
	}
	if limit > searchMaxLimit {
		limit = searchMaxLimit
	}
	if limit < 1 {
		limit = 1
	}
	offset, err := intArg(args, "offset", 0)
	if err != nil {
		return nil, err
	}
	if offset < 0 {
		offset = 0
	}
	fileGlob := ""
	if raw, ok := args["file_glob"]; ok && raw != nil {
		value, ok := raw.(string)
		if !ok {
			return nil, errors.New("参数 file_glob 必须是字符串")
		}
		fileGlob = strings.TrimSpace(value)
	}
	pathArg := ""
	if raw, ok := args["path"]; ok && raw != nil {
		value, ok := raw.(string)
		if !ok {
			return nil, errors.New("参数 path 必须是字符串")
		}
		pathArg = value
	}

	// 越界检查：搜索根必须落在工作目录内 ✓。
	root, err := t.svc.resolveInWorkspace(pathArg)
	if err != nil {
		return nil, err
	}
	root, err = t.svc.resolveSearchRoot(root)
	if err != nil {
		return nil, err
	}

	// 编译匹配器 ✓。
	var contentRe *regexp.Regexp
	if target == "content" {
		contentRe, err = regexp.Compile(pattern)
		if err != nil {
			return nil, fmt.Errorf("正则表达式无效: %w", err)
		}
	} else {
		if _, matchErr := filepath.Match(pattern, "probe"); matchErr != nil {
			return nil, fmt.Errorf("文件名匹配式无效: %w", matchErr)
		}
	}
	if fileGlob != "" {
		if _, matchErr := filepath.Match(fileGlob, "probe"); matchErr != nil {
			return nil, fmt.Errorf("file_glob 无效: %w", matchErr)
		}
	}

	result := t.svc.runSearch(root, pattern, target, outputMode, order, fileGlob, contentRe, offset, limit, context)
	return result, nil
}

// enumArg 读取枚举型字符串参数。
func enumArg(args map[string]any, name, fallback string, allowed ...string) (string, error) {
	value := fallback
	if raw, ok := args[name]; ok && raw != nil {
		parsed, ok := raw.(string)
		if !ok {
			return "", fmt.Errorf("参数 %s 必须是字符串", name)
		}
		value = parsed
	}
	for _, item := range allowed {
		if value == item {
			return value, nil
		}
	}
	return "", fmt.Errorf("参数 %s 只能是 %s 之一", name, strings.Join(allowed, " / "))
}

// intArg 读取整数型参数（缺省用 fallback ✓）。
func intArg(args map[string]any, name string, fallback int) (int, error) {
	raw, ok := args[name]
	if !ok || raw == nil {
		return fallback, nil
	}
	value, err := numberArg(raw)
	if err != nil {
		return 0, fmt.Errorf("参数 %s 必须是数字", name)
	}
	return int(value), nil
}

// searchHit 是一个命中记录。
type searchHit struct {
	path    string
	line    int
	content string
	mtime   int64
	// isContext 标记这是**上下文行**（不是命中行本身 ✓）——
	// 模型据此区分“命中的那行”和“顺带带出来的附近行” ✓。
	isContext bool
}

// runSearch 执行搜索并按 Hermes 的形状组装结果。
func (s *Service) runSearch(root, pattern, target, outputMode, order, fileGlob string,
	contentRe *regexp.Regexp, offset, limit, context int) map[string]any {
	var hits []searchHit
	var files []searchHit
	counts := map[string]int{}
	visited := 0
	skipped := 0
	traversalCut := false

	_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			// 读不了的目录/文件：跳过并计数 ✓（Hermes 也会跳过不可读路径 ✓）。
			skipped++
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		// 原子写的临时文件不是工作区里的正常文件 ⇒ 跳过 ✓。
		if IsWriteTempName(entry.Name()) {
			return nil
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			return nil
		}
		// 只处理**普通文件** ✓ —— 符号链接、Windows 的目录联接（reparse point，
		// Go 报成 ModeIrregular 而不是 ModeSymlink ✓）、设备文件一律跳过 ✓。
		// 这比“只查 ModeSymlink”更严 ✓：否则 os.ReadFile 会**跟随**链接 ✓，
		// 把工作目录外的文件内容读进来 ✗✗。
		if !info.Mode().IsRegular() {
			return nil
		}
		visited++
		if visited > searchMaxVisited {
			traversalCut = true
			return filepath.SkipAll
		}
		relative, relErr := s.relativeWorkspacePath(path)
		if relErr != nil {
			return nil
		}
		if fileGlob != "" {
			matched, matchErr := filepath.Match(fileGlob, entry.Name())
			if matchErr != nil || !matched {
				return nil
			}
		}

		if target == "files" {
			files = append(files, searchHit{path: relative, mtime: info.ModTime().UnixNano()})
			return nil
		}

		// 内容搜索：跳过超大文件与二进制文件 ✓（rg 的默认行为 ✓）。
		if info.Size() > maxToolFileBytes {
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			skipped++
			return nil
		}
		if looksBinary(data) {
			return nil
		}
		fileLines := strings.Split(string(data), "\n")
		// 已经作为上下文发过的行不再重复发 ✓（相邻命中的上下文会重叠 ✓）。
		emitted := make(map[int]bool, len(fileLines))
		for index, line := range fileLines {
			if !contentRe.MatchString(line) {
				continue
			}
			counts[relative]++
			if outputMode == "count" {
				continue
			}
			hits = append(hits, searchHit{
				path:    relative,
				line:    index + 1,
				content: truncateForSearch(line, searchMaxMatchLine),
				mtime:   info.ModTime().UnixNano(),
			})
			// 上下文行 ✓（Hermes 的 context ✓）：命中行上下各带 context 行 ✓。
			if context <= 0 {
				continue
			}
			from := index - context
			if from < 0 {
				from = 0
			}
			to := index + context
			if to >= len(fileLines) {
				to = len(fileLines) - 1
			}
			for ctx := from; ctx <= to; ctx++ {
				if ctx == index || emitted[ctx] {
					continue
				}
				emitted[ctx] = true
				hits = append(hits, searchHit{
					path:      relative,
					line:      ctx + 1,
					content:   truncateForSearch(fileLines[ctx], searchMaxMatchLine),
					mtime:     info.ModTime().UnixNano(),
					isContext: true,
				})
			}
		}
		return nil
	})

	result := map[string]any{}
	limitReason := ""
	if traversalCut {
		limitReason = fmt.Sprintf("遍历访问超过 %d 个文件，已提前停止（结果可能不完整）", searchMaxVisited)
	}

	switch {
	case target == "files":
		if order == "modified" {
			sort.SliceStable(files, func(i, j int) bool { return files[i].mtime > files[j].mtime })
		}
		total := len(files)
		page := sliceSearchHits(files, offset, limit)
		names := make([]string, 0, len(page))
		for _, hit := range page {
			names = append(names, hit.path)
		}
		result["total_count"] = total
		if len(names) > 0 {
			result["files"] = names
		}
		if total > offset+limit {
			limitReason = "结果超过上限，已截断；可用 offset/limit 继续取后续结果。"
		}
	case outputMode == "count":
		total := 0
		for _, value := range counts {
			total += value
		}
		result["total_count"] = total
		if len(counts) > 0 {
			result["counts"] = counts
		}
		if total > offset+limit {
			limitReason = "结果超过上限，已截断；可用 offset/limit 继续取后续结果。"
		}
	default:
		total := len(hits)
		page := sliceSearchHits(hits, offset, limit)
		matches := make([]map[string]any, 0, len(page))
		for _, hit := range page {
			item := map[string]any{
				"path": hit.path, "line": hit.line, "content": hit.content,
			}
			if hit.isContext {
				item["is_context"] = true
			}
			matches = append(matches, item)
		}
		result["total_count"] = total
		if len(matches) > 0 {
			result["matches"] = matches
		}
		if total > offset+limit {
			limitReason = "结果超过上限，已截断；可用 offset/limit 继续取后续结果。"
		}
	}

	if limitReason != "" {
		result["truncated"] = true
		// total_count 只是**下界**：遍历可能被提前截断 ✓（Hermes 同款标注 ✓）。
		result["total_count_is_lower_bound"] = true
		result["limit_reason"] = limitReason
	}
	if skipped > 0 {
		result["warning"] = fmt.Sprintf("有 %d 个路径读不了，已跳过。", skipped)
	}
	return result
}

// sliceSearchHits 按 offset/limit 切页 ✓。
func sliceSearchHits(hits []searchHit, offset, limit int) []searchHit {
	if offset >= len(hits) {
		return nil
	}
	end := offset + limit
	if end > len(hits) {
		end = len(hits)
	}
	return hits[offset:end]
}

// truncateForSearch 截断过长的匹配行 ✓（Hermes 截 500 字符 ✓）。
func truncateForSearch(line string, max int) string {
	if len(line) <= max {
		return line
	}
	return line[:max] + "…"
}

// relativeWorkspacePath 返回相对工作目录的路径 ✓（结果里给模型可用的相对路径 ✓）。
func (s *Service) relativeWorkspacePath(path string) (string, error) {
	relative, err := filepath.Rel(s.workspace, path)
	if err != nil {
		return "", err
	}
	return filepath.ToSlash(relative), nil
}

// resolveSearchRoot 处理搜索根是符号链接的情况。
//
// Hermes 的 find -H 只跟随“作为操作数传入”的根链接 ✓，遍历途中遇到的链接一律不跟随 ✓；
// 我们照此办理 ✓ —— 但跟随之前要确认解析后仍然在工作目录内 ✓。
func (s *Service) resolveSearchRoot(full string) (string, error) {
	info, err := os.Lstat(full)
	if err != nil {
		return "", fmt.Errorf("搜索路径不存在: %w", err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return full, nil
	}
	resolved, err := filepath.EvalSymlinks(full)
	if err != nil {
		return "", fmt.Errorf("解析符号链接失败: %w", err)
	}
	relative, relErr := filepath.Rel(s.workspace, resolved)
	if relErr != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", errors.New("路径越界：符号链接指向沙盒工作目录之外")
	}
	return resolved, nil
}
