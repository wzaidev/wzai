package webui_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wzai/wzai/service/webui"
)

type healthEnvelope struct {
	Code int            `json:"code"`
	Data map[string]any `json:"data"`
}

func getHealth(t *testing.T, svc *webui.Service) healthEnvelope {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	rec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	var env healthEnvelope
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
	require.Equal(t, webui.CodeOK, env.Code)
	return env
}

func TestHealthEndpointBaseWithoutBridge(t *testing.T) {
	svc := webui.New(nil, nil)
	env := getHealth(t, svc)
	assert.Equal(t, true, env.Data["ok"])
	assert.NotNil(t, env.Data["time"])
	assert.NotContains(t, env.Data, "human")
}

func TestHealthEndpointMergesBridgeHealth(t *testing.T) {
	svc := webui.New(nil, nil)
	svc.Bridge = &webui.RuntimeBridge{
		Health: func() map[string]any {
			return map[string]any{
				"ok":       false, // 保留字段不可被桥接覆盖
				"human":    map[string]any{"loaded": true, "running": true, "status": "running"},
				"adapters": 2,
				"webui":    map[string]any{"enabled": true},
			}
		},
	}
	env := getHealth(t, svc)
	assert.Equal(t, true, env.Data["ok"], "ok 字段不能被桥接覆盖")
	assert.NotNil(t, env.Data["time"])
	human, ok := env.Data["human"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, true, human["running"])
	assert.Equal(t, float64(2), env.Data["adapters"])
	webuiInfo, ok := env.Data["webui"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, true, webuiInfo["enabled"])
}
