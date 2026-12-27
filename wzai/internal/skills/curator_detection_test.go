package skills

// curator 候选发现规则的精确行为契约（curator.go）。
//
// 真实规则（与 docs/PORTING.md「技能自改进闭环」一节一致）：
//  1. 先过滤控制类工具（reply/stop/skill_* 等）；
//  2. 再把**连续重复**的同名工具折叠成一次；
//  3. 过滤+折叠后不足两个工具 → 不进入候选表；
//  4. 进入候选表的序列在**同一序列再次出现**后才达到 minCount，
//     从而被 SuggestBlock 提示（默认 minCount=2）。

import (
	"strings"
	"testing"
)

// TestCuratorCandidateDetectionRule 用表驱动把上述规则逐条钉死。
func TestCuratorCandidateDetectionRule(t *testing.T) {
	cases := []struct {
		name      string
		rounds    [][]string
		wantLen   int
		wantTools []string
	}{
		{
			name:    "0 次工具调用",
			rounds:  nil,
			wantLen: 0,
		},
		{
			name:    "1 次工具调用",
			rounds:  [][]string{{"read_file"}},
			wantLen: 0,
		},
		{
			name:    "同一工具连续调用两次（连续重复折叠成一次）",
			rounds:  [][]string{{"read_file", "read_file"}},
			wantLen: 0,
		},
		{
			name:      "2 个连续工具（同一轮）",
			rounds:    [][]string{{"read_file", "write_file"}},
			wantLen:   1,
			wantTools: []string{"read_file", "write_file"},
		},
		{
			name:      "2 个工具被控制工具隔开（控制工具被过滤，不打断连续性）",
			rounds:    [][]string{{"read_file", "reply", "write_file"}},
			wantLen:   1,
			wantTools: []string{"read_file", "write_file"},
		},
		{
			name:    "同一工具被控制工具隔开（过滤后折叠，仍只剩一个工具）",
			rounds:  [][]string{{"read_file", "reply", "read_file"}},
			wantLen: 0,
		},
		{
			name:    "全是控制工具",
			rounds:  [][]string{{"reply", "stop", "skill_view"}},
			wantLen: 0,
		},
		{
			name:    "控制工具夹在两个相同序列之间不影响各自计数",
			rounds:  [][]string{{"read_file", "write_file"}, {"reply"}, {"read_file", "write_file"}},
			wantLen: 1,
		},
		{
			name:    "不同序列各记一条",
			rounds:  [][]string{{"read_file", "write_file"}, {"query_memory", "note_add"}},
			wantLen: 2,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := NewCurator("")
			for _, round := range tc.rounds {
				c.Observe(round)
			}
			if c.Len() != tc.wantLen {
				t.Fatalf("候选数量错误: 期望 %d，实际 %d", tc.wantLen, c.Len())
			}
			if tc.wantTools == nil {
				return
			}
			cands := c.Candidates(1, 10)
			if len(cands) != 1 {
				t.Fatalf("应只有 1 条候选，实际 %d", len(cands))
			}
			if len(cands[0].Tools) != len(tc.wantTools) {
				t.Fatalf("工具序列错误: 期望 %v，实际 %v", tc.wantTools, cands[0].Tools)
			}
			for i, want := range tc.wantTools {
				if cands[0].Tools[i] != want {
					t.Fatalf("工具序列错误: 期望 %v，实际 %v", tc.wantTools, cands[0].Tools)
				}
			}
		})
	}
}

// TestCuratorCandidateNeedsRepeatedSequence 验证「同一序列出现 ≥2 次」才进入提示。
//
// 这是候选提示的门槛：单次出现的序列不会被提示给模型，
// 重复出现的序列才值得沉淀成技能。
func TestCuratorCandidateNeedsRepeatedSequence(t *testing.T) {
	c := NewCurator("")
	seq := []string{"read_file", "write_file"}

	// 第一次：进表但计数为 1，不产生提示。
	c.Observe(seq)
	if c.Len() != 1 {
		t.Fatalf("单次出现也应进候选表，实际 %d", c.Len())
	}
	if block := c.SuggestBlock(2, 3); block != "" {
		t.Fatalf("只出现一次的序列不应被提示: %q", block)
	}

	// 第二次：计数达 2，开始提示。
	c.Observe(seq)
	cands := c.Candidates(2, 10)
	if len(cands) != 1 {
		t.Fatalf("应产生 1 条候选，实际 %d", len(cands))
	}
	if cands[0].Count != 2 {
		t.Fatalf("计数错误: 期望 2，实际 %d", cands[0].Count)
	}
	block := c.SuggestBlock(2, 3)
	if block == "" {
		t.Fatal("重复出现的序列应产生提示")
	}
	if !strings.Contains(block, "read_file → write_file") {
		t.Fatalf("提示应包含工具序列: %q", block)
	}
}

// TestCuratorPromptOncePerCandidate 验证同一次提示里每个候选只出现一次。
//
// 提示块按候选逐条生成，不能把同一个候选重复写进提示词（否则会刷屏）。
func TestCuratorPromptOncePerCandidate(t *testing.T) {
	c := NewCurator("")
	seq := []string{"read_file", "write_file"}
	c.Observe(seq)
	c.Observe(seq)

	block := c.SuggestBlock(2, 3)
	if block == "" {
		t.Fatal("应产生提示")
	}
	if got := strings.Count(block, "read_file → write_file"); got != 1 {
		t.Fatalf("同一候选在提示里应只出现一次，实际出现 %d 次: %q", got, block)
	}
}

// TestCuratorControlToolNeverCandidate 验证控制类工具自身永远不产生候选。
//
// 控制工具（reply/stop/skill_* 等）重复出现不代表可复用流程，
// 哪怕连着调用很多次也不能进候选表。
func TestCuratorControlToolNeverCandidate(t *testing.T) {
	for tool := range controlTools {
		t.Run(tool, func(t *testing.T) {
			c := NewCurator("")
			c.Observe([]string{tool, tool, tool})
			if c.Len() != 0 {
				t.Fatalf("控制工具 %q 不应产生候选，实际 %d 条", tool, c.Len())
			}
			if block := c.SuggestBlock(1, 10); block != "" {
				t.Fatalf("控制工具 %q 不应产生提示: %q", tool, block)
			}
		})
	}
}
