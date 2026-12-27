package skills

// 技能库的安全性与健壮性测试（skills.go / install.go）。
//
// 覆盖：
//   - 技能名路径穿越必须被拒绝（`../../evil`、绝对路径、带分隔符的名字等），
//     且技能绝不能写到技能根目录之外；
//   - 写入必须是原子的：成功后不留临时文件，内容完整不被截断；
//   - 并发创建/更新/删除不会把索引或磁盘状态搞坏（配合 -race 验证）。

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSkillNamePathTraversalRejected 验证危险技能名一律被拒绝。
//
// 表驱动覆盖：相对穿越（`../`）、Windows 风格穿越（`..\`）、
// 混合穿越（`a/../../b`）、绝对路径、空名、含分隔符的名字、
// 以及盘符形式的名字。
func TestSkillNamePathTraversalRejected(t *testing.T) {
	cases := []struct {
		name  string
		input string
	}{
		{"相对穿越", "../../evil"},
		{"Windows 相对穿越", `..\..\evil`},
		{"混合穿越", "a/../../b"},
		{"绝对 POSIX 路径", "/etc/passwd"},
		{"绝对 Windows 路径", `C:\Windows\System32`},
		{"空名", ""},
		{"纯空白", "   "},
		{"含正斜杠", "ops/deploy"},
		{"含反斜杠", `ops\deploy`},
		{"名字以 .. 开头", "..evil"},
		{"名字含 .. 段", "evil..thing"},
		{"名字含盘符", "C:evil"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			svc := New(root, filepath.Join(root, "..", "skills_state.json"))

			// 1) 名字校验层必须拒绝。
			err := validateName(tc.input)
			assert.Error(t, err, "技能名 %q 必须被拒绝", tc.input)

			// 2) 落库层（Create）同样必须拒绝，且不得报错后仍然写盘。
			_, err = svc.Create(CreateInput{
				Name:        tc.input,
				Description: "穿越测试",
				Body:        "正文",
			})
			assert.Error(t, err, "Create 必须拒绝技能名 %q", tc.input)

			// 3) 技能根目录之外不能出现任何新文件。
			outside := filepath.Join(filepath.Dir(root), "evil")
			_, statErr := os.Stat(outside)
			assert.True(t, os.IsNotExist(statErr), "技能根目录外不应出现目录: %s", outside)

			// 4) 技能根目录里也不能留下被拒名字对应的技能。
			assert.Empty(t, svc.List(""), "被拒绝的名字不应创建任何技能")
		})
	}
}

// TestSkillNameContainmentHelper 验证 ensureUnderRoot 的边界判定。
func TestSkillNameContainmentHelper(t *testing.T) {
	root := t.TempDir()

	// 根目录内的子路径：放行。
	assert.NoError(t, ensureUnderRoot(root, filepath.Join(root, "ops", "deploy")))

	// 根目录本身：拒绝（不能把技能写在根上）。
	assert.Error(t, ensureUnderRoot(root, root))

	// 根目录之外：拒绝。
	assert.Error(t, ensureUnderRoot(root, filepath.Join(filepath.Dir(root), "evil")))

	// 用 `..` 拼出来的路径即使字符串上看着在 root 里，解析后越界也拒绝。
	escape := filepath.Join(root, "..", "evil")
	assert.Error(t, ensureUnderRoot(root, escape))
}

// TestSkillWriteIsAtomic 验证技能文件写入是原子的。
//
// 断言：
//   - 写入成功后目录里只剩 SKILL.md，没有残留的临时文件；
//   - 文件内容完整（frontmatter + 正文都在，不是半截）；
//   - 连续多次更新同样不留临时文件。
func TestSkillWriteIsAtomic(t *testing.T) {
	root := t.TempDir()
	svc := New(root, filepath.Join(root, "..", "skills_state.json"))

	created, err := svc.Create(CreateInput{
		Name:        "atomic-skill",
		Description: "原子写测试",
		Body:        "第一版正文。",
	})
	require.NoError(t, err)

	dir := created.Dir
	assertNoTempFiles(t, dir)

	// 内容完整：frontmatter 与正文都在。
	raw, err := os.ReadFile(filepath.Join(dir, "SKILL.md"))
	require.NoError(t, err)
	content := string(raw)
	assert.Contains(t, content, "name: atomic-skill", "frontmatter 应完整")
	assert.Contains(t, content, "第一版正文。", "正文应完整写入")
	assert.NotContains(t, content, "\x00", "文件不应被截断")

	// 连续更新，每次都不应留下临时文件。
	for i := 0; i < 5; i++ {
		body := "第 " + string(rune('A'+i)) + " 版正文。"
		updated, err := svc.Update("atomic-skill", UpdateInput{Body: &body})
		require.NoError(t, err)
		assertNoTempFiles(t, updated.Dir)

		raw, err := os.ReadFile(filepath.Join(updated.Dir, "SKILL.md"))
		require.NoError(t, err)
		assert.Contains(t, string(raw), body, "更新后的正文应完整")
	}
}

// assertNoTempFiles 断言目录里除 SKILL.md 外没有残留的临时文件。
func assertNoTempFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, entry := range entries {
		name := entry.Name()
		if name == "SKILL.md" {
			continue
		}
		assert.False(t, strings.Contains(name, ".tmp"), "不应残留临时文件: %s", name)
	}
}

// TestSkillConcurrentCreateUpdateDelete 验证并发创建/更新/删除不会损坏技能库。
//
// N 个 goroutine 各自创建一本技能，随后并发更新与删除；
// 最终索引必须与磁盘一致：没有半截文件，也不丢技能，
// 并且每一步都不应因为并发而失败（Windows 上曾因文件占用偶发失败）。
func TestSkillConcurrentCreateUpdateDelete(t *testing.T) {
	root := t.TempDir()
	svc := New(root, filepath.Join(root, "..", "skills_state.json"))

	const workers = 8
	var wg sync.WaitGroup
	errCh := make(chan error, workers*3)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			name := "concurrent-skill-" + string(rune('a'+idx))
			if _, err := svc.Create(CreateInput{
				Name:        name,
				Description: "并发测试",
				Body:        "初始正文 " + name,
			}); err != nil {
				errCh <- err
				return
			}
			body := "更新正文 " + name
			if _, err := svc.Update(name, UpdateInput{Body: &body}); err != nil {
				errCh <- err
			}
			if err := svc.Delete(name); err != nil {
				errCh <- err
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		assert.NoError(t, err, "并发写不应失败")
	}

	// 所有并发创建的书都已被删除，索引里不应再有它们。
	require.NoError(t, svc.Reload())
	for i := 0; i < workers; i++ {
		name := "concurrent-skill-" + string(rune('a'+i))
		_, err := svc.Get(name)
		assert.Error(t, err, "技能 %s 应已被删除", name)
	}

	// 磁盘上不应残留半截文件或临时文件。
	var stray []string
	_ = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info == nil {
			return nil
		}
		if info.IsDir() {
			return nil
		}
		if strings.Contains(info.Name(), ".tmp") {
			stray = append(stray, path)
		}
		return nil
	})
	assert.Empty(t, stray, "并发写不应残留临时文件: %v", stray)
}
