package agent

// 本文件对应 Python 版 src/agent/policy.py（MaiBot v1.5.0）：
// ACP 工具权限审批策略引擎 —— 三档纯客户端策略（approval_required /
// auto_accept_edits / full_access）、工作区路径 containment 校验、
// 工具调用证据检测与 ACP options 匹配。
//
// 与 Python 版使用 Dict[str, Any] 动态解析 ACP 参数一致，这里接收 JSON
// 解码后的 map[string]any / []any 结构，保持字段名与判定顺序完全一致。

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"

	"github.com/maibot/maibot/internal/common/logger"
)

// PermissionPolicyMode 是三档纯客户端权限策略。
type PermissionPolicyMode string

const (
	// PermissionPolicyApprovalRequired 表示所有非只读操作都需要人工审批（默认）。
	PermissionPolicyApprovalRequired PermissionPolicyMode = "approval_required"
	// PermissionPolicyAutoAcceptEdits 表示自动接受工作区内的编辑（执行/越界仍需审批）。
	PermissionPolicyAutoAcceptEdits PermissionPolicyMode = "auto_accept_edits"
	// PermissionPolicyFullAccess 表示完全访问（等价旧 always_allow/allow）。
	PermissionPolicyFullAccess PermissionPolicyMode = "full_access"
)

// PermissionDisposition 是策略引擎给出的处置结果。
type PermissionDisposition string

const (
	// PermissionAllow 表示直接放行。
	PermissionAllow PermissionDisposition = "allow"
	// PermissionAsk 表示需要审批。
	PermissionAsk PermissionDisposition = "ask"
	// PermissionDeny 表示拒绝（保留给策略/调用方使用）。
	PermissionDeny PermissionDisposition = "deny"
)

// PermissionDecision 是审批决策意图。
type PermissionDecision string

const (
	PermissionAllowOnce    PermissionDecision = "allow_once"
	PermissionAllowAlways  PermissionDecision = "allow_always"
	PermissionRejectOnce   PermissionDecision = "reject_once"
	PermissionRejectAlways PermissionDecision = "reject_always"
)

var (
	permissionPolicyAliases = map[string]PermissionPolicyMode{
		"approval_required": PermissionPolicyApprovalRequired,
		"approval-required": PermissionPolicyApprovalRequired,
		"ask":               PermissionPolicyApprovalRequired,
		"auto_accept_edits": PermissionPolicyAutoAcceptEdits,
		"auto-accept-edits": PermissionPolicyAutoAcceptEdits,
		"auto":              PermissionPolicyAutoAcceptEdits,
		"full_access":       PermissionPolicyFullAccess,
		"full-access":       PermissionPolicyFullAccess,
		"always_allow":      PermissionPolicyFullAccess,
		"allow":             PermissionPolicyFullAccess,
	}
	warnedDeprecatedAutoMu sync.Mutex
	warnedDeprecatedAuto   bool

	readToolKinds     = map[string]struct{}{"read": {}, "search": {}, "think": {}}
	mutationToolKinds = map[string]struct{}{"edit": {}, "delete": {}, "move": {}}

	primaryPathKeys  = []string{"path", "filePath", "file_path"}
	standardPathKeys = []string{
		"path", "filePath", "file_path",
		"old_path", "oldPath", "new_path", "newPath",
		"source_path", "sourcePath", "destination", "destination_path", "destinationPath",
		"dest", "target_path", "targetPath",
	}
	extraMutationPathKeys = []string{"source", "src", "from", "to", "target"}
	pathListKeys          = []string{"paths", "file_paths", "filePaths", "files"}
	nestedEditKeys        = []string{"edits", "writes", "changes"}
	unparsedPatchKeys     = map[string]struct{}{"patch": {}, "diff": {}}
	execRawInputKeys      = map[string]struct{}{"command": {}, "cmd": {}, "script": {}, "shell": {}, "exec": {}}
	writeOrExecRawInput   = func() map[string]struct{} {
		out := map[string]struct{}{}
		for k := range execRawInputKeys {
			out[k] = struct{}{}
		}
		for k := range unparsedPatchKeys {
			out[k] = struct{}{}
		}
		for _, k := range nestedEditKeys {
			out[k] = struct{}{}
		}
		primary := map[string]struct{}{}
		for _, k := range primaryPathKeys {
			primary[k] = struct{}{}
		}
		for _, k := range standardPathKeys {
			if _, ok := primary[k]; !ok {
				out[k] = struct{}{}
			}
		}
		for _, k := range []string{
			"oldText", "newText", "old_text", "new_text",
			"old_string", "new_string", "oldString", "newString",
			"old_str", "new_str", "oldStr", "newStr",
			"content", "contents", "text", "overwrite", "append", "create", "operation",
		} {
			out[k] = struct{}{}
		}
		return out
	}()
	urlSchemeRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*:`)
)

// maxChangedPaths 是允许收集的变更路径上限；超过则按 unknown（fail closed）处理。
const maxChangedPaths = 256

// ChangedPaths 表示工具调用涉及的路径集合；Unknown=true 对应 Python 的 "unknown"。
type ChangedPaths struct {
	Unknown bool
	Paths   []string
}

// UnknownChangedPaths 返回不可校验的路径集合（fail closed）。
func UnknownChangedPaths() ChangedPaths { return ChangedPaths{Unknown: true} }

// KnownChangedPaths 返回已知路径集合的副本。
func KnownChangedPaths(paths ...string) ChangedPaths {
	return ChangedPaths{Paths: append([]string(nil), paths...)}
}

// IsUnknown 报告路径是否不可校验。
func (c ChangedPaths) IsUnknown() bool { return c.Unknown }

// Empty 报告是否既非 unknown 也没有路径。
func (c ChangedPaths) Empty() bool { return !c.Unknown && len(c.Paths) == 0 }

// NormalizePermissionPolicy 将兼容旧别名与连字符写法归一化为三档纯客户端权限模式。
//
// 非法值 / 非字符串原样返回（交由调用方或配置校验报错）。旧别名 "auto"
// 首次命中时打一条 deprecated 告警（与 Python 版一致，禁止静默升级到 full_access）。
func NormalizePermissionPolicy(value any) any {
	s, ok := value.(string)
	if !ok {
		return value
	}
	cleaned := strings.ToLower(strings.TrimSpace(s))
	mode, ok := permissionPolicyAliases[cleaned]
	if !ok {
		return value
	}
	if cleaned == "auto" {
		warnedDeprecatedAutoMu.Lock()
		first := !warnedDeprecatedAuto
		warnedDeprecatedAuto = true
		warnedDeprecatedAutoMu.Unlock()
		if first {
			logger.Get("agent.policy").Warnf("acp_permission_policy='auto' 已废弃并收敛为纯客户端 'auto_accept_edits'；" +
				"如需切换外部 Agent 原生模式，请在 WebUI 会话控制栏手动操作。")
		}
	}
	return mode
}

// normalizePermissionPolicyString 是字符串输入的便捷归一化；非法值原样返回。
func normalizePermissionPolicyString(value string) string {
	if v, ok := NormalizePermissionPolicy(value).(PermissionPolicyMode); ok {
		return string(v)
	}
	return value
}

// IsValidPermissionPolicy 报告归一化后的值是否是三档合法策略之一。
func IsValidPermissionPolicy(value string) bool {
	_, ok := NormalizePermissionPolicy(value).(PermissionPolicyMode)
	return ok
}

func checkablePath(value any) (string, bool) {
	s, ok := value.(string)
	if !ok || strings.TrimSpace(s) == "" || strings.ContainsRune(s, 0) {
		return "", false
	}
	if filepath.IsAbs(s) {
		return s, true
	}
	if strings.HasPrefix(s, "~") || urlSchemeRE.MatchString(s) ||
		(os.PathSeparator == '/' && strings.Contains(s, `\`)) {
		return "", false
	}
	return s, true
}

func asStringAnyMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func asAnySlice(v any) ([]any, bool) {
	switch s := v.(type) {
	case []any:
		return s, true
	case []map[string]any:
		out := make([]any, len(s))
		for i := range s {
			out[i] = s[i]
		}
		return out, true
	case []string:
		out := make([]any, len(s))
		for i := range s {
			out[i] = s[i]
		}
		return out, true
	default:
		return nil, false
	}
}

func hasNonNilKey(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	v, ok := m[key]
	return ok && v != nil
}

func hasAnyNonNilKey(m map[string]any, keys map[string]struct{}) bool {
	if m == nil {
		return false
	}
	for k := range keys {
		if hasNonNilKey(m, k) {
			return true
		}
	}
	return false
}

// ExtractChangedPaths 提取工具调用涉及的标准文件路径；
// 遇到未解析 patch/diff 或不可校验路径时返回 Unknown（对应 Python 的 "unknown"）。
func ExtractChangedPaths(toolCall map[string]any) ChangedPaths {
	var paths []string
	seen := map[string]struct{}{}
	complete := true

	requirePath := func(candidate any) bool {
		checked, ok := checkablePath(candidate)
		if !ok {
			complete = false
			return false
		}
		if _, exists := seen[checked]; !exists {
			seen[checked] = struct{}{}
			paths = append(paths, checked)
		}
		return true
	}

	var extractList func(items any, requireItemPath, allowTextOnly, includeExtra bool, depth int)
	var extractMapping func(obj map[string]any, includeExtra, allowStrExtra bool, depth int) (bool, bool)

	extractList = func(items any, requireItemPath, allowTextOnly, includeExtra bool, depth int) {
		list, ok := asAnySlice(items)
		if !ok || len(list) == 0 {
			complete = false
			return
		}
		for _, item := range list {
			if requireItemPath {
				if s, isStr := item.(string); isStr {
					requirePath(s)
					continue
				}
			}
			if m, isMap := item.(map[string]any); isMap && len(m) > 0 {
				itemMove := includeExtra || m["operation"] == "move"
				hasAny, _ := extractMapping(m, itemMove, true, depth)
				if !hasAny && (requireItemPath || !allowTextOnly) {
					complete = false
				}
				continue
			}
			complete = false
		}
	}

	extractMapping = func(obj map[string]any, includeExtra, allowStrExtra bool, depth int) (bool, bool) {
		if hasAnyNonNilKey(obj, unparsedPatchKeys) {
			complete = false
		}
		hasAny := false
		hasPrimary := false
		for _, key := range standardPathKeys {
			val := obj[key]
			if val == nil {
				continue
			}
			if requirePath(val) {
				hasAny = true
				for _, pk := range primaryPathKeys {
					if key == pk {
						hasPrimary = true
						break
					}
				}
			}
		}
		for _, key := range extraMutationPathKeys {
			val := obj[key]
			if val == nil {
				continue
			}
			_, isStr := val.(string)
			if includeExtra || (allowStrExtra && isStr) {
				if requirePath(val) {
					hasAny = true
				}
			}
		}
		if depth < 2 {
			for _, listKey := range pathListKeys {
				if hasNonNilKey(obj, listKey) {
					extractList(obj[listKey], true, false, includeExtra, depth+1)
				}
			}
			for _, nestedKey := range nestedEditKeys {
				if hasNonNilKey(obj, nestedKey) {
					extractList(obj[nestedKey], false, hasPrimary, includeExtra, depth+1)
				}
			}
		}
		return hasAny, hasPrimary
	}

	if locations, exists := toolCall["locations"]; exists && locations != nil {
		if list, ok := asAnySlice(locations); ok {
			for _, loc := range list {
				if m, isMap := loc.(map[string]any); isMap {
					requirePath(m["path"])
				} else {
					complete = false
				}
			}
		} else {
			complete = false
		}
	}

	if content, exists := toolCall["content"]; exists && content != nil {
		if list, ok := asAnySlice(content); ok {
			for _, entry := range list {
				m, isMap := entry.(map[string]any)
				if !isMap {
					complete = false
					continue
				}
				entryType, _ := m["type"].(string)
				if entryType == "content" || entryType == "terminal" {
					continue
				}
				if entryType != "diff" {
					complete = false
					continue
				}
				changes, hasChanges := m["changes"]
				if !hasChanges || changes == nil {
					requirePath(m["path"])
					continue
				}
				changeList, ok := asAnySlice(changes)
				if !ok {
					complete = false
					continue
				}
				if m["path"] != nil {
					requirePath(m["path"])
				}
				for _, change := range changeList {
					cm, isMap := change.(map[string]any)
					if !isMap {
						complete = false
						continue
					}
					op, _ := cm["operation"].(string)
					switch op {
					case "move":
						requirePath(cm["oldPath"])
						requirePath(cm["path"])
					case "add", "delete", "modify", "copy":
						requirePath(cm["path"])
					default:
						complete = false
					}
				}
			}
		} else {
			complete = false
		}
	}

	rawInput := toolCall["rawInput"]
	rawKind := strings.ToLower(strings.TrimSpace(asString(toolCall["kind"])))
	_, rawKindMutationOrRead := mutationToolKinds[rawKind]
	isMutationOrUnknown := rawKind == "" || rawKindMutationOrRead
	if rawInput != nil {
		if m, ok := rawInput.(map[string]any); ok {
			includeExtra := rawKind == "move" || rawKind == "delete" || m["operation"] == "move"
			extractMapping(m, includeExtra, isMutationOrUnknown, 0)
		} else if isMutationOrUnknown {
			complete = false
		}
	}

	if !complete || len(paths) > maxChangedPaths {
		return UnknownChangedPaths()
	}
	return ChangedPaths{Paths: paths}
}

// asString 安全提取字符串；非字符串返回空串。
func asString(v any) string {
	s, _ := v.(string)
	return s
}

// MergeChangedPaths 合并多次工具更新收集到的路径集合；任一侧 Unknown 则保持 Unknown。
func MergeChangedPaths(left, right ChangedPaths) ChangedPaths {
	if left.Unknown || right.Unknown {
		return UnknownChangedPaths()
	}
	var merged []string
	seen := map[string]struct{}{}
	for _, group := range [][]string{left.Paths, right.Paths} {
		for _, item := range group {
			if _, exists := seen[item]; exists {
				continue
			}
			seen[item] = struct{}{}
			merged = append(merged, item)
			if len(merged) > maxChangedPaths {
				return UnknownChangedPaths()
			}
		}
	}
	return ChangedPaths{Paths: merged}
}

func resolvePermissionPath(rawPath string, cwd *string) (string, bool) {
	if strings.TrimSpace(rawPath) == "" {
		return "", false
	}
	if filepath.IsAbs(rawPath) {
		return rawPath, true
	}
	if cwd != nil && strings.TrimSpace(*cwd) != "" {
		return filepath.Join(*cwd, rawPath), true
	}
	return "", false
}

// canonicalPathForContainment 按真实文件系统语义逐级解析符号链接与 ".."，
// 防止 symlink + ".." 逃逸工作区；路径尚不存在时解析最近的已存在祖先，
// 再把剩余部分拼回去（与 Python os.path.realpath 对不存在路径的行为一致）。
func canonicalPathForContainment(rawPath string, cwd *string) (string, bool) {
	joined, ok := resolvePermissionPath(rawPath, cwd)
	if !ok {
		return "", false
	}
	abs, err := filepath.Abs(joined)
	if err != nil {
		return "", false
	}
	resolved, err := evalSymlinksAllowMissing(abs)
	if err != nil {
		return "", false
	}
	return resolved, true
}

func evalSymlinksAllowMissing(abs string) (string, error) {
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved), nil
	}
	cleaned := filepath.Clean(abs)
	var tail []string
	cur := cleaned
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			// 到达根（例如 C:\ 或 /）仍无法解析：保守回退到清理后的路径。
			if resolved, err := filepath.EvalSymlinks(cur); err == nil {
				cur = resolved
			}
			break
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			cur = resolved
			break
		}
	}
	parts := append([]string{cur}, tail...)
	return filepath.Clean(filepath.Join(parts...)), nil
}

func pathWithin(child, root string) bool {
	if runtime.GOOS == "windows" {
		child = strings.ToLower(child)
		root = strings.ToLower(root)
	}
	rel, err := filepath.Rel(root, child)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

// IsWithinWorkspace 判断全部变更路径是否严格位于工作目录或允许根目录之内；
// 未知路径、空路径集合或无法解析时一律 fail-closed 返回 false。
func IsWithinWorkspace(changed ChangedPaths, cwd *string, extraRoots []string) bool {
	if changed.Unknown || len(changed.Paths) == 0 {
		return false
	}
	var roots []string
	var baseCwd *string
	if cwd != nil && strings.TrimSpace(*cwd) != "" {
		base, ok := resolvePermissionPath(*cwd, nil)
		if !ok {
			if wd, err := os.Getwd(); err == nil {
				base, _ = resolvePermissionPath(*cwd, &wd)
			}
		}
		if base != "" {
			baseCwd = &base
			if canonical, ok := canonicalPathForContainment(base, nil); ok {
				roots = append(roots, canonical)
			}
		}
	}
	for _, root := range extraRoots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		if canonical, ok := canonicalPathForContainment(root, baseCwd); ok {
			roots = append(roots, canonical)
		}
	}
	if len(roots) == 0 {
		return false
	}
	for _, p := range changed.Paths {
		canonical, ok := canonicalPathForContainment(p, baseCwd)
		if !ok {
			return false
		}
		within := false
		for _, root := range roots {
			if pathWithin(canonical, root) {
				within = true
				break
			}
		}
		if !within {
			return false
		}
	}
	return true
}

// ResolveToolKind 统一提取 ACP 权限请求的工具类别。
func ResolveToolKind(toolCall map[string]any, subject map[string]any) string {
	if subject != nil {
		if t, _ := subject["type"].(string); t == "command" {
			return "execute"
		}
	}
	raw := strings.ToLower(strings.TrimSpace(asString(toolCall["kind"])))
	if raw != "" {
		return raw
	}
	return "other"
}

// HasExecEvidence 检测工具调用是否包含命令执行或终端证据（守护 auto_accept_edits）。
func HasExecEvidence(toolCall map[string]any, subject map[string]any) bool {
	if subject != nil {
		if t, _ := subject["type"].(string); t == "command" {
			return true
		}
	}
	if content, exists := toolCall["content"]; exists && content != nil {
		if list, ok := asAnySlice(content); ok {
			for _, entry := range list {
				m, isMap := entry.(map[string]any)
				if !isMap {
					return true
				}
				entryType, isStr := m["type"].(string)
				if !isStr || (entryType != "content" && entryType != "diff") {
					return true
				}
			}
		} else {
			return true
		}
	}
	rawInput, ok := toolCall["rawInput"].(map[string]any)
	return ok && hasAnyNonNilKey(rawInput, execRawInputKeys)
}

// HasWriteOrExecEvidence 检测声明为 read/search 的请求是否包含写文件、diff、
// 终端或命令执行证据（effectivePaths Unknown 也算）。
func HasWriteOrExecEvidence(toolCall map[string]any, subject map[string]any, effectivePaths ChangedPaths) bool {
	if subject != nil {
		if t, _ := subject["type"].(string); t == "command" {
			return true
		}
	}
	if effectivePaths.Unknown {
		return true
	}
	if content, exists := toolCall["content"]; exists && content != nil {
		if list, ok := asAnySlice(content); ok {
			for _, entry := range list {
				m, isMap := entry.(map[string]any)
				if !isMap || m["type"] != "content" {
					return true
				}
			}
		} else {
			return true
		}
	}
	rawInput, ok := toolCall["rawInput"].(map[string]any)
	return ok && hasAnyNonNilKey(rawInput, writeOrExecRawInput)
}

// PermissionPolicyOptions 是 EvaluatePermissionPolicy 的可选参数。
type PermissionPolicyOptions struct {
	Subject           map[string]any
	ChangedPaths      *ChangedPaths
	Cwd               *string
	ExtraRoots        []string
	RemoteWorkspace   bool
	HasPriorWriteExec bool
	HasPriorExec      bool
}

func boolPointer(v bool) *bool { return &v }

// EvaluatePermissionPolicy 按三档纯客户端权限策略与工作区边界决定放行或询问。
//
// 返回值第二个元素是 withinWS：nil 表示未计算（没有路径或策略不依赖它）。
func EvaluatePermissionPolicy(policy PermissionPolicyMode, toolCall map[string]any, opts PermissionPolicyOptions) (PermissionDisposition, *bool) {
	normalized := normalizePermissionPolicyString(string(policy))
	kind := ResolveToolKind(toolCall, opts.Subject)
	effectivePaths := ExtractChangedPaths(toolCall)
	if opts.ChangedPaths != nil {
		effectivePaths = *opts.ChangedPaths
	}

	var withinWS *bool
	if effectivePaths.Unknown || len(effectivePaths.Paths) > 0 {
		result := false
		if !opts.RemoteWorkspace {
			result = IsWithinWorkspace(effectivePaths, opts.Cwd, opts.ExtraRoots)
		}
		withinWS = boolPointer(result)
	}

	if normalized == string(PermissionPolicyFullAccess) {
		return PermissionAllow, withinWS
	}
	if _, isRead := readToolKinds[kind]; isRead &&
		!opts.HasPriorWriteExec &&
		!HasWriteOrExecEvidence(toolCall, opts.Subject, effectivePaths) {
		return PermissionAllow, withinWS
	}
	if normalized == string(PermissionPolicyAutoAcceptEdits) {
		_, isMutation := mutationToolKinds[kind]
		if isMutation && withinWS != nil && *withinWS &&
			!opts.HasPriorExec && !HasExecEvidence(toolCall, opts.Subject) {
			return PermissionAllow, boolPointer(true)
		}
		return PermissionAsk, withinWS
	}
	return PermissionAsk, withinWS
}

// SelectPermissionOption 根据决策意图在 ACP options 中挑选最佳 optionId；
// 单次决策严格不提权为持久授权（allow_once 不会选中 allow_always）。
func SelectPermissionOption(options []map[string]any, decision PermissionDecision) (map[string]any, *string) {
	preferenceOrder := map[PermissionDecision][]string{
		PermissionAllowOnce:    {"allow_once"},
		PermissionAllowAlways:  {"allow_always", "allow_once"},
		PermissionRejectOnce:   {"reject_once"},
		PermissionRejectAlways: {"reject_always", "reject_once"},
	}
	for _, targetKind := range preferenceOrder[decision] {
		for _, opt := range options {
			if opt == nil {
				continue
			}
			kind, _ := opt["kind"].(string)
			optionID, _ := opt["optionId"].(string)
			if kind == targetKind && optionID != "" {
				matched := targetKind
				return map[string]any{
					"outcome": map[string]any{"outcome": "selected", "optionId": optionID},
				}, &matched
			}
		}
	}
	return map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}, nil
}

// PickPermissionOption 根据决策意图在 ACP options 中挑选最佳 optionId；
// 无匹配选项时按协议返回 cancelled。
func PickPermissionOption(options []map[string]any, decision PermissionDecision) map[string]any {
	response, _ := SelectPermissionOption(options, decision)
	return response
}
