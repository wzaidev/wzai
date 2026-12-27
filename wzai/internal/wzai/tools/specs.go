package tools

import (
	"fmt"
	"strings"
)

// 本文件移植各内置工具的声明（get_tool_spec）与参数解析逻辑。
// 对应 Python 文件：reply.py / send_emoji.py / query_memory.py / query_image_memory.py /
// query_person_profile.py / read_tool_result.py / show_emoji_list.py / stop.py /
// tool_search.py / view_forward_message.py / wait.py / subagent.py。

// ---- wait ----

// WaitSpec 返回 wait 工具声明。
func WaitSpec() Spec {
	return Spec{
		Name:        "wait",
		Description: "等待一段时间；期间不查看聊天，用于一段时间后再次查看聊天内容。不适用于正在进行的聊天。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"seconds": map[string]any{
					"type":        "integer",
					"description": "等待秒数。",
				},
			},
			"required": []string{"seconds"},
		},
		Stage:      StageBoth,
		Visibility: VisibilityVisible,
	}
}

// ParseWaitArgs 解析 wait 工具参数，返回等待秒数。
func ParseWaitArgs(args map[string]any) int {
	return clampInt(CoerceInt(args["seconds"], 30), 0, 1<<30)
}

// ---- stop ----

// StopSpec 返回 stop 工具声明。
func StopSpec() Spec {
	return Spec{
		Name:        "stop",
		Description: "结束本轮思考并等待新消息，与不调用任何工具时一致；无需继续行动时调用。",
		Parameters:  map[string]any{"type": "object", "properties": map[string]any{}, "required": []string{}},
		Stage:       StageAction,
	}
}

// ---- tool_search ----

// ToolSearchSpec 返回 tool_search 工具声明。
func ToolSearchSpec() Spec {
	return Spec{
		Name: "tool_search",
		Description: "在 deferred tools 目录中按名称或关键词搜索工具。" +
			"deferred 工具（例如 MCP 服务器提供的工具）默认不在你的工具清单里，" +
			"搜到之后用 tool_call 显式调用。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string", "description": "要搜索的工具名、前缀或关键词。"},
				"limit": map[string]any{"type": "integer", "description": "最多返回多少个工具。", "minimum": 1},
			},
			"required": []string{"query"},
		},
		Stage: StageAction,
	}
}

// ParseToolSearchArgs 解析 tool_search 工具参数；default/max 来自 ToolSearchOptions。
func ParseToolSearchArgs(args map[string]any, options ToolSearchOptions) (query string, limit int, err error) {
	rawQuery, ok := args["query"].(string)
	if !ok || strings.TrimSpace(rawQuery) == "" {
		return "", 0, fmt.Errorf("tool_search 需要提供非空的 `query` 字符串参数。")
	}
	defaultLimit, maxLimit := 5, 25
	if options.SearchDefaultLimit > 0 {
		defaultLimit = options.SearchDefaultLimit
	}
	if options.MaxSearchLimit > 0 {
		maxLimit = options.MaxSearchLimit
	}
	if defaultLimit > maxLimit {
		defaultLimit = maxLimit
	}
	limit = clampInt(CoerceInt(args["limit"], defaultLimit), 1, maxLimit)
	return strings.TrimSpace(rawQuery), limit, nil
}

// ---- tool_call ----

// ToolCallSpec 返回 tool_call 工具声明。
//
// tool_call 是 tool_search 的**执行端**：deferred 工具（当前是 MCP 工具）
// 默认不进 prompt，模型先用 tool_search 找到它，再用 tool_call 显式调用 ✓。
//
// 为什么不让"找到的工具直接进下一轮的工具清单"（MaiBot 的做法）：
// 那会让工具定义块每多一个工具就变一次 → 击穿 prompt 缓存前缀；
// 而 Hermes 的做法是工具定义块**恒定**，用一次 tool_call 换一次结果 ✓。
func ToolCallSpec() Spec {
	return Spec{
		Name: "tool_call",
		Description: "调用一个通过 tool_search 找到的 deferred 工具（例如 MCP 服务器提供的工具）。" +
			"参数按 tool_search 返回的参数说明填写。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name": map[string]any{
					"type":        "string",
					"description": "要调用的工具名（必须是 tool_search 结果里的那个名字）。",
				},
				"arguments": map[string]any{
					"type":        "object",
					"description": "传给该工具的参数（结构见 tool_search 返回的参数说明）。",
				},
			},
			"required": []string{"name"},
		},
		Stage: StageAction,
	}
}

// ParseToolCallArgs 解析 tool_call 工具参数。
func ParseToolCallArgs(args map[string]any) (name string, arguments map[string]any, err error) {
	rawName, ok := args["name"].(string)
	if !ok || strings.TrimSpace(rawName) == "" {
		return "", nil, fmt.Errorf("tool_call 需要提供非空的 `name` 字符串参数（要调用的工具名）。")
	}
	arguments = map[string]any{}
	if raw, ok := args["arguments"]; ok && raw != nil {
		typed, isObject := raw.(map[string]any)
		if !isObject {
			return "", nil, fmt.Errorf("tool_call 的 `arguments` 必须是对象。")
		}
		arguments = typed
	}
	return strings.TrimSpace(rawName), arguments, nil
}

// ---- read_tool_result ----

const (
	// ReadDefaultMaxChars 一次读取的默认长度。
	ReadDefaultMaxChars = 2000
	// ReadMaxCharsLimit 一次读取的上限。
	ReadMaxCharsLimit = 2800
	// KeywordContextChars 关键词查找时每处命中前后各带多少字。
	KeywordContextChars = 250
	// KeywordMaxMatches 关键词查找最多返回几处。
	KeywordMaxMatches = 5
)

// ReadToolResultSpec 返回 read_tool_result 工具声明。
func ReadToolResultSpec() Spec {
	return Spec{
		Name:        "read_tool_result",
		Description: "取回某次工具调用保存的原始结果。联网工具预览或超长结果的整理结论会附有编号（如 r3）；当你需要其中没有的细节时，用这个编号分段读取原文，或用 keyword 直接查找相关片段。已有内容够用时不需要调用。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"result_id": map[string]any{"type": "string", "description": "工具返回的原始结果编号，例如 r3。"},
				"keyword":   map[string]any{"type": "string", "description": "可选。只返回原文中包含该关键词的片段及其前后文；不填则按 offset 顺序读取。"},
				"offset":    map[string]any{"type": "integer", "minimum": 0, "description": "可选。从原文第几个字开始读，默认 0。"},
				"max_chars": map[string]any{"type": "integer", "minimum": 1, "maximum": ReadMaxCharsLimit, "description": "可选。本次最多读取多少字，默认 2000。"},
			},
			"required": []string{"result_id"},
		},
		Stage: StageAction,
	}
}

// ReadByOffset 按偏移顺序读取一段原文。对应 Python 的 _read_by_offset。
func ReadByOffset(stored StoredToolResult, offset, maxChars int) string {
	total := len([]rune(stored.Content))
	start := clampInt(offset, 0, total)
	end := clampInt(start+maxChars, 0, total)
	header := fmt.Sprintf("[%s · %s 原始结果 · 共 %d 字 · 本段 %d–%d]", stored.ResultID, stored.ToolName, total, start, end)
	if start >= total {
		return header + "\n（offset 已超出原文末尾，没有更多内容。）"
	}
	content := string([]rune(stored.Content)[start:end])
	remaining := total - end
	footer := "\n（已到原文末尾。）"
	if remaining > 0 {
		footer = fmt.Sprintf("\n（后面还有 %d 字，用 offset=%d 继续读取。）", remaining, end)
	}
	return header + "\n" + content + footer
}

// ReadByKeyword 返回原文中包含关键词的片段。对应 Python 的 _read_by_keyword。
func ReadByKeyword(stored StoredToolResult, keyword string) string {
	content := stored.Content
	loweredContent := strings.ToLower(content)
	loweredKeyword := strings.ToLower(keyword)
	snippets := []string{}
	totalMatches := 0
	searchFrom := 0
	lastSnippetEnd := -1
	for {
		idx := strings.Index(loweredContent[searchFrom:], loweredKeyword)
		if idx < 0 {
			break
		}
		matchIndex := searchFrom + idx
		totalMatches++
		searchFrom = matchIndex + len(loweredKeyword)
		if matchIndex < lastSnippetEnd || len(snippets) >= KeywordMaxMatches {
			continue
		}
		start := matchIndex - KeywordContextChars
		if start < 0 {
			start = 0
		}
		end := matchIndex + len(keyword) + KeywordContextChars
		if end > len(content) {
			end = len(content)
		}
		lastSnippetEnd = end
		snippets = append(snippets, fmt.Sprintf("--- 位置 %d–%d ---\n%s", start, end, content[start:end]))
	}

	header := fmt.Sprintf("[%s · %s 原始结果 · 共 %d 字 · 关键词“%s”命中 %d 处]", stored.ResultID, stored.ToolName, len([]rune(content)), keyword, totalMatches)
	if len(snippets) == 0 {
		return header + "\n（原文中没有这个关键词，可以换一个词，或不填 keyword 按 offset 顺序读取。）"
	}
	footer := ""
	if totalMatches > len(snippets) {
		footer = fmt.Sprintf("\n（只显示了前 %d 个片段；可以用 offset 读取指定位置附近的原文。）", len(snippets))
	}
	return header + "\n" + strings.Join(snippets, "\n") + footer
}

// ---- view_forward_message ----

// ViewForwardMessageSpec 返回 view_forward_message 工具声明。
func ViewForwardMessageSpec() Spec {
	return Spec{
		Name:        "view_forward_message",
		Description: "根据 msg_id 逐层查看合并转发消息。首次调用只展开顶层；遇到嵌套转发时，使用返回内容中的 path 再次调用以继续展开。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"msg_id": map[string]any{"type": "string", "description": "转发消息的 msg_id。"},
				"path":   map[string]any{"type": "array", "items": map[string]any{"type": "integer", "minimum": 0}, "description": "可选的嵌套转发路径。"},
			},
			"required": []string{"msg_id"},
		},
		Stage:      StageAction,
		Visibility: VisibilityDeferred,
	}
}

// ParseViewForwardMessageArgs 解析 view_forward_message 工具参数。
func ParseViewForwardMessageArgs(args map[string]any) (msgID string, path []int, err error) {
	msgID = strings.TrimSpace(getString(args, "msg_id"))
	if msgID == "" {
		return "", nil, fmt.Errorf("查看转发消息工具需要提供有效的 `msg_id` 参数。")
	}
	rawPath, ok := args["path"].([]any)
	if !ok || len(rawPath) == 0 {
		return msgID, nil, nil
	}
	path = make([]int, 0, len(rawPath))
	for _, item := range rawPath {
		idx, ok := item.(int)
		if !ok {
			if f, ok := item.(float64); ok {
				idx = int(f)
			} else {
				return "", nil, fmt.Errorf("查看转发消息工具的 `path` 必须是由非负整数组成的数组。")
			}
		}
		if idx < 0 {
			return "", nil, fmt.Errorf("查看转发消息工具的 `path` 必须是由非负整数组成的数组。")
		}
		path = append(path, idx)
	}
	return msgID, path, nil
}

// ---- query_memory ----

// QueryMemorySpec 返回 query_memory 工具声明。
func QueryMemorySpec(enabled bool) Spec {
	return Spec{
		Name:        "query_memory",
		Description: "检索长期记忆。涉及回忆、过往经历时可以检索。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query":          map[string]any{"type": "string", "description": "关键词或问题；非纯时间检索必填。"},
				"limit":          map[string]any{"type": "integer", "description": "返回条数。"},
				"mode":           map[string]any{"type": "string", "description": "检索路由：search/time/hybrid/episode/aggregate。", "enum": []string{"aggregate", "episode", "hybrid", "search", "time"}, "default": "search"},
				"person_name":    map[string]any{"type": "string", "description": "人物名；用于定向过滤。"},
				"time_start":     map[string]any{"type": "string", "description": "起始时间。"},
				"time_end":       map[string]any{"type": "string", "description": "结束时间。"},
				"respect_filter": map[string]any{"type": "boolean", "description": "是否遵守记忆过滤规则；默认true。", "default": true},
			},
		},
		Stage:   StageAction,
		Enabled: enabled,
	}
}

// AllowedQueryModes 是 query_memory 支持的检索模式。
var AllowedQueryModes = map[string]struct{}{
	"search": {}, "time": {}, "hybrid": {}, "episode": {}, "aggregate": {},
}

// ParseQueryMemoryArgs 解析 query_memory 工具参数。
func ParseQueryMemoryArgs(args map[string]any, defaultLimit int) (query, mode string, limit int, personName, timeStart, timeEnd string, respectFilter bool, err error) {
	query = strings.TrimSpace(getString(args, "query"))
	mode = strings.ToLower(strings.TrimSpace(getStringDefault(args, "mode", "search")))
	if mode == "" {
		mode = "search"
	}
	if _, ok := AllowedQueryModes[mode]; !ok {
		return "", "", 0, "", "", "", false, fmt.Errorf("不支持的检索模式：%s。可选值：search/time/hybrid/episode/aggregate。", mode)
	}
	limit = clampInt(CoerceInt(args["limit"], defaultLimit), 1, 20)
	personName = strings.TrimSpace(getString(args, "person_name"))
	timeStart = normalizeOptionalTime(args["time_start"])
	timeEnd = normalizeOptionalTime(args["time_end"])
	if query == "" && timeStart == "" && timeEnd == "" {
		return "", "", 0, "", "", "", false, fmt.Errorf("query_memory 需要提供 query，或至少提供 time_start/time_end 中的一个。")
	}
	respectFilter = true
	if v, ok := args["respect_filter"].(bool); ok {
		respectFilter = v
	}
	return
}

// ---- query_image_memory ----

// QueryImageMemorySpec 返回 query_image_memory 工具声明。
func QueryImageMemorySpec(enabled bool) Spec {
	return Spec{
		Name:        "query_image_memory",
		Description: "查询当前聊天中关于某张图片的记忆。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"message_id":     map[string]any{"type": "string", "description": "包含目标图片的消息 ID。"},
				"component_path": map[string]any{"type": "string", "description": "消息内图片组件路径。"},
				"limit":          map[string]any{"type": "integer", "minimum": 1, "maximum": 20, "default": 8},
			},
			"required": []string{"message_id", "component_path"},
		},
		Stage:   StageAction,
		Enabled: enabled,
	}
}

// ParseQueryImageMemoryArgs 解析 query_image_memory 工具参数。
func ParseQueryImageMemoryArgs(args map[string]any) (messageID, componentPath string, limit int, err error) {
	messageID = strings.TrimSpace(getString(args, "message_id"))
	if messageID == "" {
		return "", "", 0, fmt.Errorf("查询图片记忆工具需要提供有效的 `message_id` 参数。")
	}
	componentPath = strings.TrimSpace(getString(args, "component_path"))
	if componentPath == "" {
		return "", "", 0, fmt.Errorf("查询图片记忆工具需要提供有效的 `component_path` 参数。")
	}
	limit = clampInt(CoerceInt(args["limit"], 8), 1, 20)
	return
}

// ---- query_person_profile ----

const defaultProfileLimit = 8

// QueryPersonProfileSpec 返回 query_person_profile 工具声明。
func QueryPersonProfileSpec(enabled bool) Spec {
	return Spec{
		Name:        "query_person_profile",
		Description: "查询人物画像。当需要查询与某人的关系时使用。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"person_id":   map[string]any{"type": "string", "description": "内部人物ID；明确给出时填。"},
				"person_name": map[string]any{"type": "string", "description": "名称/昵称/关键词；通常填这个。"},
				"limit":       map[string]any{"type": "integer", "description": "证据上限。", "default": defaultProfileLimit},
			},
		},
		Stage:   StageAction,
		Enabled: enabled,
	}
}

// ParseQueryPersonProfileArgs 解析 query_person_profile 工具参数。
func ParseQueryPersonProfileArgs(args map[string]any) (personID, personName string, limit int, err error) {
	personID = strings.TrimSpace(getString(args, "person_id"))
	personName = strings.TrimSpace(getString(args, "person_name"))
	if personID == "" && personName == "" {
		return "", "", 0, fmt.Errorf("query_person_profile 需要提供 person_id 或 person_name 中的一个。")
	}
	limit = clampInt(CoerceInt(args["limit"], defaultProfileLimit), 1, 20)
	return
}

// ExtractProfileTraits 从画像文本提取特征行，最多 8 条。对应 _extract_traits。
func ExtractProfileTraits(profileText string) []string {
	traits := []string{}
	for _, line := range strings.Split(profileText, "\n") {
		clean := strings.TrimSpace(line)
		clean = strings.TrimPrefix(clean, "-")
		clean = strings.TrimSpace(clean)
		if clean == "" {
			continue
		}
		traits = append(traits, clean)
		if len(traits) >= 8 {
			break
		}
	}
	return traits
}

// ---- send_emoji ----

// SendEmojiSpec 返回 send_emoji 工具声明。
func SendEmojiSpec() Spec {
	return Spec{
		Name:        "send_emoji",
		Description: "发送一个表情包来表达情绪，参与聊天。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"msg_id": map[string]any{"type": "string", "description": "要回复的消息编号。"},
			},
		},
		Stage: StageAction,
	}
}

// ---- show_emoji_list ----

// ShowEmojiListSpec 返回 show_emoji_list 工具声明。
func ShowEmojiListSpec() Spec {
	return Spec{
		Name:        "show_emoji_list",
		Description: "查看随机抽取的表情包选择拼图。图片会进入你的上下文，不会发送给聊天对象。调用 reply 时将选中图片的序号填入 attach_emoji；历史拼图的序号也可使用。",
		Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
		Stage:       StageAction,
	}
}

// ---- subagent ----

const (
	// SubagentMaxRounds 同步运行时子代理最多进行的模型请求轮数。
	SubagentMaxRounds = 5
	// SubagentBackgroundMaxRounds 后台运行时的轮数上限。
	SubagentBackgroundMaxRounds = 20
	// SubagentToolResultMaxChars 子代理上下文里单条工具结果的上限。
	SubagentToolResultMaxChars = 20000
	// SubagentContextMessageLimit 子代理内部上下文按条数计的窗口。
	SubagentContextMessageLimit = 60
	// SubagentTaskPreviewChars 状态列表里任务说明的展示长度。
	SubagentTaskPreviewChars = 80
	// SubagentMaxRunningTasks 同一会话里同时运行的后台子代理上限。
	SubagentMaxRunningTasks = 3
)

// SubagentForbiddenTools 这些工具负责发言和等待，只能由 Planner 自己调用；
// 子代理也不能再派发或管理子代理。
//
// ⚠️ `skill_*` 的**写**操作也在禁列里 ✓ ——
// Hermes 的安全不变量是「**子代理不得写共享状态**」✓，
// 而技能库是**跨会话共享**的 ✓ ⇒ 子代理改它 = 改别人的东西 ✗。
// （只读的 `skill_list` / `skill_view` **不禁** ✓ —— 读共享状态没问题 ✓。）
var SubagentForbiddenTools = map[string]struct{}{
	"subagent":        {},
	"subagent_status": {},
	"subagent_stop":   {},
	"react_message":   {},
	"reply":           {},
	"send_emoji":      {},
	"show_emoji_list": {},
	"tool_search":     {},
	"wait":            {},
	"note_add":        {},
	"note_search":     {},
	"note_manage":     {},
	"skill_create":    {},
	"skill_update":    {},
	"skill_delete":    {},
}

// SubagentSpec 返回 subagent 工具声明。
func SubagentSpec(background bool) Spec {
	resultDesc := "最后只把结论返回给你，中间的原始结果不会进入你的上下文。"
	if background {
		resultDesc = "子代理在后台运行：调用后立刻返回任务 id，你可以继续处理聊天，不需要为它等待；它结束时结论会作为一条 <subagent_result> 消息送回给你，中间的原始结果不会进入你的上下文。需要时用 subagent_status 查看进度，用 subagent_stop 终止不再需要的任务。"
	}
	return Spec{
		Name:        "subagent",
		Description: "把一个自包含的查询或整理任务交给子代理。子代理在独立上下文里工作，可以自己多次调用你授权的工具，" + resultDesc + "适合需要多次查询、交叉比对，或会返回大量原始内容的任务；只需要一次简单查询时直接调用对应工具即可。子代理看不到当前聊天，也不能发言：发言、等待和群管理操作必须由你自己完成。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"task":  map[string]any{"type": "string", "minLength": 1, "description": "完整、自包含的任务说明。"},
				"tools": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "minItems": 1, "description": "授权子代理使用的工具名列表。"},
			},
			"required": []string{"task", "tools"},
		},
		Stage: StageAction,
	}
}

// SubagentStatusSpec 返回 subagent_status 工具声明。
func SubagentStatusSpec() Spec {
	return Spec{
		Name:        "subagent_status",
		Description: "查看后台子代理任务的状态。不填 task_id 时列出全部任务；填了则给出该任务的详情，已结束的任务会附上结论。子代理结束时结论会自动送回，一般不需要主动查询。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"task_id": map[string]any{"type": "string", "description": "要查看的任务 id。"},
			},
		},
		Stage: StageAction,
	}
}

// SubagentStopSpec 返回 subagent_stop 工具声明。
func SubagentStopSpec() Spec {
	return Spec{
		Name:        "subagent_stop",
		Description: "终止一个仍在运行的后台子代理任务。被终止的任务不会再送回结论。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"task_id": map[string]any{"type": "string", "minLength": 1, "description": "要终止的任务 id。"},
			},
			"required": []string{"task_id"},
		},
		Stage: StageAction,
	}
}

// ParseSubagentArgs 解析 subagent 工具参数。
func ParseSubagentArgs(args map[string]any) (task string, toolNames []string, err error) {
	task = strings.TrimSpace(getString(args, "task"))
	if task == "" {
		return "", nil, fmt.Errorf("subagent 需要提供非空的 task。")
	}
	rawTools, ok := args["tools"].([]any)
	if !ok || len(rawTools) == 0 {
		return "", nil, fmt.Errorf("subagent 需要在 tools 里至少授权一个工具。")
	}
	seen := make(map[string]struct{})
	for _, item := range rawTools {
		name, ok := item.(string)
		if !ok {
			continue
		}
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if _, exists := seen[name]; exists {
			continue
		}
		seen[name] = struct{}{}
		toolNames = append(toolNames, name)
	}
	if len(toolNames) == 0 {
		return "", nil, fmt.Errorf("subagent 需要在 tools 里至少授权一个工具。")
	}
	return
}

// ---- reply ----

// ReplySpec 返回 reply 工具声明（精简版，不含表情/图片附件的完整 schema）。
func ReplySpec(groupQuoteEnabled, useNewEmojiLogic bool) Spec {
	properties := map[string]any{
		"msg_id":          map[string]any{"type": "string", "description": "要回复的消息msg_id。"},
		"reply_reference": map[string]any{"type": "string", "minLength": 1, "description": "提供本次回复的上下文关键信息与回复方向。"},
		"reply_style":     map[string]any{"type": "string", "description": "可选。控制本次回复的篇幅和表达方式", "enum": []string{"简短表达", "正常回复", "长回复"}},
		"supplement":      map[string]any{"type": "boolean", "default": false, "description": "可选。是否作为对同一条来源消息的补充回复（默认 false；为 true 时允许对同一条消息再补一句，而不触发去重）。"},
	}
	if useNewEmojiLogic {
		properties["attach_emoji"] = map[string]any{"type": "integer", "minimum": 0, "description": "可选。从 show_emoji_list 的拼图选择一个表情包。"}
	}
	if groupQuoteEnabled {
		properties["attach_at"] = map[string]any{"type": "array", "description": "可选。随本次回复 at 一个或多个目标消息的发送者。", "items": map[string]any{"type": "string"}, "default": []any{}}
	}
	return Spec{
		Name:        "reply",
		Description: "根据当前思考生成并发送可见回复；可以使用参数附加回复内容。",
		Parameters: map[string]any{
			"type":       "object",
			"properties": properties,
			"required":   []string{"msg_id", "reply_reference"},
		},
		Stage: StageAction,
	}
}

// NormalizeReplyArguments 兼容模型把 reply 参数重复包裹在 arguments 字段中的情况。
//
// 对应 Python 的 _normalize_reply_arguments。返回 (规范化参数, 错误信息)。
func NormalizeReplyArguments(raw map[string]any) (map[string]any, string) {
	if len(raw) != 1 {
		return raw, ""
	}
	wrapped, ok := raw["arguments"]
	if !ok {
		return raw, ""
	}
	wrappedStr, ok := wrapped.(string)
	if !ok {
		return raw, "reply 工具参数结构错误：顶层 `arguments` 应为包含 reply 参数的 JSON 字符串。"
	}
	// 延迟 import encoding/json 到使用处
	return unwrapReplyArguments(wrappedStr)
}

// ---- 辅助函数 ----

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func getString(args map[string]any, key string) string {
	v, _ := args[key].(string)
	return v
}

func getStringDefault(args map[string]any, key, def string) string {
	v, ok := args[key].(string)
	if !ok || v == "" {
		return def
	}
	return v
}

func normalizeOptionalTime(raw any) string {
	if raw == nil {
		return ""
	}
	switch v := raw.(type) {
	case string:
		s := strings.TrimSpace(v)
		return s
	case float64:
		return fmt.Sprintf("%g", v)
	case int:
		return fmt.Sprintf("%d", v)
	default:
		return fmt.Sprintf("%v", v)
	}
}
