package webui

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWebUIEnvCompatPrefersNewName 验证环境变量读取顺序：
// 新名优先；只有旧名时退回旧名；两个都没有时返回空串。
func TestWebUIEnvCompatPrefersNewName(t *testing.T) {
	cases := []struct {
		name      string
		newValue  string
		legacyVal string
		want      string
	}{
		{name: "新名优先", newValue: "new-token", legacyVal: "old-token", want: "new-token"},
		{name: "只有旧名时退回", legacyVal: "old-token", want: "old-token"},
		{name: "都没有时为空", want: ""},
		{name: "新名只有空白时退回旧名", newValue: "   ", legacyVal: "old-token", want: "old-token"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &envCompat{}
			t.Setenv(EnvWebUIToken, tc.newValue)
			t.Setenv(legacyEnvWebUIToken, tc.legacyVal)
			assert.Equal(t, tc.want, c.get(EnvWebUIToken, legacyEnvWebUIToken), "环境变量取值不符")
		})
	}

	// 包级入口同样遵循“新名优先”。
	t.Setenv(EnvWebUIToken, "pkg-token")
	require.Equal(t, "pkg-token", lookupEnv(EnvWebUIToken, legacyEnvWebUIToken))
}

// TestWebUIEnvCompatWarnsOnceOnLegacyName 验证命中旧环境变量时的告警行为：
// 至少产生一次可观察的告警，但同一个旧变量名只告警一次（不会每次调用都刷屏）。
func TestWebUIEnvCompatWarnsOnceOnLegacyName(t *testing.T) {
	c := &envCompat{}
	var (
		mu       sync.Mutex
		warnings []string
	)
	c.warnHook = func(legacy, replacement string) {
		mu.Lock()
		warnings = append(warnings, legacy+"->"+replacement)
		mu.Unlock()
	}

	t.Setenv(EnvWebUIToken, "")
	t.Setenv(legacyEnvWebUIToken, "old-token")

	// 连续多次读取旧变量：至少告警一次，但不会每次都刷屏。
	for i := 0; i < 5; i++ {
		require.Equal(t, "old-token", c.get(EnvWebUIToken, legacyEnvWebUIToken))
	}

	mu.Lock()
	got := append([]string(nil), warnings...)
	mu.Unlock()

	require.NotEmpty(t, got, "命中旧环境变量时必须产生可观察的告警")
	assert.Len(t, got, 1, "同一个旧变量名只应告警一次")
	assert.Equal(t, legacyEnvWebUIToken+"->"+EnvWebUIToken, got[0], "告警内容应说明新旧变量名")
}
