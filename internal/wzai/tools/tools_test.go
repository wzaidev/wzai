package tools

import (
	"strings"
	"testing"
)

// 测试工具参数解析。对应 Python 各 builtin_tool 的参数校验。

func TestParseWaitArgs(t *testing.T) {
	if got := ParseWaitArgs(map[string]any{"seconds": 60}); got != 60 {
		t.Fatalf("应解析为 60，实际 %d", got)
	}
	if got := ParseWaitArgs(map[string]any{"seconds": -5}); got != 0 {
		t.Fatalf("负数应截断为 0，实际 %d", got)
	}
	if got := ParseWaitArgs(map[string]any{}); got != 30 {
		t.Fatalf("缺省应为 30，实际 %d", got)
	}
	if got := ParseWaitArgs(map[string]any{"seconds": "120"}); got != 120 {
		t.Fatalf("字符串数字应解析，实际 %d", got)
	}
}

func TestParseToolSearchArgs(t *testing.T) {
	q, limit, err := ParseToolSearchArgs(map[string]any{"query": "memory", "limit": 3}, DefaultToolSearchOptions())
	if err != nil {
		t.Fatalf("不应出错: %v", err)
	}
	if q != "memory" || limit != 3 {
		t.Fatalf("query=%s limit=%d", q, limit)
	}
	if _, _, err := ParseToolSearchArgs(map[string]any{"query": ""}, DefaultToolSearchOptions()); err == nil {
		t.Fatal("空 query 应出错")
	}
	if _, _, err := ParseToolSearchArgs(map[string]any{}, DefaultToolSearchOptions()); err == nil {
		t.Fatal("缺 query 应出错")
	}
}

func TestParseViewForwardMessageArgs(t *testing.T) {
	msgID, path, err := ParseViewForwardMessageArgs(map[string]any{"msg_id": "m1", "path": []any{0, 1}})
	if err != nil {
		t.Fatalf("不应出错: %v", err)
	}
	if msgID != "m1" || len(path) != 2 || path[0] != 0 || path[1] != 1 {
		t.Fatalf("msgID=%s path=%v", msgID, path)
	}
	if _, _, err := ParseViewForwardMessageArgs(map[string]any{"msg_id": ""}); err == nil {
		t.Fatal("空 msg_id 应出错")
	}
	if _, _, err := ParseViewForwardMessageArgs(map[string]any{"msg_id": "m1", "path": []any{-1}}); err == nil {
		t.Fatal("负数 path 应出错")
	}
}

func TestParseQueryMemoryArgs(t *testing.T) {
	q, mode, limit, person, ts, te, rf, err := ParseQueryMemoryArgs(map[string]any{
		"query":          "天气",
		"mode":           "search",
		"limit":          5,
		"respect_filter": false,
	}, 5)
	if err != nil {
		t.Fatalf("不应出错: %v", err)
	}
	if q != "天气" || mode != "search" || limit != 5 || person != "" || rf != false {
		t.Fatalf("解析不匹配: q=%s mode=%s limit=%d rf=%v", q, mode, limit, rf)
	}
	_ = ts
	_ = te

	if _, _, _, _, _, _, _, err := ParseQueryMemoryArgs(map[string]any{"mode": "invalid"}, 5); err == nil {
		t.Fatal("无效 mode 应出错")
	}
	if _, _, _, _, _, _, _, err := ParseQueryMemoryArgs(map[string]any{}, 5); err == nil {
		t.Fatal("无 query 无时间应出错")
	}
}

func TestParseQueryImageMemoryArgs(t *testing.T) {
	mid, path, limit, err := ParseQueryImageMemoryArgs(map[string]any{"message_id": "m1", "component_path": "p1", "limit": 10})
	if err != nil {
		t.Fatalf("不应出错: %v", err)
	}
	if mid != "m1" || path != "p1" || limit != 10 {
		t.Fatalf("解析不匹配: mid=%s path=%s limit=%d", mid, path, limit)
	}
	if _, _, _, err := ParseQueryImageMemoryArgs(map[string]any{"message_id": ""}); err == nil {
		t.Fatal("缺 message_id 应出错")
	}
}

func TestParseQueryPersonProfileArgs(t *testing.T) {
	pid, pn, limit, err := ParseQueryPersonProfileArgs(map[string]any{"person_name": "张三", "limit": 8})
	if err != nil {
		t.Fatalf("不应出错: %v", err)
	}
	if pid != "" || pn != "张三" || limit != 8 {
		t.Fatalf("解析不匹配")
	}
	if _, _, _, err := ParseQueryPersonProfileArgs(map[string]any{}); err == nil {
		t.Fatal("缺 person_id 和 person_name 应出错")
	}
}

func TestParseSubagentArgs(t *testing.T) {
	task, tools, err := ParseSubagentArgs(map[string]any{"task": "查天气", "tools": []any{"query_memory", "query_memory"}})
	if err != nil {
		t.Fatalf("不应出错: %v", err)
	}
	if task != "查天气" || len(tools) != 1 {
		t.Fatalf("应去重为 1 个工具，实际 %d", len(tools))
	}
	if _, _, err := ParseSubagentArgs(map[string]any{"tools": []any{"x"}}); err == nil {
		t.Fatal("缺 task 应出错")
	}
	if _, _, err := ParseSubagentArgs(map[string]any{"task": "x"}); err == nil {
		t.Fatal("缺 tools 应出错")
	}
}

func TestNormalizeReplyArguments_NoWrap(t *testing.T) {
	args, errMsg := NormalizeReplyArguments(map[string]any{"msg_id": "m1", "reply_reference": "hi"})
	if errMsg != "" {
		t.Fatalf("不应出错: %s", errMsg)
	}
	if args["msg_id"] != "m1" {
		t.Fatal("应原样返回")
	}
}

func TestNormalizeReplyArguments_WrappedString(t *testing.T) {
	args, errMsg := NormalizeReplyArguments(map[string]any{"arguments": `{"msg_id":"m1","reply_reference":"hi"}`})
	if errMsg != "" {
		t.Fatalf("不应出错: %s", errMsg)
	}
	if args["msg_id"] != "m1" {
		t.Fatalf("应解包出 msg_id，实际 %v", args["msg_id"])
	}
}

func TestNormalizeReplyArguments_WrappedInvalid(t *testing.T) {
	_, errMsg := NormalizeReplyArguments(map[string]any{"arguments": "not json"})
	if errMsg == "" {
		t.Fatal("非 JSON 字符串应出错")
	}
}

func TestReadByOffset(t *testing.T) {
	stored := StoredToolResult{ResultID: "r1", ToolName: "query_memory", Content: "abcdefghij"}
	out := ReadByOffset(stored, 0, 5)
	if !strings.Contains(out, "abcde") {
		t.Fatalf("应包含前 5 字符 abcde，实际 %s", out)
	}
	if !strings.Contains(out, "offset=5") {
		t.Fatalf("应提示下一段 offset=5，实际 %s", out)
	}
	// 超出末尾
	out2 := ReadByOffset(stored, 100, 5)
	if !strings.Contains(out2, "没有更多内容") {
		t.Fatalf("超出末尾应提示，实际 %s", out2)
	}
	// 从中间读取
	out3 := ReadByOffset(stored, 5, 5)
	if !strings.Contains(out3, "fghij") {
		t.Fatalf("应包含 fghij，实际 %s", out3)
	}
}

func TestReadByKeyword(t *testing.T) {
	content := "hello world hello again"
	stored := StoredToolResult{ResultID: "r1", ToolName: "search", Content: content}
	out := ReadByKeyword(stored, "hello")
	if !strings.Contains(out, "命中 2 处") {
		t.Fatalf("应命中 2 处，实际 %s", out)
	}
	// 无命中
	out2 := ReadByKeyword(stored, "xyz")
	if !strings.Contains(out2, "没有这个关键词") {
		t.Fatalf("无命中应提示，实际 %s", out2)
	}
}

func TestExtractProfileTraits(t *testing.T) {
	text := "开朗\n- 健谈\n  \n- 热心"
	traits := ExtractProfileTraits(text)
	if len(traits) != 3 {
		t.Fatalf("应提取 3 条特征，实际 %d", len(traits))
	}
	if traits[0] != "开朗" || traits[1] != "健谈" || traits[2] != "热心" {
		t.Fatalf("特征不匹配: %v", traits)
	}
}

func TestCatalogFilter(t *testing.T) {
	cfg := CatalogConfig{
		UseNewSendLogic:    true,
		PlannerSubagent:    true,
		AdvancedSubAgent:   false,
		ToolResultCondense: true,
	}
	entries := AllEntries(cfg)
	// send_emoji 应被禁用（use_new_send_logic=true）
	found := false
	for _, e := range entries {
		if e.Name == "send_emoji" {
			found = true
			if IsEnabledByConfig("send_emoji", cfg) {
				t.Fatal("use_new_send_logic 时 send_emoji 应被禁用")
			}
		}
	}
	if !found {
		t.Fatal("send_emoji 应在目录中")
	}
	if !IsEnabledByConfig("show_emoji_list", cfg) {
		t.Fatal("use_new_send_logic 时 show_emoji_list 应启用")
	}
	if IsEnabledByConfig("subagent_status", cfg) {
		t.Fatal("advanced_sub_agent=false 时 subagent_status 应禁用")
	}
}
