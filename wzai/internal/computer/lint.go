// 本文件实现写前的**格式 lint**（对应 Hermes tools/file_operations_lint.py:72-138）。
//
// 背景：写一个**语法坏掉**的 JSON/YAML/TOML 进去 ⇒ 写的时候没有任何提示 ✗
// ⇒ 故障被推迟到别处爆发（而且很难查：写的时候没报错 ✗）。
// 所以这里在写入前先解析一遍，解析不过就不许写 ✓。
//
// 只看**语法**，不做语义检查 —— “格式合法但内容怪”不拦 ✓（那是 lint 的另一件事 ✗）。
package computer

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	toml "github.com/pelletier/go-toml/v2"
	"gopkg.in/yaml.v3"
)

// formatLinters 是“写前必须解析成功”的后缀 → 解析器。
//
// 覆盖后缀：.json / .yaml / .yml / .toml ✓（与 Hermes 的 fail-closed 扩展名一致 ✓）。
var formatLinters = map[string]func([]byte) error{
	".json": func(data []byte) error {
		var value any
		return json.Unmarshal(data, &value)
	},
	".yaml": parseYAMLDocuments,
	".yml":  parseYAMLDocuments,
	".toml": func(data []byte) error {
		var value any
		return toml.Unmarshal(data, &value)
	},
}

// parseYAMLDocuments 逐个文档解析 YAML（只验语法）。
//
// 用 Decoder 循环而不是 Unmarshal：后者遇到多文档 YAML（--- 分隔）会报错 ✗，
// 而多文档是合法的 YAML ✓，不该因为它拒绝写入 ✓。
func parseYAMLDocuments(data []byte) error {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	for {
		var value any
		err := decoder.Decode(&value)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// checkFormatSyntax 校验待写内容的格式语法。
//
// 只针对已知结构化格式后缀 ✓；其它后缀（含**没有后缀**的文件 ✓）一律放行 ✓ ——
// 不给正常使用添阻力 ✓。
//
// appendMode 下校验的是“写完之后”的完整内容 ✓（追加片段本身不是一篇完整文档 ✗）。
func checkFormatSyntax(full string, content []byte, appendMode bool) error {
	ext := strings.ToLower(filepath.Ext(full))
	check, ok := formatLinters[ext]
	if !ok {
		return nil
	}
	payload := content
	if appendMode {
		if existing, err := os.ReadFile(full); err == nil {
			payload = append(append([]byte(nil), existing...), content...)
		}
	}
	if err := check(payload); err != nil {
		return fmt.Errorf("拒绝写入 %s 文件（%s）：内容格式有误: %w", ext, filepath.Base(full), err)
	}
	return nil
}
