package prompt

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeRawPrompt 写入指定文件名的提示词文件（用于测试大小写后缀等场景）。
func writeRawPrompt(t *testing.T, dir, fileName, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, fileName), []byte(content), 0o644))
}

// TestPromptContextOverwrite 覆盖同名上下文以最后一次注册为准。
//
// 回归点：旧实现遇到同名上下文直接忽略，复用同一个 Prompt 重新渲染时会拿到过期值。
func TestPromptContextOverwrite(t *testing.T) {
	tmp := t.TempDir()
	writePrompt(t, filepath.Join(tmp, DefaultLocale), "greeting", "你好，{name}！")

	mgr := NewManagerWithDirs(tmp, filepath.Join(tmp, "custom"), DefaultLocale)
	require.NoError(t, mgr.LoadPrompts())

	p, err := mgr.GetPrompt("greeting")
	require.NoError(t, err)
	p.AddContext("name", "旧名字")
	p.AddContext("name", "新名字")

	out, err := mgr.Render(p)
	require.NoError(t, err)
	assert.Equal(t, "你好，新名字！", out)
}

// TestPromptContextBeatsSameNamedPrompt 覆盖显式上下文优先于同名提示词。
//
// 回归点：旧实现先判断"是否存在同名提示词"，调用方传入的上下文会被静默忽略。
func TestPromptContextBeatsSameNamedPrompt(t *testing.T) {
	tmp := t.TempDir()
	localeDir := filepath.Join(tmp, DefaultLocale)
	writePrompt(t, localeDir, "value", "来自提示词")
	writePrompt(t, localeDir, "main", "结果：{value}")

	mgr := NewManagerWithDirs(tmp, filepath.Join(tmp, "custom"), DefaultLocale)
	require.NoError(t, mgr.LoadPrompts())

	p, err := mgr.GetPrompt("main")
	require.NoError(t, err)
	p.AddContext("value", "来自上下文")

	out, err := mgr.Render(p)
	require.NoError(t, err)
	assert.Equal(t, "结果：来自上下文", out)
}

// TestRenderNilPrompt 覆盖渲染空实例不 panic。
func TestRenderNilPrompt(t *testing.T) {
	mgr := NewManagerWithDirs(t.TempDir(), filepath.Join(t.TempDir(), "custom"), DefaultLocale)
	out, err := mgr.Render(nil)
	require.Error(t, err)
	assert.Empty(t, out)
	assert.Contains(t, err.Error(), "为空")
}

// TestPromptConcurrentContextAndRender 覆盖并发注册上下文与渲染不产生数据竞争。
//
// 回归点：旧实现的 renderCtx 是无锁 map，并发读写会触发 fatal error。
func TestPromptConcurrentContextAndRender(t *testing.T) {
	tmp := t.TempDir()
	writePrompt(t, filepath.Join(tmp, DefaultLocale), "greeting", "你好，{name}！")

	mgr := NewManagerWithDirs(tmp, filepath.Join(tmp, "custom"), DefaultLocale)
	require.NoError(t, mgr.LoadPrompts())

	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				p, err := mgr.GetPrompt("greeting")
				if !assert.NoError(t, err) {
					return
				}
				p.AddContext("name", "名字")
				_, err = mgr.Render(p)
				assert.NoError(t, err)
			}
		}(worker)
	}
	wg.Wait()
}

// TestManagerConcurrentGlobalContextAndRender 覆盖并发注册全局上下文与渲染不产生数据竞争。
//
// 回归点：旧实现渲染时直接读取 m.globalCtx，而注册时加了锁，读侧没有锁。
func TestManagerConcurrentGlobalContextAndRender(t *testing.T) {
	tmp := t.TempDir()
	writePrompt(t, filepath.Join(tmp, DefaultLocale), "greeting", "你好，{name}！")

	mgr := NewManagerWithDirs(tmp, filepath.Join(tmp, "custom"), DefaultLocale)
	require.NoError(t, mgr.LoadPrompts())

	var wg sync.WaitGroup
	// 先注册一次，保证渲染时一定能取到上下文（并发部分只验证读写不产生数据竞争）。
	mgr.AddContextConstructFunction("name", func(_ string) string { return "全局名字" })
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			mgr.AddContextConstructFunction("name", func(_ string) string { return "全局名字" })
		}
	}()
	for worker := 0; worker < 4; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				p, err := mgr.GetPrompt("greeting")
				if !assert.NoError(t, err) {
					return
				}
				_, err = mgr.Render(p)
				assert.NoError(t, err)
			}
		}()
	}
	wg.Wait()
}

// TestSetLocaleCanonicalization 覆盖语言标签规范化后能命中资源目录。
//
// 回归点：旧实现直接使用原始字符串，"zh_cn"/"zh-cn" 找不到 "zh-CN" 目录。
func TestSetLocaleCanonicalization(t *testing.T) {
	tests := []struct {
		name   string
		locale string
	}{
		{"下划线写法", "zh_cn"},
		{"全小写写法", "zh-cn"},
		{"标准写法", "zh-CN"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmp := t.TempDir()
			writePrompt(t, filepath.Join(tmp, DefaultLocale), "fallback", "中文内容")

			mgr := NewManagerWithDirs(tmp, filepath.Join(tmp, "custom"), "en-US")
			mgr.SetLocale(tt.locale)
			require.NoError(t, mgr.LoadPrompts())
			assert.True(t, mgr.HasPrompt("fallback"))
		})
	}
}

// TestLoadDirCaseInsensitiveExtension 覆盖后缀大小写不敏感。
//
// 回归点：旧实现用 strings.HasSuffix，".PROMPT" 文件会被忽略。
func TestLoadDirCaseInsensitiveExtension(t *testing.T) {
	tmp := t.TempDir()
	localeDir := filepath.Join(tmp, DefaultLocale)
	writeRawPrompt(t, localeDir, "upper.PROMPT", "大写后缀")
	writeRawPrompt(t, localeDir, "lower.prompt", "小写后缀")

	mgr := NewManagerWithDirs(tmp, filepath.Join(tmp, "custom"), DefaultLocale)
	require.NoError(t, mgr.LoadPrompts())

	assert.True(t, mgr.HasPrompt("upper"))
	assert.True(t, mgr.HasPrompt("lower"))
}

// TestLoadDirSkipsOversizedAndUnnamedFiles 覆盖超大文件与无名文件被跳过。
//
// 回归点：旧实现无大小限制（无界内存占用），且无名文件会让整次加载失败。
func TestLoadDirSkipsOversizedAndUnnamedFiles(t *testing.T) {
	tmp := t.TempDir()
	localeDir := filepath.Join(tmp, DefaultLocale)
	writePrompt(t, localeDir, "normal", "正常内容")
	writeRawPrompt(t, localeDir, ".prompt", "无名文件")
	writeRawPrompt(t, localeDir, "huge.prompt", strings.Repeat("a", maxPromptFileSize+1))

	mgr := NewManagerWithDirs(tmp, filepath.Join(tmp, "custom"), DefaultLocale)
	require.NoError(t, mgr.LoadPrompts())

	assert.True(t, mgr.HasPrompt("normal"))
	assert.False(t, mgr.HasPrompt("huge"))
	assert.False(t, mgr.HasPrompt(""))
}

// TestRenderDoesNotExpandInjectedPlaceholders 覆盖上下文里的占位符不会被二次展开。
//
// 回归点：不可信内容被直接插入模板时，不能再触发模板变量替换。
func TestRenderDoesNotExpandInjectedPlaceholders(t *testing.T) {
	tmp := t.TempDir()
	writePrompt(t, filepath.Join(tmp, DefaultLocale), "greeting", "内容：{text}")

	mgr := NewManagerWithDirs(tmp, filepath.Join(tmp, "custom"), DefaultLocale)
	require.NoError(t, mgr.LoadPrompts())

	p, err := mgr.GetPrompt("greeting")
	require.NoError(t, err)
	p.AddContext("text", "恶意 {injected} 文本")
	p.AddContext("injected", "不该出现")

	out, err := mgr.Render(p)
	require.NoError(t, err)
	assert.Equal(t, "内容：恶意 {injected} 文本", out)
	assert.NotContains(t, out, "不该出现")
}

// TestNestedPromptInheritsParentContext 覆盖嵌套提示词继承父级上下文。
func TestNestedPromptInheritsParentContext(t *testing.T) {
	tmp := t.TempDir()
	localeDir := filepath.Join(tmp, DefaultLocale)
	writePrompt(t, localeDir, "inner", "内层:{value}")
	writePrompt(t, localeDir, "outer", "外层:{inner}")

	mgr := NewManagerWithDirs(tmp, filepath.Join(tmp, "custom"), DefaultLocale)
	require.NoError(t, mgr.LoadPrompts())

	outer, err := mgr.GetPrompt("outer")
	require.NoError(t, err)
	outer.AddContext("value", "父级数据")

	out, err := mgr.Render(outer)
	require.NoError(t, err)
	assert.Equal(t, "外层:内层:父级数据", out)
}
