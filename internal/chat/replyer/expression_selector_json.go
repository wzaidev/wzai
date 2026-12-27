package replyer

import (
	"encoding/json"
	"strings"
)

// parseSelectedIDsFromJSON 解析模型返回的 JSON 为已选 ID 列表。
//
// 对应 Python：_parse_selected_ids 使用 json_repair 解析。
// Go 版先尝试标准 JSON 解析；失败时退化到扫描数字。
func parseSelectedIDsFromJSON(rawResponse string, candidateMap map[int]struct{}) []int {
	var parsed map[string]any
	if err := json.Unmarshal([]byte(rawResponse), &parsed); err == nil {
		rawIDs, ok := parsed["selected_ids"]
		if !ok {
			return nil
		}
		rawList, ok := rawIDs.([]any)
		if !ok {
			return nil
		}
		return collectSelectedIDs(rawList, candidateMap)
	}

	// 退化：尝试直接解析为字符串数组。
	var sentences []any
	if err := json.Unmarshal([]byte(rawResponse), &sentences); err == nil {
		return collectSelectedIDs(sentences, candidateMap)
	}

	// 再退化：扫描文本中的数字。
	return scanIDs(rawResponse, candidateMap)
}

func collectSelectedIDs(rawList []any, candidateMap map[int]struct{}) []int {
	seen := make(map[int]struct{})
	out := make([]int, 0, len(rawList))
	for _, raw := range rawList {
		id := toInt(raw)
		if id <= 0 {
			continue
		}
		if _, ok := candidateMap[id]; !ok {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
		if len(out) >= MaxSelectedExpressions {
			break
		}
	}
	return out
}

func toInt(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	case string:
		return parseSimpleInt(n)
	default:
		return 0
	}
}

func parseSimpleInt(s string) int {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	neg := false
	if s[0] == '-' {
		neg = true
		s = s[1:]
	}
	v := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0
		}
		v = v*10 + int(c-'0')
	}
	if neg {
		v = -v
	}
	return v
}

func scanIDs(text string, candidateMap map[int]struct{}) []int {
	seen := make(map[int]struct{})
	out := make([]int, 0)
	current := 0
	hasDigit := false
	for _, c := range text {
		if c >= '0' && c <= '9' {
			current = current*10 + int(c-'0')
			hasDigit = true
			continue
		}
		if hasDigit {
			if _, ok := candidateMap[current]; ok {
				if _, used := seen[current]; !used {
					seen[current] = struct{}{}
					out = append(out, current)
					if len(out) >= MaxSelectedExpressions {
						return out
					}
				}
			}
			current = 0
			hasDigit = false
		}
	}
	if hasDigit {
		if _, ok := candidateMap[current]; ok {
			if _, used := seen[current]; !used {
				out = append(out, current)
			}
		}
	}
	return out
}
