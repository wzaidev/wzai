package skills

// 技能索引与磁盘的一致性测试（skills.go / platform_state.go）。
//
// 两条不变量：
//  1. 内存索引（Service 的技能表）与磁盘上的 SKILL.md **完全一致**：
//     技能集合相同、目录相同、分类相同；重启（重新 New）后仍然一致；
//  2. 禁用状态在两个列表里表现不同：注入用的「可用列表」里没有禁用技能，
//     但管理端「全部列表」里仍然能看到它（只是标记为不可用）。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// diskSkillInfo 是从磁盘上读到的一本技能的关键信息。
type diskSkillInfo struct {
	// category 是技能所在的分类目录（扁平布局为空）。
	category string
	// dir 是技能目录的绝对路径。
	dir string
	// path 是 SKILL.md 的绝对路径。
	path string
}

// newIndexTestService 造一个「技能根目录 + 状态文件」的服务。
//
// 状态文件放在 skills 根目录**之外**（与生产布局一致：<实例>/data/…）。
func newIndexTestService(t *testing.T) (*Service, string, string) {
	t.Helper()
	base := t.TempDir()
	root := filepath.Join(base, "skills")
	statePath := filepath.Join(base, "data", "skills_state.json")
	return New(root, statePath), root, statePath
}

// scanDiskSkills 独立扫描磁盘上的技能（不依赖 Service 的索引）。
//
// 规则与生产扫描一致：含 SKILL.md 的目录就是一本技能，不再下钻它的子目录。
func scanDiskSkills(t *testing.T, root string) map[string]diskSkillInfo {
	t.Helper()
	out := make(map[string]diskSkillInfo)
	var walk func(dir string, depth int)
	walk = func(dir string, depth int) {
		if depth > 4 {
			return
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		hasSkillMD := false
		for _, entry := range entries {
			if !entry.IsDir() && entry.Name() == "SKILL.md" {
				hasSkillMD = true
				break
			}
		}
		if hasSkillMD {
			path := filepath.Join(dir, "SKILL.md")
			skill, err := loadSkillFile(root, path)
			if err != nil {
				return
			}
			out[skill.Name] = diskSkillInfo{
				category: skill.CategoryName,
				dir:      skill.Dir,
				path:     skill.Path,
			}
			return
		}
		for _, entry := range entries {
			if entry.IsDir() && !shouldSkipDir(entry.Name()) {
				walk(filepath.Join(dir, entry.Name()), depth+1)
			}
		}
	}
	walk(root, 0)
	return out
}

// assertIndexMatchesDisk 断言内存索引与磁盘完全一致。
func assertIndexMatchesDisk(t *testing.T, svc *Service, root string) {
	t.Helper()
	disk := scanDiskSkills(t, root)
	entries := svc.List("")
	index := make(map[string]diskSkillInfo, len(entries))
	for _, entry := range entries {
		index[entry.Name] = diskSkillInfo{
			category: entry.Category,
			dir:      entry.Dir,
			path:     entry.Path,
		}
	}

	// 技能集合必须完全相同（不多不少）。
	require.Equal(t, len(disk), len(index), "索引与磁盘的技能数量不一致")
	for name, diskInfo := range disk {
		indexInfo, ok := index[name]
		require.True(t, ok, "索引缺少技能 %q", name)
		assert.Equal(t, diskInfo.dir, indexInfo.dir, "技能 %q 的目录不一致", name)
		assert.Equal(t, diskInfo.category, indexInfo.category, "技能 %q 的分类不一致", name)
		// 索引指向的文件必须真的在磁盘上。
		_, err := os.Stat(indexInfo.path)
		assert.NoError(t, err, "技能 %q 的 SKILL.md 应存在于磁盘: %s", name, indexInfo.path)
	}
	for name := range index {
		assert.Contains(t, disk, name, "索引多出了磁盘上没有的技能 %q", name)
	}
}

// TestSkillIndexStaysConsistentWithDisk 验证索引与磁盘始终一致。
//
// 流程：创建多本技能 → 更新其中一本 → 删除其中一本 → 逐项比对索引与磁盘；
// 再用**同一个**根目录与状态文件新建一个服务（模拟重启），
// 断言重启后技能集合、禁用状态与使用统计都一致。
func TestSkillIndexStaysConsistentWithDisk(t *testing.T) {
	svc, root, statePath := newIndexTestService(t)

	// 三本技能：两本带分类，一本扁平布局。
	_, err := svc.Create(CreateInput{
		Name: "alpha-skill", Description: "甲技能", Body: "甲正文", Category: "ops",
	})
	require.NoError(t, err)
	_, err = svc.Create(CreateInput{
		Name: "beta-skill", Description: "乙技能", Body: "乙正文", Category: "ops",
	})
	require.NoError(t, err)
	_, err = svc.Create(CreateInput{
		Name: "gamma-skill", Description: "丙技能", Body: "丙正文",
	})
	require.NoError(t, err)

	// 创建后索引就应与磁盘一致。
	assertIndexMatchesDisk(t, svc, root)

	// 更新一本：索引应反映新正文。
	newBody := "甲正文（已更新）"
	updated, err := svc.Update("alpha-skill", UpdateInput{Body: &newBody})
	require.NoError(t, err)
	assert.Equal(t, newBody, updated.Body, "更新后索引里的正文应是新正文")
	assertIndexMatchesDisk(t, svc, root)

	// 磁盘上的文件也应同步更新。
	onDisk, err := os.ReadFile(filepath.Join(updated.Dir, "SKILL.md"))
	require.NoError(t, err)
	assert.Contains(t, string(onDisk), "已更新", "磁盘文件应包含更新后的正文")

	// 删除一本：索引与磁盘都应少一本。
	require.NoError(t, svc.Delete("beta-skill"))
	assertIndexMatchesDisk(t, svc, root)
	_, err = svc.Get("beta-skill")
	assert.Error(t, err, "被删除的技能不应还能读到")

	// 记录使用量与禁用状态（会写进 state.json）。
	svc.MarkUsed("alpha-skill")
	svc.MarkUsed("alpha-skill")
	_, err = svc.Toggle("gamma-skill", false)
	require.NoError(t, err)

	// state.json 必须已经落盘。
	_, err = os.Stat(statePath)
	require.NoError(t, err, "状态文件应已持久化")

	// 模拟重启：用同样的根目录与状态文件新建服务。
	reloaded := New(root, statePath)
	assertIndexMatchesDisk(t, reloaded, root)

	// 重启后技能集合不变。
	require.NoError(t, reloaded.Reload())
	names := make([]string, 0)
	for _, entry := range reloaded.List("") {
		names = append(names, entry.Name)
	}
	assert.ElementsMatch(t, []string{"alpha-skill", "gamma-skill"}, names, "重启后技能集合应一致")

	// 重启后禁用状态与使用统计都从 state.json 恢复。
	assert.Equal(t, []string{"gamma-skill"}, reloaded.DisabledNames(), "禁用状态应持久化")
	assert.Equal(t, 2, reloaded.UsageOf("alpha-skill").Count, "使用次数应持久化")
	assert.Equal(t, 0, reloaded.UsageOf("gamma-skill").Count, "未使用的技能次数应为 0")
}

// TestSkillListHonoursEnabledState 验证禁用状态在两个列表里的表现不同。
//
// 表驱动覆盖「禁用」与「启用」两种状态：
//   - 注入用的可用列表（Available / IndexBlock）里，禁用技能**不出现**；
//   - 管理端的全部列表（List）里，禁用技能**仍然出现**，但 Usable 为 false。
func TestSkillListHonoursEnabledState(t *testing.T) {
	cases := []struct {
		name            string
		disabled        bool
		wantInAvailable bool
	}{
		{"启用中", false, true},
		{"已禁用", true, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, _, _ := newIndexTestService(t)

			_, err := svc.Create(CreateInput{
				Name: "alpha-skill", Description: "甲技能", Body: "甲正文", Category: "ops",
			})
			require.NoError(t, err)
			_, err = svc.Create(CreateInput{
				Name: "beta-skill", Description: "乙技能", Body: "乙正文", Category: "ops",
			})
			require.NoError(t, err)

			if tc.disabled {
				_, err = svc.Toggle("alpha-skill", false)
				require.NoError(t, err)
			}

			// 1) 注入用的可用列表：禁用技能不出现。
			available := svc.Available()
			availableNames := make([]string, 0, len(available))
			for _, entry := range available {
				availableNames = append(availableNames, entry.Name)
			}
			if tc.wantInAvailable {
				assert.Contains(t, availableNames, "alpha-skill", "启用技能应出现在可用列表")
			} else {
				assert.NotContains(t, availableNames, "alpha-skill", "禁用技能不应出现在可用列表")
			}
			// 另一本技能始终可用。
			assert.Contains(t, availableNames, "beta-skill", "未禁用的技能应出现在可用列表")

			// 2) 注入用的索引块：同样不出现禁用技能。
			block := svc.IndexBlock(20)
			if tc.wantInAvailable {
				assert.Contains(t, block, "alpha-skill", "启用技能应出现在注入索引")
			} else {
				assert.NotContains(t, block, "alpha-skill", "禁用技能不应出现在注入索引")
			}
			assert.Contains(t, block, "beta-skill", "未禁用的技能应出现在注入索引")

			// 3) 管理端「全部列表」：禁用技能仍然列出，但标记为不可用。
			all := svc.List("")
			allNames := make([]string, 0, len(all))
			usableByName := map[string]bool{}
			for _, entry := range all {
				allNames = append(allNames, entry.Name)
				usableByName[entry.Name] = entry.Usable
			}
			assert.Contains(t, allNames, "alpha-skill", "管理端列表应始终包含该技能")
			assert.Contains(t, allNames, "beta-skill", "管理端列表应包含全部技能")
			assert.Equal(t, tc.wantInAvailable, usableByName["alpha-skill"], "Usable 标记应正确")

			// 4) IsEnabled 与列表口径一致。
			assert.Equal(t, tc.wantInAvailable, svc.IsEnabled("alpha-skill"), "IsEnabled 应与列表一致")

			// 5) 重新启用后立刻回到可用列表。
			if tc.disabled {
				_, err = svc.Toggle("alpha-skill", true)
				require.NoError(t, err)
				names := make([]string, 0)
				for _, entry := range svc.Available() {
					names = append(names, entry.Name)
				}
				assert.Contains(t, names, "alpha-skill", "重新启用后应回到可用列表")
				assert.True(t, strings.Contains(svc.IndexBlock(20), "alpha-skill"), "重新启用后应回到注入索引")
			}
		})
	}
}
