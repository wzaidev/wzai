package maisaka

import "encoding/json"

// unmarshalArgs 解析工具调用参数 JSON。
func unmarshalArgs(raw json.RawMessage, out *map[string]any) error {
	return json.Unmarshal(raw, out)
}
