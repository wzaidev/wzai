package focus

// 本文件移植 src/maisaka/focus/context.py 中可脱离 DB / 事件循环的部分：
// 检查点版本、条目结构、条目摘要文本。

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
)

// CheckpointVersion 是当前 Focus 检查点版本。
const CheckpointVersion = 1

// ContextEntry 是一个入站消息或一个完整的模型—工具批次，压缩时不可拆分。
// 对应 FocusContextEntry。
type ContextEntry struct {
	Messages   []EntryMessage      `json:"messages"`
	SessionIDs []string            `json:"session_ids"`
	Sequence   int                 `json:"sequence"`
	Watermarks map[string]int      `json:"watermarks,omitempty"`
	Inputs     map[string][][2]any `json:"inputs,omitempty"`
}

// EntryMessage 是检查点里一条消息的模型投影。
type EntryMessage struct {
	Kind     string         `json:"kind"` // model/tool/media/emoji/reference/chat/internal
	Text     string         `json:"text"`
	Source   string         `json:"source"`
	Counted  bool           `json:"counted"`
	Role     string         `json:"role"`
	Item     map[string]any `json:"item,omitempty"`
	Metadata map[string]any `json:"metadata,omitempty"`
}

// Size 返回条目计入上下文的消息数。
func (e ContextEntry) Size() int {
	n := 0
	for _, m := range e.Messages {
		if m.Counted {
			n++
		}
	}
	return n
}

// Progress 返回每个会话的进度水位。
func (e ContextEntry) Progress() map[string]int {
	if len(e.Watermarks) > 0 {
		return e.Watermarks
	}
	out := make(map[string]int, len(e.SessionIDs))
	if e.Sequence != 0 {
		for _, sid := range e.SessionIDs {
			out[sid] = e.Sequence
		}
	}
	return out
}

// SummaryText 返回条目摘要文本，对应 summary_text。
func (e ContextEntry) SummaryText() string {
	sortedIDs := append([]string(nil), e.SessionIDs...)
	sort.Strings(sortedIDs)
	idsJSON, _ := json.Marshal(sortedIDs)
	header := "session_ids=" + string(idsJSON)

	parts := make([]string, 0, len(e.Messages))
	for _, m := range e.Messages {
		if m.Text != "" {
			parts = append(parts, m.Text)
		}
	}
	out := header
	for _, p := range parts {
		out += "\n" + p
	}
	return out
}

// Checkpoint 是 Focus 检查点的完整结构。
type Checkpoint struct {
	Version int            `json:"version"`
	ScopeID string         `json:"scope_id"`
	Entries []ContextEntry `json:"entries"`
	State   map[string]any `json:"-"`
}

// CheckpointFileName 返回检查点文件名（scope 的 sha256 前 64 位 + .json）。
func CheckpointFileName(scopeID string) string {
	sum := sha256.Sum256([]byte(scopeID))
	return hex.EncodeToString(sum[:]) + ".json"
}

// Validate 校验检查点版本与共享组身份。
func (c Checkpoint) Validate(scopeID string) error {
	if c.Version != CheckpointVersion {
		return errVersionMismatch
	}
	if c.ScopeID != scopeID {
		return errScopeMismatch
	}
	return nil
}

type checkpointError string

func (e checkpointError) Error() string { return string(e) }

const (
	errVersionMismatch checkpointError = "Focus 检查点版本不匹配"
	errScopeMismatch   checkpointError = "Focus 共享组身份不匹配"
)
