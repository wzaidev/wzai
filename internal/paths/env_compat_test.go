package paths

// 环境变量更名的向后兼容测试。
//
// 实例目录 / 资源目录的环境变量从旧名改成了新名（去掉旧品牌字样），
// 但**旧名仍然可读** —— 已部署的实例不能因为升级就立刻起不来。
//
// 这里钉住三件事：
//   - 新名**优先**；
//   - 只有旧名时**兜底**；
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

// TestResolveDirEnvPrefersNewNameAndFallsBackToOld 验证新名优先、旧名兜底。
func TestResolveDirEnvPrefersNewNameAndFallsBackToOld(t *testing.T) {
	const (
		newName    = "WZAI_TEST_DIR"
		legacyName = "MAIBOT_TEST_DIR"
	)

	t.Run("新名优先", func(t *testing.T) {
		t.Setenv(newName, "/new")
		t.Setenv(legacyName, "/old")
		value, legacy := resolveDirEnv(newName, legacyName)
		assert.Equal(t, "/new", value)
		assert.False(t, legacy, "命中新名时不应标记为旧名")
	})

	t.Run("只有旧名时兜底", func(t *testing.T) {
		t.Setenv(newName, "")
		t.Setenv(legacyName, "/old")
		value, legacy := resolveDirEnv(newName, legacyName)
		assert.Equal(t, "/old", value)
		assert.True(t, legacy, "命中旧名必须被标记（以便告警）")
	})

	t.Run("两个都没有时为空", func(t *testing.T) {
		t.Setenv(newName, "")
		t.Setenv(legacyName, "")
		value, legacy := resolveDirEnv(newName, legacyName)
		assert.Empty(t, value)
		assert.False(t, legacy)
	})

	t.Run("空白视同未设置", func(t *testing.T) {
		t.Setenv(newName, "   ")
		t.Setenv(legacyName, "")
		value, _ := resolveDirEnv(newName, legacyName)
		assert.Empty(t, value, "纯空白应当视同未设置")
	})
}

// TestLegacyEnvNameWarnsOnlyOnce 验证旧名告警只打一次（不刷屏）。
func TestLegacyEnvNameWarnsOnlyOnce(t *testing.T) {
	// 用一个本文件独有的名字，避免与别的用例共享去重记录。
	const (
		newName    = "WZAI_TEST_ONCE"
		legacyName = "MAIBOT_TEST_ONCE"
	)

	out := captureStderr(t, func() {
		for i := 0; i < 5; i++ {
			logLegacyEnv(newName, legacyName)
		}
	})

	assert.Equal(t, 1, strings.Count(out, legacyName),
		"同一个旧环境变量名只应告警一次")
	assert.Contains(t, out, newName, "告警里应指明新名字")
	assert.Contains(t, out, "弃用", "告警里应写明这是弃用")
}
