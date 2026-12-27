package serviceconfig

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newTestService 创建一个不启动监听器的配置服务（便于直接调用内部方法）。
func newTestService(t *testing.T) (*Service, string) {
	t.Helper()
	cwd := t.TempDir()
	svc := New(cwd)
	return svc, cwd
}

func TestRegisterConfigMergesDefaults(t *testing.T) {
	cases := []struct {
		name     string
		defaults map[string]any
		existing string // 磁盘上已有的 JSON；为空表示不存在
		want     map[string]any
	}{
		{
			name:     "默认值写入磁盘",
			defaults: map[string]any{"enabled": true, "port": 8080},
			want:     map[string]any{"enabled": true, "port": 8080},
		},
		{
			name:     "磁盘值覆盖默认值",
			defaults: map[string]any{"enabled": true, "port": 8080},
			existing: `{"port": 9090}`,
			want:     map[string]any{"enabled": true, "port": float64(9090)},
		},
		{
			name:     "空默认值",
			defaults: map[string]any{},
			existing: `{"a":1}`,
			want:     map[string]any{"a": float64(1)},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, cwd := newTestService(t)
			if tc.existing != "" {
				dir := filepath.Join(cwd, "config", "demo")
				require.NoError(t, os.MkdirAll(dir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "base.json"), []byte(tc.existing), 0o644))
			}
			got, err := svc.RegisterConfig("demo", "base", tc.defaults)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)

			// 磁盘内容必须与返回结果一致（原子写）；JSON 里的数字统一是 float64。
			raw, err := os.ReadFile(filepath.Join(cwd, "config", "demo", "base.json"))
			require.NoError(t, err)
			var onDisk map[string]any
			require.NoError(t, json.Unmarshal(raw, &onDisk))
			assert.Equal(t, toJSONNumbers(t, tc.want), onDisk)
		})
	}
}

// toJSONNumbers 把 map 里的数值统一转成 JSON 解析后的 float64，便于比较
// 内存态与磁盘态。
func toJSONNumbers(t *testing.T, m map[string]any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(m)
	require.NoError(t, err)
	var out map[string]any
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

func TestRegisterConfigRejectsInvalidNames(t *testing.T) {
	cases := []struct {
		name   string
		plugin string
		cfg    string
	}{
		{name: "路径穿越", plugin: "../evil", cfg: "base"},
		{name: "分隔符", plugin: "demo", cfg: "sub/base"},
		{name: "反斜杠", plugin: `demo\sub`, cfg: "base"},
		{name: "空插件名", plugin: "", cfg: "base"},
		{name: "空配置名", plugin: "demo", cfg: ""},
		{name: "当前目录", plugin: ".", cfg: "base"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, cwd := newTestService(t)
			_, err := svc.RegisterConfig(tc.plugin, tc.cfg, map[string]any{"a": 1})
			require.Error(t, err)
			// 不允许在配置根目录之外留下任何文件。
			_, err = os.Stat(filepath.Join(cwd, "evil"))
			assert.True(t, os.IsNotExist(err))
		})
	}
}

func TestRegisterConfigRejectsInvalidJSONOnDisk(t *testing.T) {
	svc, cwd := newTestService(t)
	dir := filepath.Join(cwd, "config", "demo")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	path := filepath.Join(dir, "base.json")
	require.NoError(t, os.WriteFile(path, []byte("{not json"), 0o644))

	_, err := svc.RegisterConfig("demo", "base", map[string]any{"a": 1})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid JSON")

	// 损坏的文件不能被默认值覆盖。
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "{not json", string(raw))
}

func TestRegisterConfigIsIdempotent(t *testing.T) {
	svc, _ := newTestService(t)
	first, err := svc.RegisterConfig("demo", "base", map[string]any{"a": 1})
	require.NoError(t, err)
	second, err := svc.RegisterConfig("demo", "base", map[string]any{"a": 2})
	require.NoError(t, err)
	assert.Equal(t, first, second)

	refs := svc.ListConfigs()
	assert.Equal(t, []ConfigRef{{"demo", "base"}}, refs)
}

func TestGetConfigReturnsCopy(t *testing.T) {
	svc, _ := newTestService(t)
	_, err := svc.RegisterConfig("demo", "base", map[string]any{"a": 1})
	require.NoError(t, err)

	got, ok := svc.GetConfig("demo", "base")
	require.True(t, ok)
	got["a"] = 999
	got["nested"] = "x"

	again, ok := svc.GetConfig("demo", "base")
	require.True(t, ok)
	assert.Equal(t, 1, again["a"])
	assert.NotContains(t, again, "nested")
}

func TestUpdateConfigPersistsAndNotifies(t *testing.T) {
	svc, cwd := newTestService(t)
	_, err := svc.RegisterConfig("demo", "base", map[string]any{"a": 1})
	require.NoError(t, err)

	var mu sync.Mutex
	var seen []map[string]any
	unsub := svc.OnConfigChange("demo", "base", func(data map[string]any) {
		mu.Lock()
		seen = append(seen, data)
		mu.Unlock()
	})
	defer unsub()

	require.NoError(t, svc.UpdateConfig("demo", "base", map[string]any{"b": 2}))

	raw, err := os.ReadFile(filepath.Join(cwd, "config", "demo", "base.json"))
	require.NoError(t, err)
	var onDisk map[string]any
	require.NoError(t, json.Unmarshal(raw, &onDisk))
	assert.Equal(t, float64(2), onDisk["b"])

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, seen, 1)
	assert.Equal(t, 2, seen[0]["b"])
}

func TestUpdateConfigUnknownConfigFails(t *testing.T) {
	svc, _ := newTestService(t)
	err := svc.UpdateConfig("demo", "missing", map[string]any{"a": 1})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not registered")
}

func TestOnConfigChangeUnsubscribeStopsCallbacks(t *testing.T) {
	svc, _ := newTestService(t)
	_, err := svc.RegisterConfig("demo", "base", map[string]any{"a": 1})
	require.NoError(t, err)

	var count int
	unsub := svc.OnConfigChange("demo", "base", func(map[string]any) { count++ })
	require.NoError(t, svc.UpdateConfig("demo", "base", map[string]any{"a": 2}))
	unsub()
	require.NoError(t, svc.UpdateConfig("demo", "base", map[string]any{"a": 3}))
	assert.Equal(t, 1, count)
}

func TestOnConfigChangeUnsubscribeKeepsOtherSubscribers(t *testing.T) {
	// 同一个函数字面量产生的两个闭包，函数指针相同；退订其中一个不能
	// 误删另一个。
	svc, _ := newTestService(t)
	_, err := svc.RegisterConfig("demo", "base", map[string]any{"a": 1})
	require.NoError(t, err)

	var first, second int
	unsubFirst := svc.OnConfigChange("demo", "base", func(map[string]any) { first++ })
	svc.OnConfigChange("demo", "base", func(map[string]any) { second++ })
	unsubFirst()

	require.NoError(t, svc.UpdateConfig("demo", "base", map[string]any{"a": 2}))
	assert.Equal(t, 0, first)
	assert.Equal(t, 1, second)
}

func TestReloadFileAppliesDiskChanges(t *testing.T) {
	svc, cwd := newTestService(t)
	_, err := svc.RegisterConfig("demo", "base", map[string]any{"a": 1, "b": 2})
	require.NoError(t, err)

	var mu sync.Mutex
	var notified int
	svc.OnConfigChange("demo", "base", func(map[string]any) {
		mu.Lock()
		notified++
		mu.Unlock()
	})

	path := filepath.Join(cwd, "config", "demo", "base.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"a": 10}`), 0o644))
	svc.reloadFile(path)

	got, ok := svc.GetConfig("demo", "base")
	require.True(t, ok)
	assert.Equal(t, float64(10), got["a"])
	// 磁盘上删除的键回落到默认值，而不是残留旧值。
	assert.Equal(t, 2, got["b"])

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, 1, notified)
}

func TestReloadFileKeepsOldValueOnInvalidJSON(t *testing.T) {
	svc, cwd := newTestService(t)
	_, err := svc.RegisterConfig("demo", "base", map[string]any{"a": 1})
	require.NoError(t, err)

	path := filepath.Join(cwd, "config", "demo", "base.json")
	require.NoError(t, os.WriteFile(path, []byte("broken"), 0o644))
	svc.reloadFile(path)

	got, ok := svc.GetConfig("demo", "base")
	require.True(t, ok)
	assert.Equal(t, 1, got["a"])
}

func TestPersistDataIsAtomic(t *testing.T) {
	svc, cwd := newTestService(t)
	dir := filepath.Join(cwd, "config", "demo")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	path := filepath.Join(dir, "base.json")

	require.NoError(t, svc.persistData(path, map[string]any{"a": 1}))
	// 临时文件不能残留。
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "base.json", entries[0].Name())

	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"a": 1`)
}

func TestConcurrentReadWhileReloading(t *testing.T) {
	svc, cwd := newTestService(t)
	_, err := svc.RegisterConfig("demo", "base", map[string]any{"a": 1})
	require.NoError(t, err)
	path := filepath.Join(cwd, "config", "demo", "base.json")

	var wg sync.WaitGroup
	stop := make(chan struct{})

	// 读方：不断读取配置。
	var readerWG sync.WaitGroup
	readerWG.Add(1)
	go func() {
		defer readerWG.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			got, ok := svc.GetConfig("demo", "base")
			if ok {
				// 读到的必须是完整快照，不能是半截数据。
				if _, has := got["a"]; !has {
					t.Errorf("config snapshot missing key a: %#v", got)
					return
				}
			}
		}
	}()

	// 写方：交替落盘与重载。
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			raw, _ := json.Marshal(map[string]any{"a": i, "b": "x"})
			_ = os.WriteFile(path, raw, 0o644)
			svc.reloadFile(path)
		}
	}()

	wg.Wait()
	close(stop)
	readerWG.Wait()
}

func TestWatcherReloadsFromDisk(t *testing.T) {
	cwd := t.TempDir()
	svc := New(cwd)
	svc.Start()
	defer svc.Close()

	_, err := svc.RegisterConfig("demo", "base", map[string]any{"a": 1})
	require.NoError(t, err)

	changed := make(chan map[string]any, 4)
	svc.OnConfigChange("demo", "base", func(data map[string]any) {
		select {
		case changed <- data:
		default:
		}
	})

	path := filepath.Join(cwd, "config", "demo", "base.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"a": 42}`), 0o644))

	select {
	case data := <-changed:
		assert.Equal(t, float64(42), data["a"])
	case <-time.After(10 * time.Second):
		t.Fatal("watcher did not report the config change")
	}

	got, ok := svc.GetConfig("demo", "base")
	require.True(t, ok)
	assert.Equal(t, float64(42), got["a"])
}

func TestWatcherReloadsNewPluginDir(t *testing.T) {
	cwd := t.TempDir()
	svc := New(cwd)
	svc.Start()
	defer svc.Close()

	// 先建目录再注册配置，确认"先建目录"这条路径也能热加载。
	dir := filepath.Join(cwd, "config", "fresh")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	_, err := svc.RegisterConfig("fresh", "base", map[string]any{"a": 1})
	require.NoError(t, err)

	changed := make(chan map[string]any, 4)
	svc.OnConfigChange("fresh", "base", func(data map[string]any) {
		select {
		case changed <- data:
		default:
		}
	})

	require.NoError(t, os.WriteFile(filepath.Join(dir, "base.json"), []byte(`{"a": 7}`), 0o644))

	select {
	case data := <-changed:
		assert.Equal(t, float64(7), data["a"])
	case <-time.After(10 * time.Second):
		t.Fatal("watcher did not reload the config in a pre-existing directory")
	}
}

func TestWatcherDoesNotDuplicateNotifications(t *testing.T) {
	cwd := t.TempDir()
	svc := New(cwd)
	svc.Start()
	defer svc.Close()

	_, err := svc.RegisterConfig("demo", "base", map[string]any{"a": 1})
	require.NoError(t, err)

	var mu sync.Mutex
	var count int
	svc.OnConfigChange("demo", "base", func(map[string]any) {
		mu.Lock()
		count++
		mu.Unlock()
	})

	path := filepath.Join(cwd, "config", "demo", "base.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"a": 42}`), 0o644))

	// 等待一次通知后，再等一会儿确认没有重复通知。
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		c := count
		mu.Unlock()
		if c > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(1500 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, 1, count, "一次磁盘改动只能触发一次通知")
}

func TestWatcherIgnoresUnchangedContent(t *testing.T) {
	cwd := t.TempDir()
	svc := New(cwd)
	svc.Start()
	defer svc.Close()

	_, err := svc.RegisterConfig("demo", "base", map[string]any{"a": 1})
	require.NoError(t, err)

	var mu sync.Mutex
	var count int
	svc.OnConfigChange("demo", "base", func(map[string]any) {
		mu.Lock()
		count++
		mu.Unlock()
	})

	path := filepath.Join(cwd, "config", "demo", "base.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"a": 1}`), 0o644))
	time.Sleep(1500 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	assert.Zero(t, count, "内容没变时不应通知")
}

func TestStartAndCloseAreIdempotent(t *testing.T) {
	svc, _ := newTestService(t)
	svc.Start()
	svc.Start() // 重复启动不应 panic 或泄漏监听器
	svc.Close()
	svc.Close() // 重复关闭不应 panic
}

func TestCloseWithoutStartDoesNotBlock(t *testing.T) {
	svc, _ := newTestService(t)
	done := make(chan struct{})
	go func() {
		svc.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Close() blocked when watcher was never started")
	}
}

func TestCopyMapIsDeep(t *testing.T) {
	src := map[string]any{
		"nested": map[string]any{"k": "v"},
		"list":   []any{map[string]any{"k": "v"}},
	}
	dst := copyMap(src)
	nested := dst["nested"].(map[string]any)
	nested["k"] = "changed"
	list := dst["list"].([]any)
	list[0].(map[string]any)["k"] = "changed"

	origNested := src["nested"].(map[string]any)
	assert.Equal(t, "v", origNested["k"])
	origList := src["list"].([]any)
	assert.Equal(t, "v", origList[0].(map[string]any)["k"])
}

func TestValidateIDRejectsTraversal(t *testing.T) {
	for _, bad := range []string{"", ".", "..", "a/b", `a\b`, "a..b", "with\x00nul"} {
		err := validateID("plugin", bad)
		assert.Error(t, err, "expected %q to be rejected", bad)
	}
	assert.NoError(t, validateID("plugin", "demo"))
	assert.True(t, strings.Contains(validateID("plugin", "..").Error(), "invalid"))
}
