package skills

// 对应 Hermes skills curator 的行为契约：重复工具序列才会成为候选、
// 控制类工具不参与统计、同一候选最多提示有限次、候选表可持久化。

import (
	"path/filepath"
	"testing"
)

// TestCuratorRequiresTwoDistinctTools 验证单工具/空序列不产生候选。
func TestCuratorRequiresTwoDistinctTools(t *testing.T) {
	c := NewCurator("")
	c.Observe(nil)
	c.Observe([]string{"read_file"})
	c.Observe([]string{"read_file", "read_file"})
	if c.Len() != 0 {
		t.Fatalf("单工具不应成为候选，实际 %d 条", c.Len())
	}
}

// TestCuratorFiltersControlTools 验证 reply/stop/skill_* 等不参与统计。
func TestCuratorFiltersControlTools(t *testing.T) {
	c := NewCurator("")
	c.Observe([]string{"reply", "stop", "skill_view"})
	if c.Len() != 0 {
		t.Fatalf("控制类工具不应成为候选，实际 %d 条", c.Len())
	}
	c.Observe([]string{"read_file", "reply", "write_file"})
	if c.Len() != 1 {
		t.Fatalf("应产生 1 条候选，实际 %d", c.Len())
	}
	cands := c.Candidates(1, 10)
	if len(cands) != 1 {
		t.Fatalf("候选数量错误: %d", len(cands))
	}
	want := []string{"read_file", "write_file"}
	if len(cands[0].Tools) != 2 || cands[0].Tools[0] != want[0] || cands[0].Tools[1] != want[1] {
		t.Fatalf("工具序列错误: %#v", cands[0].Tools)
	}
}

// TestCuratorCountsRepeats 验证重复序列累计计数并按次数排序。
func TestCuratorCountsRepeats(t *testing.T) {
	c := NewCurator("")
	seq := []string{"session_search", "read_file", "write_file"}
	for i := 0; i < 3; i++ {
		c.Observe(seq)
	}
	c.Observe([]string{"query_memory", "note_add"})

	cands := c.Candidates(2, 10)
	if len(cands) != 1 {
		t.Fatalf("minCount=2 应只剩 1 条，实际 %d", len(cands))
	}
	if cands[0].Count != 3 {
		t.Fatalf("计数错误: %d", cands[0].Count)
	}
	all := c.Candidates(1, 10)
	if len(all) != 2 {
		t.Fatalf("应共 2 条候选，实际 %d", len(all))
	}
	if all[0].Count < all[1].Count {
		t.Fatal("应按出现次数降序")
	}
}

// TestCuratorSuggestBlockLimits 验证同一候选最多提示 3 次。
func TestCuratorSuggestBlockLimits(t *testing.T) {
	c := NewCurator("")
	for i := 0; i < 2; i++ {
		c.Observe([]string{"read_file", "write_file"})
	}
	for i := 0; i < 3; i++ {
		if block := c.SuggestBlock(2, 3); block == "" {
			t.Fatalf("第 %d 次应仍有建议", i+1)
		}
	}
	if block := c.SuggestBlock(2, 3); block != "" {
		t.Fatalf("超过 3 次后不应再提示: %q", block)
	}
}

// TestCuratorSaveLoad 验证候选表持久化往返。
func TestCuratorSaveLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "skill_candidates.json")
	c := NewCurator(path)
	c.Observe([]string{"read_file", "write_file"})
	c.Observe([]string{"read_file", "write_file"})
	if err := c.Save(); err != nil {
		t.Fatalf("保存失败: %v", err)
	}

	reloaded := NewCurator(path)
	cands := reloaded.Candidates(1, 10)
	if len(cands) != 1 {
		t.Fatalf("重载后应有 1 条候选，实际 %d", len(cands))
	}
	if cands[0].Count != 2 {
		t.Fatalf("重载后计数错误: %d", cands[0].Count)
	}
}

// TestCuratorBoundsEntries 验证候选表有界（超出淘汰计数最低的）。
func TestCuratorBoundsEntries(t *testing.T) {
	c := NewCurator("")
	c.maxSeqs = 3
	// 造 5 条不同序列，第一条重复两次使其不被淘汰。
	c.Observe([]string{"a1", "a2"})
	c.Observe([]string{"a1", "a2"})
	c.Observe([]string{"b1", "b2"})
	c.Observe([]string{"c1", "c2"})
	c.Observe([]string{"d1", "d2"})
	c.Observe([]string{"e1", "e2"})
	if c.Len() > 3 {
		t.Fatalf("候选表应被限制在 3 条，实际 %d", c.Len())
	}
	// 计数最高的那条必须还在。
	found := false
	for _, cand := range c.Candidates(1, 10) {
		if cand.Key == "a1→a2" {
			found = true
		}
	}
	if !found {
		t.Fatal("计数最高的候选不应被淘汰")
	}
}

// TestCuratorNilSafety 验证 nil 接收者安全。
func TestCuratorNilSafety(t *testing.T) {
	var c *Curator
	c.Observe([]string{"a", "b"})
	if c.Candidates(1, 10) != nil {
		t.Fatal("nil curator 应返回 nil")
	}
	if c.SuggestBlock(2, 3) != "" {
		t.Fatal("nil curator 不应产生建议")
	}
	if err := c.Save(); err != nil {
		t.Fatalf("nil curator Save 应安全: %v", err)
	}
}
