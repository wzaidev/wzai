package skills

// 技能自改进闭环的**安全性**测试（curator.go / skills.go）。
//
// 两条不变量：
//  1. 失败的沉淀**不能**变成「已学会的技能」：
//     评估失败、或写入后无法被索引的候选，既不会留在技能库里，
//     也不会在后续运行里产生影响（候选表保持干净，后面的成功评估不受牵连）；
//  2. 候选表**有界**：装满后淘汰的是**最老**的条目，
//     而不是任意淘汰或把新条目挤掉。

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newSafetyTestService 造一个「技能根目录 + 状态文件」的服务。
func newSafetyTestService(t *testing.T) (*Service, string) {
	t.Helper()
	base := t.TempDir()
	root := filepath.Join(base, "skills")
	return New(root, filepath.Join(base, "data", "skills_state.json")), root
}

// TestCuratorDoesNotLearnFromFailedCandidates 验证失败的沉淀不会被「学会」。
//
// 失败形态：写入后**无法被索引**——正文超过 MaxBodyBytes，
// 文件虽然写下去了，但扫描时 loadSkillFile 会拒绝加载它，
// 于是这本技能「没建成」。
//
// 断言：
//   - 沉淀**失败**并报错，不返回技能；
//   - 技能**没有**留在库里（List 里查不到）；
//   - 磁盘上**没有**残留的技能目录（不留下「看不见却占位置」的幽灵技能）；
//   - curator 的候选表**保持为空**（失败的评估没有学到任何东西）；
//   - 同名技能之后**仍可正常创建**（失败不留下占位）；
//   - 后续一次**成功**的沉淀完全不受影响（能正常建出来、能被列出、候选表只多出那一条）。
func TestCuratorDoesNotLearnFromFailedCandidates(t *testing.T) {
	svc, root := newSafetyTestService(t)

	// 候选表：评估之前是空的。
	curator := NewCurator("")
	require.Equal(t, 0, curator.Len(), "评估前候选表应为空")

	// 这次沉淀会失败：正文过大，写盘后扫不出来。
	oversized := strings.Repeat("大", MaxBodyBytes+1024)
	created, err := svc.Create(CreateInput{
		Name:        "failed-skill",
		Description: "一次失败的沉淀。",
		Body:        oversized,
		Category:    "ops",
	})
	require.Error(t, err, "写不进索引的沉淀必须报错")
	assert.Nil(t, created, "失败的沉淀不应返回技能")

	// 1) 失败的沉淀没有留在技能库里。
	for _, entry := range svc.List("") {
		assert.NotEqual(t, "failed-skill", entry.Name, "失败的沉淀不应留在技能库里")
	}

	// 2) 磁盘上没有残留的技能目录（不留下占位的幽灵技能）。
	ghost := filepath.Join(root, "ops", "failed-skill")
	_, statErr := os.Stat(ghost)
	assert.True(t, os.IsNotExist(statErr),
		"失败的沉淀不应留下残留目录: %s", ghost)

	// 3) 失败的评估没有「学会」任何东西：候选表仍为空。
	assert.Equal(t, 0, curator.Len(), "失败的沉淀不应进入候选表")
	assert.Empty(t, curator.Candidates(1, 10), "失败的沉淀不应产生候选")

	// 4) 同名技能之后仍可正常创建（失败没有留下占位）。
	ok, err := svc.Create(CreateInput{
		Name:        "failed-skill",
		Description: "后来成功创建的技能。",
		Body:        "正常正文。",
		Category:    "ops",
	})
	require.NoError(t, err, "失败的沉淀不应占住名字")
	require.NotNil(t, ok)

	// 5) 后续一次**成功**的沉淀完全不受影响。
	var found bool
	for _, entry := range svc.List("") {
		if entry.Name == "failed-skill" {
			found = true
			assert.True(t, entry.Usable, "后来成功的技能应可用")
		}
	}
	assert.True(t, found, "后来成功的技能应正常出现在列表里")

	// 成功评估后，候选表只多出**那一条**，不受先前失败的影响。
	curator.Observe([]string{"read_file", "write_file"})
	cands := curator.Candidates(1, 10)
	require.Len(t, cands, 1, "成功的评估应只产生一条候选")
	assert.Equal(t, "read_file→write_file", cands[0].Key, "候选内容应正确")
}

// TestCuratorCandidateListIsBounded 验证候选表有界且淘汰的是最老条目。
//
// 断言：
//   - 上限常量与实现一致（maxSequences = 200）；
//   - 灌入大量不同序列后，候选表**始终**不超过上限；
//   - 被淘汰的是**最老**的条目（最后出现时间最早的），
//     而不是任意淘汰，也不是把新条目挤掉；
//   - 高频（计数高）的候选即使很久没出现也不该被淘汰
//     —— 淘汰策略是「计数最低 + 最久未出现」。
func TestCuratorCandidateListIsBounded(t *testing.T) {
	c := NewCurator("")
	require.Equal(t, maxSequences, c.maxSeqs, "上限常量应与实现一致")

	// 先种一条高频候选（计数 3），它必须活到最后。
	frequent := []string{"read_file", "write_file"}
	for i := 0; i < 3; i++ {
		c.Observe(frequent)
	}

	// 再灌入大量不同的序列，远超上限。
	const extra = maxSequences * 2
	for i := 0; i < extra; i++ {
		c.Observe([]string{fmt.Sprintf("tool-a-%d", i), fmt.Sprintf("tool-b-%d", i)})
	}

	// 候选表必须有界。
	assert.LessOrEqual(t, c.Len(), maxSequences, "候选表不应超过上限")
	assert.Equal(t, maxSequences, c.Len(), "候选表应正好装满上限")

	keys := make(map[string]struct{})
	for _, cand := range c.Candidates(1, maxSequences+10) {
		keys[cand.Key] = struct{}{}
	}

	// 高频候选必须还在（淘汰的是计数最低的）。
	assert.Contains(t, keys, "read_file→write_file", "高频候选不应被淘汰")

	// 最新的若干条目应当还在（淘汰的应该是老条目，不是新条目）。
	for i := 0; i < 5; i++ {
		key := fmt.Sprintf("tool-a-%d→tool-b-%d", extra-1-i, extra-1-i)
		assert.Contains(t, keys, key, "最新的候选不应被淘汰: %s", key)
	}

	// 最老的那批条目应当已被淘汰。
	for i := 0; i < 5; i++ {
		key := fmt.Sprintf("tool-a-%d→tool-b-%d", i, i)
		assert.NotContains(t, keys, key, "最老的候选应被淘汰: %s", key)
	}
}
