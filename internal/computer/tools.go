// 本文件对应 Python 版 src/computer/provider.py：
// 向 contracts.ToolRegistry 注册电脑沙盒工具（run_command / read_file / write_file / list_dir）。
//
// 工具层只负责参数解析、可用性检查与结果透传；真正的执行交给
// Service 绑定的 Executor（默认 LocalExecutor，远程目标为 SSHExecutor）。
package computer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// applyTargetArg reads the optional "target" sandbox target argument and
// returns a context carrying it for MultiExecutor selection.
func applyTargetArg(ctx context.Context, args map[string]any) (context.Context, error) {
	for _, key := range []string{"sandbox_target", "target"} {
		raw, ok := args[key]
		if !ok || raw == nil {
			continue
		}
		value, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("参数 %s 必须是字符串", key)
		}
		if strings.TrimSpace(value) != "" {
			return WithTarget(ctx, value), nil
		}
	}
	return ctx, nil
}

const targetParamSchema = "可选的 SSH 沙盒目标名称（多目标时用于选择执行后端）"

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
			"target":          map[string]any{"type": "string", "description": targetParamSchema},
			"sandbox_target":  map[string]any{"type": "string", "description": targetParamSchema},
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
	ctx, err = applyTargetArg(ctx, args)
	if err != nil {
		return nil, err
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
			"path":           map[string]any{"type": "string"},
			"offset":         map[string]any{"type": "integer"},
			"limit":          map[string]any{"type": "integer"},
			"target":         map[string]any{"type": "string", "description": targetParamSchema},
			"sandbox_target": map[string]any{"type": "string", "description": targetParamSchema},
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
	ctx, err = applyTargetArg(ctx, args)
	if err != nil {
		return nil, err
	}
	return t.svc.Executor().ReadFile(ctx, FileReadRequest{Path: pathArg, Offset: offset, Limit: limit})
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
			"path":           map[string]any{"type": "string"},
			"content":        map[string]any{"type": "string"},
			"append":         map[string]any{"type": "boolean"},
			"target":         map[string]any{"type": "string", "description": targetParamSchema},
			"sandbox_target": map[string]any{"type": "string", "description": targetParamSchema},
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
	appendMode, _ := args["append"].(bool)
	ctx, err = applyTargetArg(ctx, args)
	if err != nil {
		return nil, err
	}
	return t.svc.Executor().WriteFile(ctx, FileWriteRequest{Path: pathArg, Content: content, Append: appendMode})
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
			"path":           map[string]any{"type": "string"},
			"limit":          map[string]any{"type": "integer"},
			"target":         map[string]any{"type": "string", "description": targetParamSchema},
			"sandbox_target": map[string]any{"type": "string", "description": targetParamSchema},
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
	ctx, err = applyTargetArg(ctx, args)
	if err != nil {
		return nil, err
	}
	return t.svc.Executor().ListDir(ctx, DirListRequest{Path: pathArg, Limit: limit})
}
