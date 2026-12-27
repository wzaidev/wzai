package subagent

import (
	"context"
	"strings"
	"testing"
)

func TestRunRounds_ConcludesImmediately(t *testing.T) {
	task := "查天气"
	caller := func(ctx context.Context, history []string, toolsAvailable bool) (RoundResult, error) {
		return RoundResult{Content: "今天晴天"}, nil
	}
	executor := func(ctx context.Context, call ToolCall) (string, bool, error) {
		return "", true, nil
	}
	conclusion, usage := RunRounds(context.Background(), task, 5, caller, executor)
	if conclusion != "今天晴天" {
		t.Fatalf("结论应为今天晴天，实际 %s", conclusion)
	}
	if len(usage) != 0 {
		t.Fatalf("无工具调用，usage 应为空，实际 %v", usage)
	}
}

func TestRunRounds_ToolCallsThenConclude(t *testing.T) {
	round := 0
	caller := func(ctx context.Context, history []string, toolsAvailable bool) (RoundResult, error) {
		round++
		if round == 1 {
			return RoundResult{
				Content:   "先查一下",
				ToolCalls: []ToolCall{{CallID: "c1", FuncName: "query_memory", Args: map[string]any{"query": "x"}}},
			}, nil
		}
		return RoundResult{Content: "结论：找到了"}, nil
	}
	executor := func(ctx context.Context, call ToolCall) (string, bool, error) {
		return "工具结果", true, nil
	}
	conclusion, usage := RunRounds(context.Background(), "task", 5, caller, executor)
	if conclusion != "结论：找到了" {
		t.Fatalf("结论不匹配，实际 %s", conclusion)
	}
	if usage["query_memory"] != 1 {
		t.Fatalf("应记录 1 次工具调用，实际 %v", usage)
	}
}

func TestRunRounds_MaxRoundsReached(t *testing.T) {
	caller := func(ctx context.Context, history []string, toolsAvailable bool) (RoundResult, error) {
		return RoundResult{
			Content:   "继续查",
			ToolCalls: []ToolCall{{CallID: "c1", FuncName: "query_memory"}},
		}, nil
	}
	executor := func(ctx context.Context, call ToolCall) (string, bool, error) {
		return "结果", true, nil
	}
	conclusion, usage := RunRounds(context.Background(), "task", 2, caller, executor)
	// 达到 maxRounds 后应强制结论（最后一轮无工具）
	if conclusion == "" {
		t.Fatal("应有结论")
	}
	if usage["query_memory"] < 2 {
		t.Fatalf("应至少调用 2 次工具，实际 %v", usage)
	}
}

func TestSystemPrompt_NonEmpty(t *testing.T) {
	if strings.TrimSpace(SystemPrompt) == "" {
		t.Fatal("系统提示词不应为空")
	}
}
