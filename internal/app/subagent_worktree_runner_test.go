package app

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/llm"
)

// worktreeFakeModel 按脚本返回模型响应，驱动子代理先调工具再给结论。
type worktreeFakeModel struct {
	server    *httptest.Server
	calls     atomic.Int64
	mu        sync.Mutex
	responses []string
}

func newWorktreeFakeModel(t *testing.T, responses []string) *worktreeFakeModel {
	t.Helper()
	model := &worktreeFakeModel{responses: responses}
	model.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		idx := int(model.calls.Add(1)) - 1
		model.mu.Lock()
		body := ""
		switch {
		case idx < len(model.responses):
			body = model.responses[idx]
		case len(model.responses) > 0:
			body = model.responses[len(model.responses)-1]
		}
		model.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(model.server.Close)
	return model
}

func worktreeToolCallResponse(name, args string) string {
	return fmt.Sprintf(`{"id":"chatcmpl-worktree","object":"chat.completion","created":1,"model":"m1",`+
		`"choices":[{"index":0,"message":{"role":"assistant","content":"",`+
		`"tool_calls":[{"id":"call-1","type":"function","function":{"name":%q,"arguments":%q}}]},`+
		`"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`,
		name, args)
}

func worktreeTextResponse(text string) string {
	return fmt.Sprintf(`{"id":"chatcmpl-worktree-final","object":"chat.completion","created":2,"model":"m1",`+
		`"choices":[{"index":0,"message":{"role":"assistant","content":%q},"finish_reason":"stop"}],`+
		`"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`, text)
}

// TestSubagentRunnerUsesIsolatedComputerTools 验证 worktree 会话真的替换电脑工具。
func TestSubagentRunnerUsesIsolatedComputerTools(t *testing.T) {
	parent := newSubagentWorktreeRepo(t)
	w := newWorktreeWiring(t, parent, true)
	controller := w.subagentWorktreeIsolation()
	require.NotNil(t, controller)

	model := newWorktreeFakeModel(t, []string{
		worktreeToolCallResponse("write_file", `{"path":"runner-isolated.txt","content":"subagent runner work\n"}`),
		worktreeTextResponse("已写入隔离工作区"),
	})
	store := t.TempDir()
	controller.storeRoot = store
	modelCfg := &config.ModelConfig{
		APIProviders: []config.APIProvider{{
			Name: "p1", BaseURL: model.server.URL, APIKey: "k",
			AuthType: config.AuthNone, MaxRetry: 1, Timeout: 5,
		}},
		Models: []config.ModelInfo{{Name: "m1", ModelType: "llm", APIProvider: "p1"}},
		ModelTaskConfig: config.ModelTaskConfig{
			Utils: config.TaskConfig{ModelList: []string{"m1"}, SelectionStrategy: "sequential"},
		},
	}

	runner := makeSubagentRunner(llm.NewManager(modelCfg), []llm.ToolOption{{Name: "write_file"}}, subagentEnv{
		sessionID:     "worktree-runner",
		computerTools: nil,
		approver:      subagentNonInteractiveApprover{},
		policy:        nil,
		worktree:      controller,
	}, nil)

	outcome, err := runner.Run(context.Background(), "写入文件", []string{"write_file"})
	require.NoError(t, err)
	entries, readDirErr := os.ReadDir(store)
	require.NoError(t, readDirErr)
	for _, entry := range entries {
		workspace := filepath.Join(store, entry.Name(), "workspace")
		assert.FileExists(t, filepath.Join(workspace, "runner-isolated.txt"))
		status := strings.TrimSpace(gitCommand(t, workspace, "status", "--porcelain", "--untracked-files=normal"))
		t.Logf("worktree %s status=%q", workspace, status)
	}
	t.Logf("worktree runner outcome=%+v", outcome)
	assert.Equal(t, int64(2), model.calls.Load(), "模型应先看到 write_file 成功，再输出结论")
	assert.Contains(t, outcome.Conclusion, "已写入隔离工作区")
	assert.Contains(t, outcome.Conclusion, "changes.patch", "未提交工作必须通过补丁语义回传")

	// 从回传说明里取出保留的 worktree 路径，确认文件确实只在隔离目录。
	const marker = "保留 worktree："
	start := strings.Index(outcome.Conclusion, marker)
	require.GreaterOrEqual(t, start, 0, "结论应包含 worktree 回传说明")
	remainder := outcome.Conclusion[start+len(marker):]
	end := strings.IndexAny(remainder, "；\n")
	require.GreaterOrEqual(t, end, 0, "结论应包含完整 worktree 路径")
	worktreePath := strings.TrimSpace(remainder[:end])
	assert.FileExists(t, filepath.Join(worktreePath, "runner-isolated.txt"))
	_, statErr := os.Stat(filepath.Join(parent, "runner-isolated.txt"))
	assert.True(t, os.IsNotExist(statErr), "文件不得写入主工作区")
	assert.Empty(t, strings.TrimSpace(gitCommand(t, parent, "status", "--porcelain", "--untracked-files=normal")))
}
