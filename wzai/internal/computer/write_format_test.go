// 本文件覆盖写前的两道内容护栏：
//
//   - TestWriteFormatLintRejectsInvalidDocuments：结构化格式解析失败就不许写；
//   - TestWriteToBinaryFileIsRejected：二进制文件不接受文本写。
//
// 同时钉住**正常用法不被挡住**：合法 JSON/YAML/TOML ✓、多文档 YAML ✓、
// 普通文本后缀 ✓、**没有后缀的文本文件** ✓、新建的同名二进制扩展名文件 ✓。
package computer

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWriteFormatLintRejectsInvalidDocuments 验证写前格式 lint：
//
//   - .json / .yaml / .yml / .toml 解析失败 ⇒ 拒绝，并带上解析器的错误信息；
//   - 解析成功 ⇒ 正常写；
//   - 其它后缀与**没有后缀**的文件 ⇒ 不检查（不影响正常使用 ✓）。
func TestWriteFormatLintRejectsInvalidDocuments(t *testing.T) {
	service := newHardeningServiceWithTimeout(t, 30)
	_, writeTool := newFileTools(t, service)

	cases := []struct {
		name      string
		path      string
		content   string
		wantError bool
	}{
		{name: "坏掉的 JSON", path: "broken.json", content: "{invalid", wantError: true},
		{name: "坏掉的 YAML", path: "broken.yaml", content: "key: [unclosed", wantError: true},
		{name: "坏掉的 YML", path: "broken.yml", content: "a:\n  - b\n c: bad", wantError: true},
		{name: "坏掉的 TOML", path: "broken.toml", content: "key = ", wantError: true},
		{name: "空 JSON 文件", path: "empty.json", content: "", wantError: true},
		{name: "合法 JSON", path: "ok.json", content: `{"a": 1}`, wantError: false},
		{name: "合法 YAML", path: "ok.yaml", content: "a: 1\n", wantError: false},
		{name: "合法 TOML", path: "ok.toml", content: "a = 1\n", wantError: false},
		{name: "多文档 YAML 合法", path: "multi.yaml", content: "a: 1\n---\nb: 2\n", wantError: false},
		{name: "空 YAML 合法", path: "empty.yaml", content: "", wantError: false},
		{name: "普通文本后缀不检查", path: "notes.txt", content: "{not json", wantError: false},
		{name: "没有后缀不检查", path: "README", content: "{not json", wantError: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := writeTool.Execute(context.Background(), map[string]any{
				"path":    tc.path,
				"content": tc.content,
			})
			if tc.wantError {
				require.Error(t, err, "格式错误应被拒绝")
				assert.Contains(t, err.Error(), "格式", "错误信息应说明是格式问题")
				return
			}
			require.NoError(t, err, "合法内容不应被拒绝")
		})
	}
}

// TestWriteToBinaryFileIsRejected 验证二进制目标拒绝文本写：
//
//   - 按**文件头**判定：内容含 NUL 字节 ⇒ 判为二进制；
//   - 按**扩展名**判定：已存在的 .pdf 拒写；
//   - SQLite 边车文件（数据库存在时）拒写；
//   - **新建**的同名二进制扩展名文件放行（没有内容可判 ✓）；
//   - **没有后缀的文本文件**放行 ✓（文件头是文本 ✓）。
func TestWriteToBinaryFileIsRejected(t *testing.T) {
	service := newHardeningServiceWithTimeout(t, 30)
	readTool, writeTool := newFileTools(t, service)

	// ① 按文件头判定（没有扩展名，只能看内容）。
	binaryPath := filepath.Join(service.Workspace(), "blob")
	require.NoError(t, os.WriteFile(binaryPath, []byte{0x00, 0x01, 0x02, 'h', 'i'}, 0o644))
	_, err := writeTool.Execute(context.Background(), map[string]any{
		"path":    "blob",
		"content": "plain text",
	})
	require.Error(t, err, "二进制文件不应接受文本写")
	assert.Contains(t, err.Error(), "二进制", "错误信息应说明是二进制文件")

	// ② 按扩展名判定。
	pdfPath := filepath.Join(service.Workspace(), "doc.pdf")
	require.NoError(t, os.WriteFile(pdfPath, []byte("%PDF-1.4\n"), 0o644))
	_, err = writeTool.Execute(context.Background(), map[string]any{
		"path":    "doc.pdf",
		"content": "not a pdf",
	})
	require.Error(t, err, "PDF 不应接受文本写")
	assert.Contains(t, err.Error(), "二进制", "错误信息应说明是二进制文件")

	// ③ SQLite 边车文件：数据库在 ⇒ 边车拒写（哪怕边车还不存在）。
	require.NoError(t, os.WriteFile(filepath.Join(service.Workspace(), "app.db"), []byte("SQLite format 3\x00"), 0o644))
	_, err = writeTool.Execute(context.Background(), map[string]any{
		"path":    "app.db-wal",
		"content": "garbage",
	})
	require.Error(t, err, "SQLite 边车文件不应接受文本写")
	assert.Contains(t, err.Error(), "二进制", "错误信息应说明是二进制文件")

	// ④ 新建的同名二进制扩展名文件放行（目标不存在 ⇒ 没有内容可判）。
	_, err = writeTool.Execute(context.Background(), map[string]any{
		"path":    "new.pdf",
		"content": "%PDF-1.4\n",
	})
	require.NoError(t, err, "新建文件没有内容可判，应放行")

	// ⑤ 没有后缀的**文本**文件放行。
	textPath := filepath.Join(service.Workspace(), "README")
	require.NoError(t, os.WriteFile(textPath, []byte("hello world\n"), 0o644))
	_, err = writeTool.Execute(context.Background(), map[string]any{
		"path":    "README",
		"content": "updated\n",
	})
	// 这一步被“先读再写”拦下（不是二进制）—— 顺带证明两条规则的拒绝理由不同。
	require.Error(t, err, "覆盖未读过的文件会被『先读再写』拒绝")
	assert.NotContains(t, err.Error(), "二进制", "拒绝理由应是『先读再写』而不是二进制")

	// 读过之后再写 ⇒ 放行（证明文本文件不会被误判成二进制）。
	_, err = readTool.Execute(context.Background(), map[string]any{"path": "README"})
	require.NoError(t, err)
	_, err = writeTool.Execute(context.Background(), map[string]any{
		"path":    "README",
		"content": "updated\n",
	})
	require.NoError(t, err, "文本文件读过之后应允许写")
}
