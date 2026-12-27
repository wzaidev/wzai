package skills

// curator 候选表的**持久化**与**有界性**测试（curator.go）。
//
// 两条不变量：
//  1. 候选表（重复出现的工具流程）能跨进程/服务重启存活，
//     重启后仍然能产出提示词；
//  2. 候选表**有界**：装满后淘汰最老/计数最低的条目，
//     而不是无限增长，也不是把新条目挤掉。

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// curatorPersistSeq 造一条确定的工具序列（两个非控制工具）。
func curatorPersistSeq(a, b string) []string {
	return []string{a, b}
}

// TestCuratorCandidatesSurviveRestart 验证候选表能跨重启存活。
//
// 流程：记录若干候选并持久化 → 用**同一个**状态文件新建 curator
// （模拟服务重启）→ 断言候选仍在、计数仍在、提示词仍能产出。
//
// 另外顺带钉住两个相邻的不变量：
//   - 状态文件是合法 JSON，且不残留临时文件；
//   - 连续 Save 不会把候选表写坏。
func TestCuratorCandidatesSurviveRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "skill_candidates.json")

	// 第一次运行：记录候选。
	c := NewCurator(path)
	c.Observe(curatorPersistSeq("read_file", "write_file"))
	c.Observe(curatorPersistSeq("read_file", "write_file"))
	c.Observe(curatorPersistSeq("query_memory", "note_add"))
	c.Observe(curatorPersistSeq("query_memory", "note_add"))
	c.Observe(curatorPersistSeq("query_memory", "note_add"))
	require.NoError(t, c.Save())

	// 状态文件已落盘，且是合法 JSON。
	raw, err := os.ReadFile(path)
	require.NoError(t, err, "候选表应已持久化")
	var persisted []ToolSequence
	require.NoError(t, json.Unmarshal(raw, &persisted), "候选表应是合法 JSON: %s", raw)
	assert.Len(t, persisted, 2, "应持久化 2 条候选")

	// 候选文件目录里不应残留临时文件。
	entries, err := os.ReadDir(filepath.Dir(path))
	require.NoError(t, err)
	for _, entry := range entries {
		assert.False(t, strings.Contains(entry.Name(), ".tmp"),
			"候选表目录残留了临时文件: %s", entry.Name())
	}

	// 重启：新建一个 curator 指向同一个文件。
	reloaded := NewCurator(path)
	assert.Equal(t, 2, reloaded.Len(), "重启后候选数量应保持")

	// 候选内容与计数都应保留。
	cands := reloaded.Candidates(1, 10)
	require.Len(t, cands, 2, "重启后应有 2 条候选")

	byKey := make(map[string]ToolSequence, len(cands))
	for _, cand := range cands {
		byKey[cand.Key] = cand
	}
	first, ok := byKey["read_file→write_file"]
	require.True(t, ok, "重启后应保留 read_file→write_file: %#v", byKey)
	assert.Equal(t, 2, first.Count, "重启后计数应保留")
	assert.Equal(t, []string{"read_file", "write_file"}, first.Tools, "重启后工具序列应保留")

	second, ok := byKey["query_memory→note_add"]
	require.True(t, ok, "重启后应保留 query_memory→note_add: %#v", byKey)
	assert.Equal(t, 3, second.Count, "重启后计数应保留")

	// 提示词仍能产出（重启后 curator 依然能驱动自改进闭环）。
	block := reloaded.SuggestBlock(2, 3)
	require.NotEmpty(t, block, "重启后应仍能产出候选提示")
	assert.Contains(t, block, "read_file → write_file", "提示应包含工具序列")
	assert.Contains(t, block, "query_memory → note_add", "提示应包含工具序列")

	// 重启后继续观察，累计计数继续增长。
	reloaded.Observe(curatorPersistSeq("read_file", "write_file"))
	cands = reloaded.Candidates(1, 10)
	for _, cand := range cands {
		if cand.Key == "read_file→write_file" {
			assert.Equal(t, 3, cand.Count, "重启后继续观察应继续累计")
		}
	}

	// 连续多次 Save 不应把候选表写坏。
	for i := 0; i < 3; i++ {
		require.NoError(t, reloaded.Save())
		raw, err = os.ReadFile(path)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(raw, &persisted), "第 %d 次 Save 后仍应是合法 JSON", i+1)
		assert.Len(t, persisted, 2, "第 %d 次 Save 后候选数量应不变", i+1)
	}
}

// TestCuratorCandidatesAreBounded 验证候选表有界且淘汰的是老条目。
//
// 断言：
//   - 装入大量**不同**序列后，候选表大小始终 ≤ 上限（maxSequences = 200）；
//   - 被淘汰的是**最老**（计数最低、最后出现最早）的条目，
//     而不是刚加入的新条目；
//   - 高频（计数高）的候选即使很久没出现也不该被淘汰；
//   - 从磁盘加载一个**超限**的候选表时，加载后同样收敛到上限。
func TestCuratorCandidatesAreBounded(t *testing.T) {
	t.Run("观察时保持有界且淘汰老条目", func(t *testing.T) {
		c := NewCurator("")
		require.Equal(t, maxSequences, c.maxSeqs, "上限常量应与实现一致")

		// 先种一条高频候选（计数 3），它必须活到最后。
		frequent := curatorPersistSeq("read_file", "write_file")
		for i := 0; i < 3; i++ {
			c.Observe(frequent)
		}

		// 再灌入大量不同的序列，远超上限。
		const extra = maxSequences * 2
		for i := 0; i < extra; i++ {
			c.Observe(curatorPersistSeq(fmt.Sprintf("tool-a-%d", i), fmt.Sprintf("tool-b-%d", i)))
		}

		// 候选表必须有界。
		assert.LessOrEqual(t, c.Len(), maxSequences, "候选表不应超过上限")
		assert.Equal(t, maxSequences, c.Len(), "候选表应正好装满上限")

		// 高频候选必须还在（淘汰的是计数最低的）。
		cands := c.Candidates(1, maxSequences+10)
		found := false
		for _, cand := range cands {
			if cand.Key == "read_file→write_file" {
				found = true
				assert.Equal(t, 3, cand.Count, "高频候选的计数不应被改动")
			}
		}
		assert.True(t, found, "高频候选不应被淘汰")

		// 最新的若干条目应当还在（淘汰的应该是老条目，不是新条目）。
		all := c.Candidates(1, maxSequences+10)
		keys := make(map[string]struct{}, len(all))
		for _, cand := range all {
			keys[cand.Key] = struct{}{}
		}
		for i := 0; i < 5; i++ {
			key := fmt.Sprintf("tool-a-%d→tool-b-%d", extra-1-i, extra-1-i)
			assert.Contains(t, keys, key, "最新的候选不应被淘汰: %s", key)
		}
	})

	t.Run("加载超限候选表时收敛到上限", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "skill_candidates.json")

		// 手工写一个**超过上限**的候选表（模拟旧版本写出的文件）。
		oversized := make([]ToolSequence, 0, maxSequences*2)
		for i := 0; i < maxSequences*2; i++ {
			oversized = append(oversized, ToolSequence{
				Key:      fmt.Sprintf("tool-a-%d→tool-b-%d", i, i),
				Tools:    []string{fmt.Sprintf("tool-a-%d", i), fmt.Sprintf("tool-b-%d", i)},
				Count:    1,
				LastSeen: time.Unix(int64(i), 0),
			})
		}
		data, err := json.MarshalIndent(oversized, "", "  ")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, data, 0o644))

		// 加载后必须收敛到上限，且淘汰的是最老的条目。
		c := NewCurator(path)
		assert.LessOrEqual(t, c.Len(), maxSequences, "加载后候选表不应超过上限")
		assert.Equal(t, maxSequences, c.Len(), "加载后应正好装满上限")

		keys := make(map[string]struct{})
		for _, cand := range c.Candidates(1, maxSequences+10) {
			keys[cand.Key] = struct{}{}
		}
		// 最老的（LastSeen 最小）应被淘汰，最新的应保留。
		assert.NotContains(t, keys, "tool-a-0→tool-b-0", "最老的条目应被淘汰")
		assert.Contains(t, keys,
			fmt.Sprintf("tool-a-%d→tool-b-%d", maxSequences*2-1, maxSequences*2-1),
			"最新的条目应保留")
	})
}
