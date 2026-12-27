// 本文件对应 Python 版 src/computer/provider.py：
// 向 contracts.ToolRegistry 注册电脑沙盒工具（run_command / read_file / write_file / list_dir）。
package computer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/maibot/maibot/internal/contracts"
)

// RegisterTools 把沙盒工具登记到注册器，对应 ComputerToolProvider.list_tools + invoke 的注册流程。
func (s *Service) RegisterTools(reg contracts.ToolRegistry) error {
	if reg == nil {
		return errors.New("工具注册器不能为空")
	}
	tools := []contracts.Tool{
		runCommandTool{svc: s},
		readFileTool{svc: s},
		writeFileTool{svc: s},
		listDirTool{svc: s},
		searchFilesTool{svc: s},
	}
	for _, tool := range tools {
		if err := reg.Register(tool); err != nil {
			return fmt.Errorf("注册沙盒工具 %s 失败: %w", tool.Name(), err)
		}
	}
	return nil
}

// stringArg 读取字符串类型的工具参数，缺省或类型不符时返回明确错误。
func stringArg(args map[string]any, name string) (string, error) {
	raw, ok := args[name]
	if !ok || raw == nil {
		return "", fmt.Errorf("缺少 %s 参数", name)
	}
	value, ok := raw.(string)
	if !ok {
		return "", fmt.Errorf("参数 %s 必须是字符串", name)
	}
	return value, nil
}

// numberArg 读取数值类型的工具参数（兼容 JSON 解码后的多种数值类型）。
func numberArg(raw any) (float64, error) {
	switch value := raw.(type) {
	case float64:
		return value, nil
	case float32:
		return float64(value), nil
	case int:
		return float64(value), nil
	case int32:
		return float64(value), nil
	case int64:
		return float64(value), nil
	case json.Number:
		parsed, err := value.Float64()
		if err != nil {
			return 0, fmt.Errorf("参数必须是数字: %w", err)
		}
		return parsed, nil
	default:
		return 0, errors.New("参数必须是数字")
	}
}

// runCommandTool 执行沙盒命令。
type runCommandTool struct{ svc *Service }

func (t runCommandTool) Name() string { return "run_command" }

func (t runCommandTool) Description() string {
	return "在沙盒工作目录内执行命令，返回 stdout/stderr/exit_code；破坏性命令会被拒绝。"
}

func (t runCommandTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"command":         map[string]any{"type": "string"},
			"timeout_seconds": map[string]any{"type": "number", "minimum": 0},
		},
		"required":             []string{"command"},
		"additionalProperties": false,
	}
}

func (t runCommandTool) Execute(ctx context.Context, args map[string]any) (any, error) {
	if !t.svc.Available() {
		return nil, errors.New("沙盒未启用或已暂停")
	}
	command, err := stringArg(args, "command")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(command) == "" {
		return nil, errors.New("缺少 command 参数")
	}
	if raw, ok := args["timeout_seconds"]; ok && raw != nil {
		seconds, err := numberArg(raw)
		if err != nil {
			return nil, fmt.Errorf("参数 timeout_seconds 必须是数字: %w", err)
		}
		if seconds > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, time.Duration(seconds*float64(time.Second)))
			defer cancel()
		}
	}
	return t.svc.RunCommand(ctx, command)
}

// readFileTool 读取工作目录内的文本文件。
type readFileTool struct{ svc *Service }

func (t readFileTool) Name() string { return "read_file" }

func (t readFileTool) Description() string {
	return "读取沙盒工作目录内的文件内容（上限 1 MiB）。"
}

func (t readFileTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":   map[string]any{"type": "string"},
			"offset": map[string]any{"type": "integer"},
			"limit":  map[string]any{"type": "integer"},
		},
		"required":             []string{"path"},
		"additionalProperties": false,
	}
}

func (t readFileTool) Execute(ctx context.Context, args map[string]any) (any, error) {
	if !t.svc.Available() {
		return nil, errors.New("沙盒未启用或已暂停")
	}
	pathArg, err := stringArg(args, "path")
	if err != nil {
		return nil, err
	}
	// offset/limit：行号 1 基 ✓（Hermes 的 READ_FILE_SCHEMA 同款 ✓ ✓）。
	offset, err := intArg(args, "offset", 1)
	if err != nil || offset < 1 {
		offset = 1
	}
	limit, err := intArg(args, "limit", readDefaultLimit)
	if err != nil || limit < 1 {
		limit = readDefaultLimit
	}
	if limit > readMaxLimit {
		limit = readMaxLimit
	}
	full, err := t.svc.resolveInWorkspace(pathArg)
	if err != nil {
		return nil, err
	}
	// 目标必须是**普通文件** ✓✓ —— FIFO/设备上 os.ReadFile 会**永久阻塞** ✗✗
	// （工具不返回 ⇒ 代理卡住 ✓ ✗）。链接 ⇒ 跟随它读它的目标 ✓✓（读穿语义 ✓）。
	target, info, err := resolveRegularTarget(full, false)
	if err != nil {
		return nil, fmt.Errorf("读取文件失败: %w", err)
	}
	if info.Size() > maxToolFileBytes {
		return nil, fmt.Errorf("文件超过 %d 字节上限", maxToolFileBytes)
	}
	data, err := os.ReadFile(target)
	if err != nil {
		return nil, fmt.Errorf("读取文件失败: %w", err)
	}
	// **读前读后各取一次版本** ✓✓（Hermes 的 stable 判据 ✓
	// tools/file_operations.py:550-583 ✓ —— 读前后的 stat 元组一致才算稳定 ✓）。
	// ⚠️ 这里只**多取一次 stat** ✓（不是把内容读两遍 ✗ ⇒ 没有多一次内容 IO ✓✓）。
	// 不稳定 ⇒ 这次读到的内容**可能不完整**（撕裂）✓ ⇒ 只**告警** ✓✓，
	// 判定口径不变 ✓：**指纹不匹配 ⇒ 下次给全文** ✓（隐式保守 ✓✓）。
	unstable := false
	if after, statErr := os.Stat(target); statErr != nil {
		unstable = true
	} else if !sameFileVersion(info, after) {
		unstable = true
	}
	version := baselineOf(data, info)
	// 重复读取去重：文件没变时只回摘要（不含正文）⇒ 省上下文（Hermes 同款）。
	// 键是「路径 + 区间」✓ ⇒ 同一文件的**不同区间各自独立** ✓✓。
	decision, hits := t.svc.reads.decide(full, readRegion{offset: offset, limit: limit}, version)
	switch decision {
	case dedupServeSummary:
		return readUnchangedSummary(pathArg), nil
	case dedupBlock:
		return nil, readRepeatedBlockedError(pathArg, hits+1)
	}

	// 按区间切行 ✓。
	lines := strings.Split(string(data), "\n")
	totalLines := len(lines)
	start := offset - 1
	if start > totalLines {
		start = totalLines
	}
	end := start + limit
	if end > totalLines {
		end = totalLines
	}
	selected := lines[start:end]
	// 单行上限 ✓（Hermes 的 DEFAULT_MAX_LINE_LENGTH=2000 ✓ 同款 ✓）：
	// 超长的行**整行截断**，尾部加标记 ✓（标记在行尾 ✓ —— 行首更值钱 ✓）。
	// 这一层在整文件字符预算**之前** ✓：先把每行压到 2000 ✓，再由预算决定留多少行 ✓✓。
	truncatedLineCount := 0
	for index, line := range selected {
		if len(line) <= readMaxLineLength {
			continue
		}
		selected[index] = line[:readMaxLineLength] + lineTruncatedMarker
		truncatedLineCount++
	}
	content := strings.Join(selected, "\n")

	// 字符预算（Hermes 的 _DEFAULT_MAX_READ_CHARS=100000 ✓）：
	// 裁到预算内的**最后一行完整行** ✓（不在行中间截断 ✓ —— Hermes 同款 ✓）。
	trimmed, linesKept, truncatedByChars := trimToCharBudget(content, readMaxChars)
	content = trimmed
	nextOffset := 0
	if truncatedByChars {
		nextOffset = start + linesKept + 1
	}

	// 覆盖记账（Hermes 的 read_coverage ✓）：分段读过的区间合并 ✓，
	// 整篇都读过了才允许“整篇覆盖”（登记写入基线 ✓）✓。
	coveredEnd := end
	if truncatedByChars {
		coveredEnd = nextOffset - 1
	}
	complete := false
	if !unstable {
		// 不稳定的那次读**不算覆盖** ✓（内容可能是撕裂的 ✓ ⇒ 不能为“整篇读过”背书 ✓✓）。
		complete = t.svc.reads.noteCoverage(full, version, start+1, coveredEnd, totalLines, truncatedLineCount > 0)
	}
	if complete && truncatedLineCount == 0 {
		// 登记基线：读过的文件允许后续写入（内容没变的话）。
		// 判定按内容指纹，不看“读没读过”的时间戳 —— 读完之后文件被别人改了，
		// 写入时仍要能发现（见 baseline.go）。
		// ⚠️ 有超长行被截断 ⇒ 整篇并不完整 ⇒ **不给整篇覆盖背书** ✓✓
		// （Hermes 同款：带 truncated_lines 的页面不记 full_write_baseline ✓ ✓）。
		t.svc.baselines.put(full, version)
	}

	result := map[string]any{
		"path":        pathArg,
		"offset":      offset,
		"limit":       limit,
		"total_lines": totalLines,
		"size":        len(content),
		"content":     content,
	}
	if end < totalLines || truncatedByChars {
		result["truncated"] = true
	}
	if truncatedLineCount > 0 {
		// Hermes 同款标记 ✓（truncated_lines ✓ ✓）。
		result["truncated_lines"] = true
		result["line_hint"] = fmt.Sprintf(
			"有 %d 行超过 %d 字符，已整行截断（行尾带 %s 标记）；这些行没有完整读到，不能原样写回。",
			truncatedLineCount, readMaxLineLength, lineTruncatedMarker)
	}
	if unstable {
		// 只**告警** ✓✓：判定口径不变 ✓（指纹不匹配 ⇒ 下次给全文 ✓✓）。
		// 文案要说清「下次会重读」✓ ⇒ 模型才知道该不该信这次的结果 ✓✓。
		result["warning"] = "文件在读取过程中被修改过，这次读到的内容可能不完整；" +
			"下次 read_file 会重新读一遍。"
	}
	if nextOffset > 0 {
		result["next_offset"] = nextOffset
		result["truncated_by"] = "bytes"
		result["hint"] = fmt.Sprintf(
			"读取在 %d 字符的预算处截断（保留了 %d 行，显示第 %d-%d 行，共 %d 行）。"+
				"用 offset=%d 继续读。", readMaxChars, linesKept, offset, nextOffset-1, totalLines, nextOffset)
	}
	return result, nil
}

// trimToCharBudget 把内容裁到字符预算内的**最后一行完整行** ✓
// （对应 Hermes 的 _truncate_to_char_budget ✓ ✓）—— 不在行中间截断 ✓。
//
// 返回 (裁后的内容, 保留的行数, 是否截断) ✓。
func trimToCharBudget(content string, maxChars int) (string, int, bool) {
	if len(content) <= maxChars {
		return content, strings.Count(content, "\n") + 1, false
	}
	lines := strings.Split(content, "\n")
	kept := make([]string, 0, len(lines))
	running := 0
	for _, line := range lines {
		addition := len(line)
		if len(kept) > 0 {
			addition++ // 重新拼接的 "\n"
		}
		if running+addition > maxChars {
			break
		}
		kept = append(kept, line)
		running += addition
	}
	if len(kept) == 0 {
		// 连第一行都放不下 ⇒ 截在行中间，但保证结果不为空 ✓（Hermes 同款 ✓）。
		kept = append(kept, strings.ToValidUTF8(lines[0][:maxChars], ""))
	}
	return strings.Join(kept, "\n"), len(kept), true
}

// writeFileTool 写入工作目录内的文件。
type writeFileTool struct{ svc *Service }

func (t writeFileTool) Name() string { return "write_file" }

func (t writeFileTool) Description() string {
	return "在沙盒工作目录内写入文件（可追加）。"
}

func (t writeFileTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":    map[string]any{"type": "string"},
			"content": map[string]any{"type": "string"},
			"append":  map[string]any{"type": "boolean"},
		},
		"required":             []string{"path", "content"},
		"additionalProperties": false,
	}
}

func (t writeFileTool) Execute(ctx context.Context, args map[string]any) (any, error) {
	if !t.svc.Available() {
		return nil, errors.New("沙盒未启用或已暂停")
	}
	pathArg, err := stringArg(args, "path")
	if err != nil {
		return nil, err
	}
	content, err := stringArg(args, "content")
	if err != nil {
		return nil, err
	}
	// 单文件上限与 read_file 保持一致，避免写入无限膨胀的文件。
	if len(content) > maxToolFileBytes {
		return nil, fmt.Errorf("写入内容超过 %d 字节上限", maxToolFileBytes)
	}
	full, err := t.svc.resolveInWorkspace(pathArg)
	if err != nil {
		return nil, err
	}
	appendMode, _ := args["append"].(bool)
	// 先解析目标 ✓✓：链接 ⇒ 跟随（写穿 ✓）；最终目标必须是**普通文件** ✓✓
	// （FIFO/设备上打开会**永久阻塞** ✗✗ ⇒ 必须在这一步就拒 ✓）。
	// ⚠️ 这一步必须在任何文件访问之前 ✓ —— 后面的二进制探测会读文件头 ✓。
	target, targetInfo, err := resolveRegularTarget(full, true)
	if err != nil {
		return nil, fmt.Errorf("写入文件失败: %w", err)
	}
	// 受保护路径检查（凭据 / 系统关键文件）——
	// 与下面的「先读再写」是**两条独立的规则**，拒绝理由互不覆盖。
	if err := t.svc.checkProtectedPath(full); err != nil {
		return nil, err
	}
	// 二进制目标：拒绝往里写文本（按扩展名 + 文件头判定）。
	if err := checkBinaryTarget(full); err != nil {
		return nil, err
	}
	// 格式 lint：结构化格式解析失败就不许写（把故障挡在写入这一刻）。
	if err := checkFormatSyntax(full, []byte(content), appendMode); err != nil {
		return nil, err
	}
	// 「先读再写」：目标已存在时，必须先 read_file 读过（或者本沙盒自己写过），
	// 且内容在读之后没有被别人改过，否则拒绝写入。
	// 新建文件（目标不存在）始终允许。
	if info, statErr := os.Stat(full); statErr == nil && !info.IsDir() {
		if err := t.svc.checkWriteBaseline(full, info); err != nil {
			return nil, err
		}
	}
	if appendMode {
		if info, statErr := os.Stat(full); statErr == nil && info.Size()+int64(len(content)) > maxToolFileBytes {
			return nil, fmt.Errorf("写入后文件将超过 %d 字节上限", maxToolFileBytes)
		}
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return nil, fmt.Errorf("创建目录失败: %w", err)
	}
	// 目标权限：已有文件**保持原权限** ✓（与原来的 O_TRUNC 行为一致 ✓ ✓）；
	// 新文件用 0644 ✓。
	mode := os.FileMode(0o644)
	if targetInfo != nil {
		mode = targetInfo.Mode().Perm()
	}
	payload := content
	if appendMode {
		// 追加 ⇒ 读旧内容 + 合并 ⇒ 一次性原子写回 ✓✓（不在旧文件上直接追加 ✓）。
		existing, readErr := os.ReadFile(target)
		if readErr != nil && !os.IsNotExist(readErr) {
			return nil, fmt.Errorf("读取待追加的文件失败: %w", readErr)
		}
		payload = string(existing) + content
	}
	// **原子写** ✓✓（Hermes 的 atomic_write ✓ tools/file_operations_native.py:53-90 ✓）：
	// 同目录临时文件 + O_EXCL + 随机名 + 先 chmod 成目标模式 + os.Rename 提交 ✓✓。
	// ⇒ 写到一半断电/被杀 ⇒ 目标文件**要么是旧的、要么是新的** ✓✓，不会是半截 ✗✗。
	// ⚠️ 传的是**解析后的真实路径** ✓ ⇒ 符号链接被保留 ✓✓（写穿语义 ✓）。
	if err := atomicWriteFile(target, []byte(payload), mode); err != nil {
		return nil, fmt.Errorf("写入文件失败: %w", err)
	}
	written := len(payload)
	// 写成功后登记新的基线：本沙盒自己写过的文件，后续允许继续写。
	t.svc.registerBaseline(full)
	return map[string]any{"path": pathArg, "size": written}, nil
}

// listDirTool 列出工作目录内容。
type listDirTool struct{ svc *Service }

const (
	// listDefaultLimit 是 list_dir 的默认返回条数。
	listDefaultLimit = 200
	// listMaxLimit 是 list_dir 的返回条数硬上限（结果必须有界 ✓）。
	listMaxLimit = 500
)

func (t listDirTool) Name() string { return "list_dir" }

func (t listDirTool) Description() string {
	return "列出沙盒工作目录内的文件与子目录（单层；符号链接只标出来，不跟随）。"
}

func (t listDirTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":  map[string]any{"type": "string"},
			"limit": map[string]any{"type": "integer"},
		},
		"additionalProperties": false,
	}
}

func (t listDirTool) Execute(ctx context.Context, args map[string]any) (any, error) {
	if !t.svc.Available() {
		return nil, errors.New("沙盒未启用或已暂停")
	}
	pathArg := ""
	if raw, ok := args["path"]; ok && raw != nil {
		value, ok := raw.(string)
		if !ok {
			return nil, errors.New("参数 path 必须是字符串")
		}
		pathArg = value
	}
	limit, err := intArg(args, "limit", listDefaultLimit)
	if err != nil {
		return nil, err
	}
	if limit > listMaxLimit {
		limit = listMaxLimit
	}
	if limit < 1 {
		limit = 1
	}
	full, err := t.svc.resolveInWorkspace(pathArg)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(full)
	if err != nil {
		return nil, fmt.Errorf("读取目录失败: %w", err)
	}
	// os.ReadDir 按名字排序 ✓；DirEntry 的信息来自 lstat ✓ ⇒ **不跟随符号链接** ✓。
	total := 0
	items := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		// 原子写的临时文件**不是工作区里的正常文件** ⇒ 不列出来 ✓。
		if IsWriteTempName(entry.Name()) {
			continue
		}
		total++
		if len(items) >= limit {
			continue
		}
		item := map[string]any{"name": entry.Name(), "is_dir": entry.IsDir()}
		info, infoErr := entry.Info()
		switch {
		case infoErr != nil:
			// 拿不到 stat 就只给名字 ✓。
		case !info.Mode().IsRegular():
			// 符号链接 / Windows 目录联接（Go 报成 ModeIrregular ✓）：
			// 只标出来，**不跟随** ⇒ 读不到链接目标的内容 ✓。
			item["is_link"] = true
		case !entry.IsDir():
			item["size"] = info.Size()
		}
		items = append(items, item)
	}
	result := map[string]any{
		"path":        pathArg,
		"total_count": total,
		"items":       items,
	}
	if total > len(items) {
		result["truncated"] = true
		result["limit_reason"] = fmt.Sprintf("目录里有 %d 个条目，只返回前 %d 个。", total, len(items))
	}
	return result, nil
}
