package prompt

import (
	"os"
	"path/filepath"
	"testing"
)

// writePrompt 写入一个测试用 prompt 文件。
func writePrompt(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("创建目录失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, name+PromptFileExt), []byte(content), 0o644); err != nil {
		t.Fatalf("写入文件失败: %v", err)
	}
}

// TestPromptSubstitution 覆盖模板变量替换、嵌套引用与占位符缺失错误。
func TestPromptSubstitution(t *testing.T) {
	tmp := t.TempDir()
	promptsDir := tmp // prompts 根目录，locale 子目录在其下
	localeDir := filepath.Join(promptsDir, "zh-CN")
	customDir := filepath.Join(tmp, "custom")

	writePrompt(t, localeDir, "greeting", "你好，{name}！今天是 {date}。")
	writePrompt(t, localeDir, "nested", "开始：{greeting} 结束。")
	writePrompt(t, localeDir, "missing", "缺少 {not_found} 变量。")

	mgr := NewManagerWithDirs(promptsDir, customDir, "zh-CN")
	if err := mgr.LoadPrompts(); err != nil {
		t.Fatalf("加载提示词失败: %v", err)
	}

	p, err := mgr.GetPrompt("greeting")
	if err != nil {
		t.Fatalf("获取提示词失败: %v", err)
	}
	p.AddContext("name", "麦麦")
	p.AddContext("date", "周一")
	out, err := mgr.Render(p)
	if err != nil {
		t.Fatalf("渲染失败: %v", err)
	}
	if out != "你好，麦麦！今天是 周一。" {
		t.Fatalf("渲染结果不符: %s", out)
	}
}

// TestPromptNestedRender 覆盖嵌套引用渲染。
func TestPromptNestedRender(t *testing.T) {
	tmp := t.TempDir()
	localeDir := filepath.Join(tmp, "zh-CN")
	writePrompt(t, localeDir, "inner", "内层:{value}")
	writePrompt(t, localeDir, "outer", "外层:{inner}")

	mgr := NewManagerWithDirs(tmp, filepath.Join(tmp, "custom"), "zh-CN")
	if err := mgr.LoadPrompts(); err != nil {
		t.Fatalf("加载失败: %v", err)
	}
	// 注册全局上下文函数，这样嵌套引用也能访问。
	mgr.AddContextConstructFunction("value", func(_ string) string { return "数据" })
	outer, err := mgr.GetPrompt("outer")
	if err != nil {
		t.Fatalf("获取外层失败: %v", err)
	}
	out, err := mgr.Render(outer)
	if err != nil {
		t.Fatalf("渲染失败: %v", err)
	}
	if out != "外层:内层:数据" {
		t.Fatalf("嵌套渲染结果不符: %s", out)
	}
}

// TestPromptMissingField 覆盖缺失字段报错。
func TestPromptMissingField(t *testing.T) {
	tmp := t.TempDir()
	localeDir := filepath.Join(tmp, "zh-CN")
	writePrompt(t, localeDir, "missing", "缺少 {not_found} 变量。")
	mgr := NewManagerWithDirs(tmp, filepath.Join(tmp, "custom"), "zh-CN")
	if err := mgr.LoadPrompts(); err != nil {
		t.Fatalf("加载失败: %v", err)
	}
	p, err := mgr.GetPrompt("missing")
	if err != nil {
		t.Fatalf("获取提示词失败: %v", err)
	}
	_, err = mgr.Render(p)
	if err == nil {
		t.Fatal("缺失字段应报错")
	}
}

// TestPromptCustomOverride 覆盖自定义目录覆盖。
func TestPromptCustomOverride(t *testing.T) {
	tmp := t.TempDir()
	localeDir := filepath.Join(tmp, "zh-CN")
	customLocaleDir := filepath.Join(tmp, "custom", "zh-CN")
	writePrompt(t, localeDir, "base", "原始内容")
	writePrompt(t, customLocaleDir, "base", "覆盖内容")
	mgr := NewManagerWithDirs(tmp, filepath.Join(tmp, "custom"), "zh-CN")
	if err := mgr.LoadPrompts(); err != nil {
		t.Fatalf("加载失败: %v", err)
	}
	p, _ := mgr.GetPrompt("base")
	out, err := mgr.Render(p)
	if err != nil {
		t.Fatalf("渲染失败: %v", err)
	}
	if out != "覆盖内容" {
		t.Fatalf("覆盖结果不符: %s", out)
	}
}

// TestPromptDoubleBraceEscape 覆盖 {{ }} 转义不被当作占位符。
func TestPromptDoubleBraceEscape(t *testing.T) {
	tmp := t.TempDir()
	localeDir := filepath.Join(tmp, "zh-CN")
	writePrompt(t, localeDir, "json", "输出 {{ \"key\": \"{value}\" }}")
	mgr := NewManagerWithDirs(tmp, filepath.Join(tmp, "custom"), "zh-CN")
	if err := mgr.LoadPrompts(); err != nil {
		t.Fatalf("加载失败: %v", err)
	}
	p, _ := mgr.GetPrompt("json")
	p.AddContext("value", "hello")
	out, err := mgr.Render(p)
	if err != nil {
		t.Fatalf("渲染失败: %v", err)
	}
	if out != "输出 { \"key\": \"hello\" }" {
		t.Fatalf("双花括号转义结果不符: %s", out)
	}
}

// TestPromptLocaleFallback 覆盖语言回退。
func TestPromptLocaleFallback(t *testing.T) {
	tmp := t.TempDir()
	localeDir := filepath.Join(tmp, "zh-CN")
	writePrompt(t, localeDir, "fallback", "中文内容")
	mgr := NewManagerWithDirs(tmp, filepath.Join(tmp, "custom"), "en-US")
	if err := mgr.LoadPrompts(); err != nil {
		t.Fatalf("加载失败: %v", err)
	}
	if !mgr.HasPrompt("fallback") {
		t.Fatal("语言回退后应能找到提示词")
	}
}

// TestNormalizeLocale 覆盖语言标签规范化。
func TestNormalizeLocale(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"", DefaultLocale},
		{"zh_CN", "zh-cn"},
		{"zh-CN", "zh-cn"},
		{"  en-US  ", "en-us"},
	}
	for _, tt := range tests {
		got := NormalizeLocale(tt.in)
		if got != tt.want {
			t.Errorf("NormalizeLocale(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}
