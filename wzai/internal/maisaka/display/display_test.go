package display

import "testing"

func TestFormatTokenCount(t *testing.T) {
	if got := FormatTokenCount(500); got != "500" {
		t.Fatalf("小数应原样，实际 %s", got)
	}
	if got := FormatTokenCount(15000); got != "15.0k" {
		t.Fatalf("大数应 k 格式，实际 %s", got)
	}
}

func TestRequestPanelStyle(t *testing.T) {
	title, color := RequestPanelStyle("planner")
	if title == "" || color == "" {
		t.Fatal("应返回非空样式")
	}
	title2, _ := RequestPanelStyle("unknown")
	if title2 == "" {
		t.Fatal("未知类型应返回默认样式")
	}
}

func TestFormatToolCallForDisplay(t *testing.T) {
	tc := map[string]any{
		"id": "call_1",
		"function": map[string]any{
			"name":      "query_memory",
			"arguments": map[string]any{"query": "天气"},
		},
	}
	d := FormatToolCallForDisplay(tc)
	if d.ID != "call_1" || d.Name != "query_memory" {
		t.Fatalf("解析不匹配: id=%s name=%s", d.ID, d.Name)
	}
}

func TestStageStatusBoard(t *testing.T) {
	b := NewStageStatusBoard()
	b.Update("s1", "测试群", "推理中", "正在思考", "", "running", nil)
	snap := b.Snapshot()
	if len(snap) != 1 {
		t.Fatalf("应有 1 条状态，实际 %d", len(snap))
	}
	if snap[0].Stage != "推理中" {
		t.Fatalf("阶段应为推理中，实际 %s", snap[0].Stage)
	}
	b.Remove("s1")
	if len(b.Snapshot()) != 0 {
		t.Fatal("移除后应为空")
	}
}
