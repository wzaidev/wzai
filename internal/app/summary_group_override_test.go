package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/llm"
)

func TestChatSummaryGeneratorUsesGroupOverrideAndDefault(t *testing.T) {
	type capture struct {
		mu    sync.Mutex
		auth  []string
		model []string
		calls int
	}
	mkServer := func(c *capture, summary string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			model, _ := body["model"].(string)
			c.mu.Lock()
			c.calls++
			c.auth = append(c.auth, r.Header.Get("Authorization"))
			c.model = append(c.model, model)
			c.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			payload, _ := json.Marshal(map[string]any{
				"id": "resp", "model": model,
				"choices": []map[string]any{{"index": 0, "message": map[string]any{"role": "assistant", "content": `{"summary":"` + summary + `"}`}, "finish_reason": "stop"}},
				"usage":   map[string]any{"total_tokens": 1},
			})
			_, _ = w.Write(payload)
		}))
	}
	groupCap, defaultCap := &capture{}, &capture{}
	groupSrv := mkServer(groupCap, "群模型摘要")
	defer groupSrv.Close()
	defaultSrv := mkServer(defaultCap, "默认摘要")
	defer defaultSrv.Close()

	modelCfg := &config.ModelConfig{
		APIProviders: []config.APIProvider{{
			Name: "default-provider", BaseURL: defaultSrv.URL, APIKey: "default-key",
			ClientType: "openai", AuthType: config.AuthBearer, MaxRetry: 1, Timeout: 5,
		}},
		Models: []config.ModelInfo{{
			Name: "m1", ModelType: "llm", ModelIdentifier: "default-model", APIProvider: "default-provider",
		}},
		ModelTaskConfig: config.ModelTaskConfig{
			Memory: config.TaskConfig{ModelList: []string{"m1"}, SelectionStrategy: "sequential"},
		},
	}
	mgr := llm.NewManager(modelCfg)
	generator := &chatSummaryGenerator{
		llm:      mgr,
		prompts:  newChatSummaryPromptManagerForTest(t),
		botName:  "测试机器人",
		taskName: "memory",
	}

	gdb, err := db.OpenAt(filepath.Join(t.TempDir(), "summary-override.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	now := time.Now().UTC().Truncate(time.Second)
	require.NoError(t, gdb.Create(&db.Message{
		MessageID: "m1", SessionID: "sess-g", Platform: "qq", UserID: "u1",
		UserNickname: "小明", ProcessedPlainText: strPtr2("你好"), Timestamp: now,
	}).Error)

	// With group override -> hits the group provider/base_url/key/model.
	groupCtx := llm.WithModelOverride(context.Background(), llm.ModelOverride{
		Provider: "group-provider", BaseURL: groupSrv.URL, Model: "group-model", APIKey: "group-key",
	})
	summary, err := generator.GenerateSummary(groupCtx, "sess-g", 1, now.Add(time.Second))
	require.NoError(t, err)
	assert.Equal(t, "群模型摘要", summary)
	groupCap.mu.Lock()
	assert.Equal(t, 1, groupCap.calls)
	assert.Equal(t, "Bearer group-key", groupCap.auth[0])
	assert.Equal(t, "group-model", groupCap.model[0])
	assert.Equal(t, 0, defaultCap.calls, "group override must not hit default provider")
	groupCap.mu.Unlock()

	// Without override -> default provider/key/model (behavior unchanged).
	summary, err = generator.GenerateSummary(context.Background(), "sess-g", 1, now.Add(time.Second))
	require.NoError(t, err)
	assert.Equal(t, "默认摘要", summary)
	defaultCap.mu.Lock()
	assert.Equal(t, 1, defaultCap.calls)
	assert.Equal(t, "Bearer default-key", defaultCap.auth[0])
	assert.Equal(t, "default-model", defaultCap.model[0])
	assert.Equal(t, 1, groupCap.calls)
	defaultCap.mu.Unlock()
}
