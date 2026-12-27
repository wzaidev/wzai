package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/llm"
	"github.com/maibot/maibot/internal/prompt"
)

// fakeSummaryCompleter 记录生成器的模型请求，避免真实网络调用。
type fakeSummaryCompleter struct {
	mu        sync.Mutex
	response  *llm.ChatResponse
	err       error
	taskName  string
	request   *llm.ChatRequest
	callCount int
}

func (f *fakeSummaryCompleter) CompleteWithQuality(_ context.Context, taskName string, req *llm.ChatRequest) (*llm.ChatResponse, config.ModelInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.taskName = taskName
	f.request = req
	f.callCount++
	return f.response, config.ModelInfo{}, f.err
}

func (f *fakeSummaryCompleter) lastRequest() *llm.ChatRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.request
}

func (f *fakeSummaryCompleter) lastTaskName() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.taskName
}

func (f *fakeSummaryCompleter) lastCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.callCount
}

// newChatSummaryPromptManagerForTest 真正加载仓库里的增量摘要提示词。
func newChatSummaryPromptManagerForTest(t *testing.T) *prompt.Manager {
	t.Helper()
	path := filepath.Join("..", "..", "prompts", "zh-CN", "a_memorix_chat_summary.prompt")
	template, err := os.ReadFile(path)
	require.NoError(t, err, "必须能读到真实的聊天摘要提示词")
	promptInstance, err := prompt.NewPrompt("a_memorix_chat_summary", string(template))
	require.NoError(t, err)
	manager := prompt.NewManager()
	require.NoError(t, manager.AddPrompt(promptInstance))
	return manager
}

// newSummaryGeneratorForTest 准备真实提示词 + 可注入模型 + 临时消息库。
func newSummaryGeneratorForTest(t *testing.T) (*chatSummaryGenerator, *fakeSummaryCompleter) {
	t.Helper()
	manager := newChatSummaryPromptManagerForTest(t)
	fake := &fakeSummaryCompleter{}
	generator := &chatSummaryGenerator{
		llm:      fake,
		prompts:  manager,
		botName:  "测试机器人",
		taskName: "memory",
	}
	return generator, fake
}

// TestChatSummaryGeneratorBuildsBoundedPrompt 验证窗口、身份映射与 memory 档位。
func TestChatSummaryGeneratorBuildsBoundedPrompt(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "summary-generator.db")
	gdb, err := db.OpenAt(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	generator, fake := newSummaryGeneratorForTest(t)
	fake.response = &llm.ChatResponse{Content: "{\"summary\":\"新增摘要\"}"}
	base := time.Now().UTC().Truncate(time.Second)
	messages := []db.Message{
		{MessageID: "old", SessionID: "sess", Platform: "qq", UserID: "u1", UserNickname: "小明", ProcessedPlainText: strPtr2("旧消息"), Timestamp: base},
		{MessageID: "trigger-1", SessionID: "sess", Platform: "qq", UserID: "u1", UserNickname: "小明", ProcessedPlainText: strPtr2("计划去杭州"), Timestamp: base.Add(time.Second)},
		{MessageID: "trigger-2", SessionID: "sess", Platform: "qq", UserID: "u2", UserNickname: "小红", AccountID: strPtr2("u2"), ProcessedPlainText: strPtr2("已确认"), Timestamp: base.Add(2 * time.Second)},
		{MessageID: "after", SessionID: "sess", Platform: "qq", UserID: "u1", UserNickname: "小明", ProcessedPlainText: strPtr2("触发后消息"), Timestamp: base.Add(3 * time.Second)},
	}
	for i := range messages {
		require.NoError(t, gdb.Create(&messages[i]).Error)
	}

	endTime := base.Add(2 * time.Second)
	summary, err := generator.GenerateSummary(context.Background(), "sess", 3, endTime)
	require.NoError(t, err)
	assert.Equal(t, "新增摘要", summary)

	request := fake.lastRequest()
	require.NotNil(t, request)
	assert.Equal(t, "memory", fake.lastTaskName())
	content := request.Messages[0].Text()
	assert.Contains(t, content, "长期记忆增量提取器", "必须使用仓库中的增量摘要提示词")
	assert.Contains(t, content, "[U1]", "必须提供提示词要求的 [Un] 身份标记")
	assert.Contains(t, content, "计划去杭州")
	assert.Contains(t, content, "已确认")
	assert.Contains(t, content, "旧消息")
	assert.NotContains(t, content, "触发后消息", "触发时点之后落库的消息不得混入当前窗口")
}

// TestChatSummaryGeneratorNoIncrementAndFailures 验证空结果不写、坏结果报错。
func TestChatSummaryGeneratorNoIncrementAndFailures(t *testing.T) {
	cases := []struct {
		name       string
		response   *llm.ChatResponse
		modelError error
		wantBody   string
		wantErr    string
	}{
		{
			name:     "模型明确无增量",
			response: &llm.ChatResponse{Content: "{\"summary\":\"\",\"entities\":[],\"relations\":[],\"facts\":[]}"},
			wantBody: "",
		},
		{
			name:     "JSON 非法",
			response: &llm.ChatResponse{Content: "不是 JSON"},
			wantErr:  "解析",
		},
		{
			name:     "缺少 summary 字段",
			response: &llm.ChatResponse{Content: "{\"entities\":[]}"},
			wantErr:  "缺少 summary",
		},
		{
			name:       "模型调用失败",
			modelError: errors.New("模拟模型故障"),
			wantErr:    "调用摘要模型失败",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "summary-generator-"+tc.name+".db")
			gdb, err := db.OpenAt(dbPath)
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })

			generator, fake := newSummaryGeneratorForTest(t)
			fake.response = tc.response
			fake.err = tc.modelError
			require.NoError(t, gdb.Create(&db.Message{
				MessageID:          "m1",
				SessionID:          "sess",
				Platform:           "qq",
				UserID:             "u1",
				UserNickname:       "小明",
				ProcessedPlainText: strPtr2("一条消息"),
				Timestamp:          time.Now().UTC(),
			}).Error)

			body, err := generator.GenerateSummary(context.Background(), "sess", 1, time.Now().UTC())
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				assert.Empty(t, body)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantBody, body)
		})
	}
}

// TestChatSummaryGeneratorEmptyWindowSkipsModel 验证没有可用消息时不发起模型调用。
func TestChatSummaryGeneratorEmptyWindowSkipsModel(t *testing.T) {
	_, err := db.OpenAt(filepath.Join(t.TempDir(), "summary-generator-empty.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	generator, fake := newSummaryGeneratorForTest(t)
	body, err := generator.GenerateSummary(context.Background(), "missing", 3, time.Now().UTC())
	require.NoError(t, err)
	assert.Empty(t, body)
	assert.Equal(t, 0, fake.lastCallCount())
}

func strPtr2(value string) *string { return &value }
