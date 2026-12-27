package serviceconfig

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeConfigFile 把内容写进插件配置文件，返回文件路径。
func writeConfigFile(t *testing.T, cwd, content string) string {
	t.Helper()
	dir := filepath.Join(cwd, "config", "demo")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	path := filepath.Join(dir, "base.json")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	return path
}

// TestReloadDoesNotApplyInvalidConfig 确认：磁盘上的配置变成非法内容时，
// 热加载必须保留上一份有效配置并报错，绝不能回落到默认值（那等于在运行
// 中悄悄重置了机器人的配置）。
func TestReloadDoesNotApplyInvalidConfig(t *testing.T) {
	cases := []struct {
		name string
		// bad 是写进磁盘的非法内容。
		bad string
		// wantErrIn 是期望出现在错误信息里的关键词。
		wantErrIn string
	}{
		{name: "JSON 语法错误", bad: `{not json`, wantErrIn: "invalid JSON"},
		{name: "顶层不是对象", bad: `[1,2,3]`, wantErrIn: "invalid JSON"},
		{name: "布尔值写成字符串", bad: `{"enabled": "yes"}`, wantErrIn: "enabled"},
		{name: "数字写成字符串", bad: `{"port": "9090"}`, wantErrIn: "port"},
		{name: "嵌套字段类型错误", bad: `{"nested": {"deep": "str"}}`, wantErrIn: "nested.deep"},
		{name: "数组写成对象", bad: `{"tags": {"a": 1}}`, wantErrIn: "tags"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, cwd := newTestService(t)
			defaults := map[string]any{
				"enabled": true,
				"port":    8080,
				"name":    "default-name",
				"tags":    []any{"a"},
				"nested":  map[string]any{"deep": 1},
			}
			_, err := svc.RegisterConfig("demo", "base", defaults)
			require.NoError(t, err)

			// 先把配置改成与默认值不同的值：这样"保留旧值"和"回落默认值"
			// 就能被区分开。
			live := map[string]any{
				"enabled": false,
				"port":    9090,
				"name":    "live-name",
				"tags":    []any{"b"},
				"nested":  map[string]any{"deep": 2},
			}
			require.NoError(t, svc.UpdateConfig("demo", "base", live))

			var notified atomic.Int64
			svc.OnConfigChange("demo", "base", func(map[string]any) {
				notified.Add(1)
			})

			path := writeConfigFile(t, cwd, tc.bad)

			// 热加载必须报错。
			err = svc.reloadFile(path)
			require.Error(t, err, "非法配置必须报错")
			assert.Contains(t, err.Error(), tc.wantErrIn,
				"错误信息必须指出出错的位置，实际得到 %q", err.Error())
			assert.Contains(t, err.Error(), "base.json", "错误信息必须指出是哪个文件")

			// 失败原因必须能被上层看到，不能被静默吞掉。
			last := svc.LastError()
			require.Error(t, last, "热加载失败必须可通过 LastError() 读到")
			assert.Contains(t, last.Error(), tc.wantErrIn)

			// 内存里的配置必须原封不动：既不能变成默认值，也不能半新半旧。
			got, ok := svc.GetConfig("demo", "base")
			require.True(t, ok)
			assert.Equal(t, live, got,
				"非法配置的 reload 必须保留上一份有效配置")

			// 配置没变就不该通知订阅者。
			assert.Zero(t, notified.Load(), "配置未生效时不应通知订阅者")

			// 把文件修好之后，热加载必须恢复工作并清除错误。
			require.NoError(t, os.WriteFile(path, []byte(`{"port": 7070}`), 0o644))
			require.NoError(t, svc.reloadFile(path))
			assert.NoError(t, svc.LastError(), "文件修好后错误必须被清除")
			got, ok = svc.GetConfig("demo", "base")
			require.True(t, ok)
			assert.Equal(t, float64(7070), got["port"])
		})
	}
}

// TestReloadIsAtomicForSubsections 确认：一次 reload 要么整体生效，要么整体
// 不生效——绝不会出现"新文件的一部分 + 旧文件的另一部分"这种半截状态。
func TestReloadIsAtomicForSubsections(t *testing.T) {
	svc, cwd := newTestService(t)
	defaults := map[string]any{
		"db":  map[string]any{"host": "old-host", "port": 5432},
		"llm": map[string]any{"model": "old-model"},
		"top": "old-top",
	}
	_, err := svc.RegisterConfig("demo", "base", defaults)
	require.NoError(t, err)

	oldState := map[string]any{
		"db":  map[string]any{"host": "old-host", "port": float64(5432)},
		"llm": map[string]any{"model": "old-model"},
		"top": "old-top",
	}

	// 一个字段类型不对的"新配置"：db/llm/top 全是新值，只有 llm.model
	// 类型错了。这次 reload 必须整体被拒——db 与 top 也不能跟着生效。
	path := writeConfigFile(t, cwd, `{"db":{"host":"new-host","port":6432},"llm":{"model":123},"top":"new-top"}`)
	err = svc.reloadFile(path)
	require.Error(t, err, "含非法类型的配置必须整体被拒")
	assert.Contains(t, err.Error(), "llm.model")

	got, ok := svc.GetConfig("demo", "base")
	require.True(t, ok)
	assert.Equal(t, toJSONNumbers(t, oldState), toJSONNumbers(t, got),
		"reload 失败时不能出现新文件与旧文件混搭的半截状态")

	// 反过来：所有分段都合法时，所有分段必须一起生效。
	path = writeConfigFile(t, cwd, `{"db":{"host":"new-host","port":6432},"llm":{"model":"new-model"},"top":"new-top"}`)
	require.NoError(t, svc.reloadFile(path))

	got, ok = svc.GetConfig("demo", "base")
	require.True(t, ok)
	newState := map[string]any{
		"db":  map[string]any{"host": "new-host", "port": float64(6432)},
		"llm": map[string]any{"model": "new-model"},
		"top": "new-top",
	}
	assert.Equal(t, toJSONNumbers(t, newState), toJSONNumbers(t, got),
		"所有分段都合法时必须一起生效")

	// 连续多次 reload 之间也必须保持一致：不能出现某次读到了半截数据。
	for i := 0; i < 20; i++ {
		content := `{"db":{"host":"h` + string(rune('a'+i%26)) + `","port":6432},"llm":{"model":"new-model"},"top":"new-top"}`
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
		require.NoError(t, svc.reloadFile(path))

		got, ok := svc.GetConfig("demo", "base")
		require.True(t, ok)
		db, isMap := got["db"].(map[string]any)
		require.True(t, isMap, "db 必须是完整的对象，不能是半截数据")
		assert.Equal(t, float64(6432), db["port"], "同一份配置里的字段必须来自同一次写入")
		assert.True(t, strings.HasPrefix(db["host"].(string), "h"),
			"host 必须来自本次写入的值")
		assert.Equal(t, "new-model", got["llm"].(map[string]any)["model"])
	}
}
