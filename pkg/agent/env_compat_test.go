package agent

// 环境变量兼容层的回归测试（env_compat.go）。
//
// 品牌改名后实例/资源目录的环境变量换成了 WZAI_*，
// 但旧名 MAIBOT_* 仍可能出现在用户的启动脚本与容器编排里 ——
// 所以旧名必须继续生效（否则老部署会**静默**用错根目录），
// 同时必须明确告诉用户「该改名了」，又不能每次调用都刷屏。
//
// 覆盖两件事：
//  1. 优先级：新名 > 旧名 > Options 里的字段；
//  2. 弃用告警：命中旧名时**可观察**（不静默），且**有上界**（不刷屏）。

import (
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/paths"
)

// captureWarnings 订阅日志广播，收集告警条目。
//
// 用日志订阅（而不是只读内部计数器）来断言「告警确实发出去了」：
// 订阅者看到的就是真实用户会看到的东西 ——
// 如果实现改成只更新内部计数而不写日志，这个断言就会失败。
func captureWarnings(t *testing.T) func() []logger.Entry {
	t.Helper()
	var mu sync.Mutex
	var entries []logger.Entry
	unsubscribe := logger.Subscribe(func(e logger.Entry) {
		mu.Lock()
		defer mu.Unlock()
		entries = append(entries, e)
	})
	t.Cleanup(unsubscribe)
	return func() []logger.Entry {
		mu.Lock()
		defer mu.Unlock()
		out := make([]logger.Entry, len(entries))
		copy(out, entries)
		return out
	}
}

// countDeprecationWarnings 数出与某个旧变量名相关的弃用告警条数。
func countDeprecationWarnings(entries []logger.Entry, legacyName string) int {
	n := 0
	for _, e := range entries {
		if e.Level != "WARNING" && e.Level != "WARN" {
			continue
		}
		if strings.Contains(e.Message, legacyName) && strings.Contains(e.Message, "弃用") {
			n++
		}
	}
	return n
}

// TestAgentEnvPrefersNewInstanceDir 验证实例目录的三级优先级：
// 新名 WZAI_INSTANCE_DIR > 旧名 MAIBOT_INSTANCE_DIR > Options.InstanceDir。
//
// 每一级都必须真正生效 —— 优先级写反了的后果是「用户明明改了名，
// 内核却还在用旧目录」，数据库与日志会落到意料之外的路径。
func TestAgentEnvPrefersNewInstanceDir(t *testing.T) {
	// 每个用例隔离：清掉告警记录与环境变量。
	t.Cleanup(resetLegacyEnvWarnings)

	t.Run("新名优先于旧名与选项", func(t *testing.T) {
		resetLegacyEnvWarnings()
		newDir := t.TempDir()
		legacyDir := t.TempDir()
		optionsDir := t.TempDir()

		t.Setenv(EnvInstanceDir, newDir)
		t.Setenv(legacyEnvInstanceDir, legacyDir)

		got, source := resolveInstanceDir(optionsDir)
		assert.Equal(t, newDir, got, "新环境变量必须优先于旧名与调用方选项")
		assert.Equal(t, sourceEnvNew, source, "来源应标记为新环境变量")
	})

	t.Run("只有旧名时退回旧名", func(t *testing.T) {
		resetLegacyEnvWarnings()
		legacyDir := t.TempDir()
		optionsDir := t.TempDir()

		t.Setenv(EnvInstanceDir, "")
		t.Setenv(legacyEnvInstanceDir, legacyDir)

		got, source := resolveInstanceDir(optionsDir)
		assert.Equal(t, legacyDir, got, "只有旧名时应退回旧名（向后兼容）")
		assert.Equal(t, sourceEnvLegacy, source, "来源应标记为旧（弃用）环境变量")
	})

	t.Run("两个环境变量都没有时回落到选项", func(t *testing.T) {
		resetLegacyEnvWarnings()
		optionsDir := t.TempDir()

		t.Setenv(EnvInstanceDir, "")
		t.Setenv(legacyEnvInstanceDir, "")

		got, source := resolveInstanceDir(optionsDir)
		assert.Equal(t, optionsDir, got, "两个环境变量都没有时应回落到 Options.InstanceDir")
		assert.Equal(t, sourceOptions, source, "来源应标记为调用方选项")
	})

	t.Run("都没有时为空目录", func(t *testing.T) {
		resetLegacyEnvWarnings()
		t.Setenv(EnvInstanceDir, "")
		t.Setenv(legacyEnvInstanceDir, "")

		got, source := resolveInstanceDir("")
		assert.Empty(t, got, "没有任何来源时应返回空目录")
		assert.Equal(t, sourceNone, source)
	})

	t.Run("资源目录同样遵循三级优先", func(t *testing.T) {
		resetLegacyEnvWarnings()
		newDir := t.TempDir()
		legacyDir := t.TempDir()
		optionsDir := t.TempDir()

		t.Setenv(EnvResourceDir, newDir)
		t.Setenv(legacyEnvResourceDir, legacyDir)
		got, source := resolveResourceDir(optionsDir)
		assert.Equal(t, newDir, got)
		assert.Equal(t, sourceEnvNew, source)

		t.Setenv(EnvResourceDir, "")
		got, source = resolveResourceDir(optionsDir)
		assert.Equal(t, legacyDir, got, "只有旧名时应退回旧名")
		assert.Equal(t, sourceEnvLegacy, source)

		t.Setenv(legacyEnvResourceDir, "")
		got, source = resolveResourceDir(optionsDir)
		assert.Equal(t, optionsDir, got, "都没有时应回落到 Options.ResourceDir")
		assert.Equal(t, sourceOptions, source)
	})

	t.Run("prepareInstanceDir 把生效目录写进 paths 真正读的变量", func(t *testing.T) {
		resetLegacyEnvWarnings()
		dir := t.TempDir()
		t.Setenv(EnvInstanceDir, "")
		t.Setenv(legacyEnvInstanceDir, "")

		require.NoError(t, prepareInstanceDir(dir))

		// paths 读的是 paths.InstanceDirectoryEnv（改名过渡期可能仍是旧名），
		// 无论它指向哪个名字，都必须拿到生效目录 ——
		// 否则 paths 会用错根目录（数据库落到别处，且没有任何报错）。
		pathsValue := os.Getenv(paths.InstanceDirectoryEnv)
		assert.Equal(t, dir, pathsValue,
			"paths 实际读取的环境变量(%s) 必须等于生效目录", paths.InstanceDirectoryEnv)
	})
}

// TestLegacyEnvNameIsReportedNotSilent 验证命中旧环境变量名时
// 弃用告警**确实发出去了**（不能静默），而且**不会每次调用都刷屏**
// （告警次数必须有上界）。
//
// 静默是最糟的失败方式：用户不知道自己在用弃用名，
// 等哪天别名被彻底删除时，部署突然坏掉，而事前毫无线索。
// 但反过来每次调用都打一条，又会把日志刷满，真正的告警被淹没。
// 所以要的是「至少一次、且有上界」。
func TestLegacyEnvNameIsReportedNotSilent(t *testing.T) {
	t.Cleanup(resetLegacyEnvWarnings)
	resetLegacyEnvWarnings()

	entries := captureWarnings(t)
	legacyDir := t.TempDir()
	t.Setenv(EnvInstanceDir, "")
	t.Setenv(legacyEnvInstanceDir, legacyDir)

	// 连续多次命中旧名。
	const calls = 20
	for i := 0; i < calls; i++ {
		got, source := resolveInstanceDir(t.TempDir())
		require.Equal(t, legacyDir, got, "旧名仍然必须生效")
		require.Equal(t, sourceEnvLegacy, source)
	}

	logged := countDeprecationWarnings(entries(), legacyEnvInstanceDir)
	assert.GreaterOrEqual(t, logged, 1,
		"命中旧环境变量名时必须至少有一次可观察的弃用告警（不能静默）")
	assert.LessOrEqual(t, logged, 3,
		"弃用告警必须有上界，不能每次调用都刷屏（实际 %d 条 / %d 次调用）", logged, calls)

	// 内部记录的告警次数同样必须有界。
	count := legacyEnvWarningCount(legacyEnvInstanceDir)
	assert.GreaterOrEqual(t, count, 1, "必须记录到弃用告警")
	assert.LessOrEqual(t, count, 3, "弃用告警次数必须有上界（实际 %d）", count)

	// 新名命中时**不应**产生弃用告警（用户已经改好了，不该再提醒）。
	resetLegacyEnvWarnings()
	before := len(entries())
	t.Setenv(EnvInstanceDir, t.TempDir())
	_, source := resolveInstanceDir(t.TempDir())
	require.Equal(t, sourceEnvNew, source)
	assert.Equal(t, before, len(entries()),
		"命中新环境变量名时不应产生弃用告警")
}
