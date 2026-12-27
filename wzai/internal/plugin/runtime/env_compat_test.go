package runtime

// 插件 IPC 环境变量更名的向后兼容测试。
//
// 变量名从 `MAIBOT_` 改成 `WZAI_`，但**旧名仍然可读** ——
// 用户的启动脚本、容器编排、以及**已经写好的第三方插件**都还在用旧名，
// 升级不能把它们一次打断。
//
// 这里钉住三件事：
//   - 读：新名**优先**，只有旧名时**兜底**；
//   - 注入：宿主给子进程**新旧两套都注入**（旧插件继续可用）；
//   - 命中旧名时**有告警**，但**不刷屏**。

import (
	"io"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// captureStderr 捕获 fn 写到 stderr 的内容。
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stderr
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stderr = w
	defer func() { os.Stderr = orig }()

	fn()
	require.NoError(t, w.Close())
	data, err := io.ReadAll(r)
	require.NoError(t, err)
	return string(data)
}

// TestPluginEnvCompatPrefersNewNameAndFallsBackToOld 验证新名优先、旧名兜底、注入两套。
func TestPluginEnvCompatPrefersNewNameAndFallsBackToOld(t *testing.T) {
	t.Run("新名优先", func(t *testing.T) {
		t.Setenv(EnvSessionToken, "new-token")
		t.Setenv(legacyEnvSessionToken, "old-token")
		assert.Equal(t, "new-token", LookupEnv(EnvSessionToken))
	})

	t.Run("只有旧名时兜底", func(t *testing.T) {
		t.Setenv(EnvSessionToken, "")
		t.Setenv(legacyEnvSessionToken, "old-token")
		assert.Equal(t, "old-token", LookupEnv(EnvSessionToken))
	})

	t.Run("两个都没有时为空", func(t *testing.T) {
		t.Setenv(EnvSessionToken, "")
		t.Setenv(legacyEnvSessionToken, "")
		assert.Empty(t, LookupEnv(EnvSessionToken))
	})

	t.Run("注入时新旧两套都有", func(t *testing.T) {
		env := appendEnvWithLegacy(nil, EnvSessionToken, "tok-123")
		joined := strings.Join(env, "\n")
		assert.Contains(t, joined, EnvSessionToken+"=tok-123", "应注入新名")
		assert.Contains(t, joined, legacyEnvSessionToken+"=tok-123",
			"应同时注入旧名 —— 否则没升级的插件读不到")
	})

	t.Run("ConfigEnvMap 新旧两套都有", func(t *testing.T) {
		m := &PluginRuntimeManager{}
		out := m.ConfigEnvMap(GroupBuiltin, []string{"d1"}, "v1", "sdk1", false)
		assert.Equal(t, "sdk1", out[EnvSDKVersion])
		assert.Equal(t, "sdk1", out[legacyEnvSDKVersion],
			"ConfigEnvMap 也应同时给出旧名")
	})
}

// TestPluginEnvCompatWarnsOnceOnLegacyName 验证旧名告警只打一次（不刷屏）。
func TestPluginEnvCompatWarnsOnceOnLegacyName(t *testing.T) {
	// 用一个本文件独有的名字，避免与别的用例共享去重记录。
	const (
		newName    = "WZAI_TEST_ONCE"
		legacyName = "MAIBOT_TEST_ONCE"
	)
	legacyEnvAliases[newName] = legacyName
	defer delete(legacyEnvAliases, newName)

	out := captureStderr(t, func() {
		for i := 0; i < 5; i++ {
			warnLegacyEnv(newName, legacyName)
		}
	})

	assert.Equal(t, 1, strings.Count(out, legacyName),
		"同一个旧环境变量名只应告警一次")
	assert.Contains(t, out, newName, "告警里应指明新名字")
	assert.Contains(t, out, "弃用", "告警里应写明这是弃用")
}
