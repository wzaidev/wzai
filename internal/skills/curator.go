package skills

// 本文件实现“技能自改进闭环”的候选发现部分，对应 Hermes 的
// agent/curator.py 的精简版。
//
// Hermes 的 curator 用辅助模型回顾最近会话，主动提出 skill_create /
// skill_update。Go 版先用确定性信号做同样的事：
//
//   工具调用序列重复出现 → 说明这是一条可复用流程 → 在提示词里提示模型
//   用 skill_create 沉淀；同一个序列只提示有限次，避免刷屏。
//
// 闭环：Runtime 每轮记录工具序列 → Curator 累计计数 → skillsPromptBlock
// 注入候选 → 模型调用 skill_create → 技能索引里出现新技能。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// maxSequenceTools 是一条候选流程最多包含的工具数。
	maxSequenceTools = 6
	// maxSequences 是候选表上限（超出时淘汰计数最低的）。
	maxSequences = 200
)

// controlTools 不参与流程统计：它们是对话控制或元工具，
// 重复出现不代表可复用流程。
var controlTools = map[string]struct{}{
	"reply":            {},
	"wait":             {},
	"stop":             {},
	"tool_search":      {},
	"read_tool_result": {},
	"subagent_status":  {},
	"subagent_stop":    {},
	"show_emoji_list":  {},
	"send_emoji":       {},
	"skill_list":       {},
	"skill_view":       {},
	"skill_create":     {},
	"skill_update":     {},
	"skill_delete":     {},
}

// ToolSequence 是一条被观察到的工具流程。
type ToolSequence struct {
	Key       string    `json:"key"`
	Tools     []string  `json:"tools"`
	Count     int       `json:"count"`
	LastSeen  time.Time `json:"last_seen"`
	Suggested int       `json:"suggested"`
	// SeqNo 是**单调递增**的观察序号，用作「最后出现时间」相同时的**确定性次序**。
	//
	// 为什么需要它：Windows 上 `time.Now()` 的分辨率约 15ms，
	// 一批快速连续的 Observe 会拿到**同一个时间戳**；
	// 而淘汰策略是「计数最低 + 最久未出现」——
	// 时间戳相等时比较结果为 false，淘汰对象就落到 **map 遍历顺序**上（随机），
	// 于是「淘汰最老的」这条保证在时间戳打平时**不成立**，
	// 表现为同样的输入每次淘汰掉不同的条目（测试偶发失败）。
	// 有了单调序号，比较链就有了**全序** ⇒ 结果可复现。
	SeqNo uint64 `json:"seq_no,omitempty"`
}

// Curator 记录工具序列并给出技能沉淀建议。
//
// 零值不可用，请用 NewCurator；path 为空表示只存内存。
type Curator struct {
	mu      sync.Mutex
	path    string
	seqs    map[string]*ToolSequence
	maxSeqs int
	// seqCounter 是观察序号的单调计数器（见 ToolSequence.SeqNo）。
	seqCounter uint64
}

// NewCurator 创建 curator。path 非空时会尝试 Load。
func NewCurator(path string) *Curator {
	c := &Curator{path: path, seqs: make(map[string]*ToolSequence), maxSeqs: maxSequences}
	if path != "" {
		_ = c.Load()
	}
	return c
}

// Observe 记录一轮里的工具调用序列。
//
// 规则：
//   - 过滤控制类工具；
//   - 连续重复的工具只算一次；
//   - 少于两个不同工具不算流程（单个工具没有沉淀价值）；
//   - 最多保留 maxSequenceTools 个工具。
func (c *Curator) Observe(toolNames []string) {
	if c == nil || len(toolNames) == 0 {
		return
	}
	tools := make([]string, 0, len(toolNames))
	for _, name := range toolNames {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if _, isControl := controlTools[name]; isControl {
			continue
		}
		if len(tools) > 0 && tools[len(tools)-1] == name {
			continue
		}
		tools = append(tools, name)
		if len(tools) >= maxSequenceTools {
			break
		}
	}
	if len(tools) < 2 {
		return
	}
	key := strings.Join(tools, "→")

	c.mu.Lock()
	defer c.mu.Unlock()
	c.seqCounter++
	if seq, ok := c.seqs[key]; ok {
		seq.Count++
		seq.LastSeen = time.Now()
		seq.SeqNo = c.seqCounter
		return
	}
	if len(c.seqs) >= c.maxSeqs {
		c.evictLocked()
	}
	c.seqs[key] = &ToolSequence{
		Key:      key,
		Tools:    tools,
		Count:    1,
		LastSeen: time.Now(),
		SeqNo:    c.seqCounter,
	}
}

// evictLocked 淘汰计数最低、最久未出现的一条（调用方需持锁）。
//
// 比较链是「计数 → 最后出现时间 → **观察序号**」三级 ——
// 最后一级保证**全序**：时间戳相等时（Windows 上时钟分辨率约 15ms，
// 一批快速观察会撞上同一时间戳）结果仍然确定，不落到 map 的随机遍历顺序上。
func (c *Curator) evictLocked() {
	var victimKey string
	victim := &ToolSequence{Count: int(^uint(0) >> 1)}
	for key, seq := range c.seqs {
		if seq.Count < victim.Count ||
			(seq.Count == victim.Count && seq.LastSeen.Before(victim.LastSeen)) ||
			(seq.Count == victim.Count && seq.LastSeen.Equal(victim.LastSeen) && seq.SeqNo < victim.SeqNo) {
			victim = seq
			victimKey = key
		}
	}
	if victimKey != "" {
		delete(c.seqs, victimKey)
	}
}

// Candidates 返回出现次数达到 minCount 的候选流程（按次数降序）。
func (c *Curator) Candidates(minCount, limit int) []ToolSequence {
	if c == nil {
		return nil
	}
	if minCount <= 0 {
		minCount = 2
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]ToolSequence, 0, len(c.seqs))
	for _, seq := range c.seqs {
		if seq.Count >= minCount {
			out = append(out, *seq)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		if !out[i].LastSeen.Equal(out[j].LastSeen) {
			return out[i].LastSeen.After(out[j].LastSeen)
		}
		// 时间戳打平时用观察序号兜底 ⇒ 输出顺序也是确定的。
		return out[i].SeqNo > out[j].SeqNo
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// SuggestBlock 生成提示词里的技能沉淀建议，并把候选标记为已提示。
//
// 每个候选最多提示 maxPerCandidate 次；返回空串表示暂无建议。
func (c *Curator) SuggestBlock(minCount, limit int) string {
	candidates := c.Candidates(minCount, limit)
	if len(candidates) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("【可沉淀的流程】\n")
	b.WriteString("下面这些工具组合已经重复出现多次，说明是可复用的操作流程。\n")
	b.WriteString("如果确认它们稳定有效，请调用 skill_create 把它们写成技能（写清触发场景与步骤）；\n")
	b.WriteString("如果只是一次性操作，忽略即可。\n")
	emitted := 0
	c.mu.Lock()
	for _, seq := range candidates {
		live := c.seqs[seq.Key]
		if live == nil || live.Suggested >= 3 {
			continue
		}
		fmtTools := strings.Join(seq.Tools, " → ")
		b.WriteString("- " + fmtTools + "（已出现 " + itoa(seq.Count) + " 次）\n")
		live.Suggested++
		emitted++
	}
	c.mu.Unlock()
	if emitted == 0 {
		return ""
	}
	return b.String()
}

// Reset 清空全部候选（测试与“重新学习”用）。
func (c *Curator) Reset() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seqs = make(map[string]*ToolSequence)
}

// Len 返回候选数量。
func (c *Curator) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.seqs)
}

// Load 从 path 读取候选表；文件不存在视为空。
func (c *Curator) Load() error {
	if c == nil || c.path == "" {
		return nil
	}
	data, err := os.ReadFile(c.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var seqs []ToolSequence
	if err := json.Unmarshal(data, &seqs); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range seqs {
		seq := seqs[i]
		if seq.Key == "" || len(seq.Tools) < 2 {
			continue
		}
		c.seqs[seq.Key] = &seq
		// 计数器必须**接着已有序号往下走** ——
		// 否则重启后新观察的序号会与旧条目撞号，淘汰的确定性又没了。
		if seq.SeqNo > c.seqCounter {
			c.seqCounter = seq.SeqNo
		}
	}
	// 候选表必须有界：磁盘上的文件可能是旧版本（上限更大）写出来的，
	// 也可能被人为改过。加载时必须重新收敛到当前上限，否则这张表会
	// 绕过 Observe 里的封顶逻辑一直膨胀。
	for len(c.seqs) > c.maxSeqs {
		c.evictLocked()
	}
	return nil
}

// Save 把候选表写回 path（原子替换）。
func (c *Curator) Save() error {
	if c == nil || c.path == "" {
		return nil
	}
	c.mu.Lock()
	seqs := make([]ToolSequence, 0, len(c.seqs))
	for _, seq := range c.seqs {
		seqs = append(seqs, *seq)
	}
	c.mu.Unlock()

	data, err := json.MarshalIndent(seqs, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(c.path), 0o755); err != nil {
		return err
	}
	// 与 SKILL.md / 状态文件走同一条原子写路径：同目录下的唯一临时文件
	// + rename 覆盖。固定的 "<path>.tmp" 名字会被并发写的两个 curator
	// 互相覆盖，可能把半截 JSON 发布成正式候选表。
	if err := writeFileAtomic(c.path, data, 0o644); err != nil {
		return err
	}
	return nil
}

// itoa 是测试友好的整数转字符串。
func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var buf [20]byte
	pos := len(buf)
	neg := i < 0
	if neg {
		i = -i
	}
	for i > 0 {
		pos--
		buf[pos] = byte('0' + i%10)
		i /= 10
	}
	if neg {
		pos--
		buf[pos] = '-'
	}
	return string(buf[pos:])
}
