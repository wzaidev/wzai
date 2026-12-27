// 本文件定义电脑沙盒的可插拔执行器（Executor）抽象：
//
//   - Service 的本地模式默认使用 LocalExecutor，行为与重构前完全一致；
//   - SSH 远程目标由 SSHExecutor 实现同一接口（见 ssh_executor.go）；
//   - 工具层（tools.go / search.go）只做参数解析与可用性检查，具体能力交给 Executor。
//
// 这样后续控制面把 sandbox_targets 映射成 SSHExecutor 后，可以通过
// Service.SetExecutor / NewSSHService 直接复用现有工具与状态持久化。
package computer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// ErrPathEscape 表示路径解析后落在工作目录之外。
var ErrPathEscape = errors.New("路径越界：只能访问沙盒工作目录内的文件")

// FileReadRequest 是 read_file 能力的结构化参数。
type FileReadRequest struct {
	Path   string
	Offset int
	Limit  int
}

// FileWriteRequest 是 write_file 能力的结构化参数。
type FileWriteRequest struct {
	Path    string
	Content string
	Append  bool
}

// DirListRequest 是 list_dir 能力的结构化参数。
type DirListRequest struct {
	Path  string
	Limit int
}

// SearchRequest 是 search_files 能力的结构化参数（参数语义与工具 schema 一致）。
type SearchRequest struct {
	Pattern     string
	Target      string
	OutputMode  string
	Order       string
	Path        string
	FileGlob    string
	Limit       int
	Offset      int
	Context     int
	ContentExpr *regexp.Regexp
}

// StatResult 是 Stat 能力的返回结果（路径本身的信息，不跟随最终符号链接）。
type StatResult struct {
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	IsDir   bool   `json:"is_dir"`
	IsLink  bool   `json:"is_link"`
	Mode    string `json:"mode"`
	ModTime int64  `json:"mod_time"`
}

// Executor 是沙盒执行后端：本地或远程（SSH）实现同一组能力。
//
// 实现必须保证：
//   - 所有文件/目录路径限制在各自的工作目录内；
//   - RunCommand 遵守 ctx 的取消/超时（返回已捕获的部分结果与错误）；
//   - Close 释放底层资源，可重复调用；
//   - 错误信息不得包含凭据（私钥、密码、passphrase）。
type Executor interface {
	// Kind 返回执行器类型标识（"local" / "ssh"）。
	Kind() string
	// RunCommand 在工作目录内执行命令；timeout<=0 时使用执行器默认超时。
	RunCommand(ctx context.Context, command string, timeout time.Duration) (*Result, error)
	// ReadFile 读取文件（按 offset/limit 行区间返回，结构与 read_file 工具一致）。
	ReadFile(ctx context.Context, req FileReadRequest) (map[string]any, error)
	// WriteFile 写入文件（可追加，返回结构与 write_file 工具一致）。
	WriteFile(ctx context.Context, req FileWriteRequest) (map[string]any, error)
	// ListDir 单层列目录（结构与 list_dir 工具一致）。
	ListDir(ctx context.Context, req DirListRequest) (map[string]any, error)
	// SearchFiles 按文件名或内容搜索（结构与 search_files 工具一致）。
	SearchFiles(ctx context.Context, req SearchRequest) (map[string]any, error)
	// Stat 返回路径本身的元数据（lstat 语义；路径必须位于工作目录内）。
	Stat(ctx context.Context, path string) (*StatResult, error)
	// Ping 检查执行器后端是否可用。
	Ping(ctx context.Context) error
	// Close 释放底层资源。
	Close() error
}

// LocalExecutor 是本地沙盒执行器：直接复用 Service 现有的本地实现。
type LocalExecutor struct {
	svc *Service
}

// NewLocalExecutor 基于本地 Service 创建工作目录内的执行器。
func NewLocalExecutor(svc *Service) *LocalExecutor {
	return &LocalExecutor{svc: svc}
}

// Kind 返回 "local"。
func (e *LocalExecutor) Kind() string { return "local" }

// RunCommand 校验命令后调用本地执行内核（与重构前 Service.RunCommand 语义一致）。
func (e *LocalExecutor) RunCommand(ctx context.Context, command string, timeout time.Duration) (*Result, error) {
	e.svc.mu.Lock()
	allowlist := append([]string(nil), e.svc.Allowlist...)
	e.svc.mu.Unlock()
	if err := ValidateCommand(command, DefaultDenylist, allowlist); err != nil {
		return nil, err
	}
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	return e.svc.execute(ctx, command, timeout)
}

// normalizeReadRange 把读区间参数收敛到与 read_file 工具一致的默认值与上限。
func normalizeReadRange(offset, limit int) (int, int) {
	if offset < 1 {
		offset = 1
	}
	if limit < 1 {
		limit = readDefaultLimit
	}
	if limit > readMaxLimit {
		limit = readMaxLimit
	}
	return offset, limit
}

// ReadFile 读取工作目录内的文本文件（分页、行截断、字符预算、重复读去重均与本地工具一致）。
func (e *LocalExecutor) ReadFile(ctx context.Context, req FileReadRequest) (map[string]any, error) {
	pathArg := req.Path
	offset, limit := normalizeReadRange(req.Offset, req.Limit)
	full, err := e.svc.resolveInWorkspace(pathArg)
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
	decision, hits := e.svc.reads.decide(full, readRegion{offset: offset, limit: limit}, version)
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
		complete = e.svc.reads.noteCoverage(full, version, start+1, coveredEnd, totalLines, truncatedLineCount > 0)
	}
	if complete && truncatedLineCount == 0 {
		// 登记基线：读过的文件允许后续写入（内容没变的话）。
		// 判定按内容指纹，不看“读没读过”的时间戳 —— 读完之后文件被别人改了，
		// 写入时仍要能发现（见 baseline.go）。
		// ⚠️ 有超长行被截断 ⇒ 整篇并不完整 ⇒ **不给整篇覆盖背书** ✓✓
		// （Hermes 同款：带 truncated_lines 的页面不记 full_write_baseline ✓ ✓）。
		e.svc.baselines.put(full, version)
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
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, fmt.Errorf("读取文件被取消: %w", ctxErr)
	}
	return result, nil
}

// WriteFile 写入工作目录内的文件（先读再写基线、受保护路径、格式 lint 等本地规则保持不变）。
func (e *LocalExecutor) WriteFile(ctx context.Context, req FileWriteRequest) (map[string]any, error) {
	pathArg := req.Path
	content := req.Content
	// 单文件上限与 read_file 保持一致，避免写入无限膨胀的文件。
	if len(content) > maxToolFileBytes {
		return nil, fmt.Errorf("写入内容超过 %d 字节上限", maxToolFileBytes)
	}
	full, err := e.svc.resolveInWorkspace(pathArg)
	if err != nil {
		return nil, err
	}
	appendMode := req.Append
	// 先解析目标 ✓✓：链接 ⇒ 跟随（写穿 ✓）；最终目标必须是**普通文件** ✓✓
	// （FIFO/设备上打开会**永久阻塞** ✗✗ ⇒ 必须在这一步就拒 ✓）。
	// ⚠️ 这一步必须在任何文件访问之前 ✓ —— 后面的二进制探测会读文件头 ✓。
	target, targetInfo, err := resolveRegularTarget(full, true)
	if err != nil {
		return nil, fmt.Errorf("写入文件失败: %w", err)
	}
	// 受保护路径检查（凭据 / 系统关键文件）——
	// 与下面的「先读再写」是**两条独立的规则**，拒绝理由互不覆盖。
	if err := e.svc.checkProtectedPath(full); err != nil {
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
		if err := e.svc.checkWriteBaseline(full, info); err != nil {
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
	e.svc.registerBaseline(full)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, fmt.Errorf("写入文件被取消: %w", ctxErr)
	}
	return map[string]any{"path": pathArg, "size": written}, nil
}

// ListDir 单层列出工作目录内的条目（跳过原子写临时文件，符号链接只标记不跟随）。
func (e *LocalExecutor) ListDir(ctx context.Context, req DirListRequest) (map[string]any, error) {
	pathArg := req.Path
	limit := req.Limit
	if limit > listMaxLimit {
		limit = listMaxLimit
	}
	if limit < 1 {
		limit = 1
	}
	full, err := e.svc.resolveInWorkspace(pathArg)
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
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, fmt.Errorf("读取目录被取消: %w", ctxErr)
	}
	return result, nil
}

// SearchFiles 在工作目录内按文件名或内容搜索（与本地 search_files 工具完全同款）。
func (e *LocalExecutor) SearchFiles(ctx context.Context, req SearchRequest) (map[string]any, error) {
	// 越界检查：搜索根必须落在工作目录内 ✓。
	root, err := e.svc.resolveInWorkspace(req.Path)
	if err != nil {
		return nil, err
	}
	root, err = e.svc.resolveSearchRoot(root)
	if err != nil {
		return nil, err
	}

	// 编译匹配器 ✓。
	var contentRe *regexp.Regexp
	if req.Target == "content" {
		contentRe, err = regexp.Compile(req.Pattern)
		if err != nil {
			return nil, fmt.Errorf("正则表达式无效: %w", err)
		}
	} else {
		if _, matchErr := filepath.Match(req.Pattern, "probe"); matchErr != nil {
			return nil, fmt.Errorf("文件名匹配式无效: %w", matchErr)
		}
	}
	if req.FileGlob != "" {
		if _, matchErr := filepath.Match(req.FileGlob, "probe"); matchErr != nil {
			return nil, fmt.Errorf("file_glob 无效: %w", matchErr)
		}
	}

	return e.svc.runSearch(root, req.Pattern, req.Target, req.OutputMode, req.Order, req.FileGlob, contentRe, req.Offset, req.Limit, req.Context), nil
}

// Stat 返回工作目录内路径本身的元数据（lstat，不跟随最终符号链接）。
func (e *LocalExecutor) Stat(ctx context.Context, path string) (*StatResult, error) {
	full, err := e.svc.resolveInWorkspace(path)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(full)
	if err != nil {
		return nil, err
	}
	return &StatResult{
		Path:    path,
		Size:    info.Size(),
		IsDir:   info.IsDir(),
		IsLink:  info.Mode()&os.ModeSymlink != 0,
		Mode:    info.Mode().String(),
		ModTime: info.ModTime().Unix(),
	}, nil
}

// Ping 检查本地工作目录是否可访问。
func (e *LocalExecutor) Ping(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := os.Stat(e.svc.workspace)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("沙盒工作目录不是目录")
	}
	return nil
}

// Close 本地执行器没有额外资源需要释放。
func (e *LocalExecutor) Close() error { return nil }
