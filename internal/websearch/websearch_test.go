package websearch

import (
	"strings"
	"testing"
)

// TestParseDuckDuckGoHTML 覆盖 DuckDuckGo 结果解析。
func TestParseDuckDuckGoHTML(t *testing.T) {
	html := `<html><body>
<div class="result">
  <a class="result__a" href="//duckduckgo.com/l/?uddg=https%3A%2F%2Fexample.com%2Fpage&rut=abc">Example Page</a>
  <a class="result__snippet">This is a snippet about <b>example</b>.</a>
</div>
<div class="result">
  <a class="result__a" href="//duckduckgo.com/l/?uddg=https%3A%2F%2Ftest.org&rut=def">Test Org</a>
  <a class="result__snippet">Another snippet &amp; more.</a>
</div>
</body></html>`
	hits := ParseDuckDuckGoHTML(html)
	if len(hits) != 2 {
		t.Fatalf("期望 2 条结果，实际 %d", len(hits))
	}
	if hits[0].Title != "Example Page" {
		t.Errorf("第一条标题不符: %s", hits[0].Title)
	}
	if hits[0].URL != "https://example.com/page" {
		t.Errorf("第一条 URL 未解码: %s", hits[0].URL)
	}
	if hits[0].Snippet != "This is a snippet about example." {
		t.Errorf("第一条摘要不符: %s", hits[0].Snippet)
	}
	if hits[1].Title != "Test Org" {
		t.Errorf("第二条标题不符: %s", hits[1].Title)
	}
	if hits[1].Snippet != "Another snippet & more." {
		t.Errorf("第二条实体未解码: %s", hits[1].Snippet)
	}
}

// TestParseEmptyHTML 覆盖空 HTML 返回空结果。
func TestParseEmptyHTML(t *testing.T) {
	hits := ParseDuckDuckGoHTML("")
	if len(hits) != 0 {
		t.Fatalf("期望空结果，实际 %d", len(hits))
	}
}

// TestExtractTextFromHTML 覆盖 HTML 正文提取。
func TestExtractTextFromHTML(t *testing.T) {
	html := `<html><head><title>测试页面</title></head>
<body><script>var x = 1;</script>
<p>Hello&nbsp;World &amp; welcome</p>
<style>body { color: red; }</style>
</body></html>`
	title, content := ExtractTextFromHTML(html)
	if title != "测试页面" {
		t.Errorf("标题不符: %s", title)
	}
	if content != "Hello World & welcome" {
		t.Errorf("正文不符: %q", content)
	}
}

// TestValidateURL 覆盖 URL 校验。
func TestValidateURL(t *testing.T) {
	tests := []struct {
		in      string
		wantErr bool
	}{
		{"https://example.com/page", false},
		{"http://example.com", false},
		{"", true},
		{"ftp://example.com", true},
		{"https://user:pass@example.com", true},
		{"not a url", true},
	}
	for _, tt := range tests {
		_, err := ValidateURL(tt.in)
		if (err != nil) != tt.wantErr {
			t.Errorf("ValidateURL(%q) error = %v, wantErr %v", tt.in, err, tt.wantErr)
		}
	}
}

// TestParseSearXNGJSON 覆盖 SearXNG JSON 解析。
func TestParseSearXNGJSON(t *testing.T) {
	payload := `{
		"results": [
			{"title": "Result 1", "url": "https://r1.com", "content": "snippet 1"},
			{"title": "Result 2", "url": "https://r2.com", "content": "snippet 2"}
		]
	}`
	hits, err := ParseSearXNGJSON(payload)
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if len(hits) != 2 {
		t.Fatalf("期望 2 条结果，实际 %d", len(hits))
	}
	if hits[0].Title != "Result 1" {
		t.Errorf("第一条标题不符: %s", hits[0].Title)
	}
	if hits[0].Snippet != "snippet 1" {
		t.Errorf("第一条摘要不符: %s", hits[0].Snippet)
	}
}

// TestParseSearXNGJSONInvalid 覆盖无效 JSON 报错。
func TestParseSearXNGJSONInvalid(t *testing.T) {
	_, err := ParseSearXNGJSON("not json")
	if err == nil {
		t.Fatal("无效 JSON 应报错")
	}
}

// TestPreview 覆盖预览截断。
func TestPreview(t *testing.T) {
	// 英文按 rune 截断。
	content := strings.Repeat("a", 100)
	got := Preview(content, 10)
	if len(got) != 10 {
		t.Errorf("预览长度不符: %d", len(got))
	}
	// 中文按 rune 截断。
	cn := strings.Repeat("中", 100)
	got = Preview(cn, 5)
	if len([]rune(got)) != 5 {
		t.Errorf("中文预览 rune 数不符: %d", len([]rune(got)))
	}
	// 短内容不截断。
	short := "short"
	got = Preview(short, 100)
	if got != short {
		t.Errorf("短内容不应截断: %s", got)
	}
}
