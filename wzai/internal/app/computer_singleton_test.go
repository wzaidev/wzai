package app

// 本文件钉住「电脑沙盒只应存在**一个**实例」这条**接线不变量**。
//
// 背景：原先 `internal/app/app.go` 与 `internal/app/wiring.go` **各 new 了一个**电脑沙盒 ✗
// ⇒ ①沙盒**起两次** ✗（两个进程盯同一个工作目录 + 两份状态文件 ✗）；
// ②关停时 `Stop` 的是**那个没人用的副本** ⇒
// **真正在用的那个永远不会被关停** ✗（进程 / 监听器留在后台 ✗）。
// 而工具注册走的是 `w.computerSvc` ✓ ⇒ 另一个副本从头到尾**没人用** ✓。
//
// 这类 bug 出在**接线层** ⇒ 用**源码扫描**当护栏是合适的 ✓
//（行为测试要拉起整个 System + 数据库 ⇒ 太重 ✓，而且测不到「有几个实例」✗）。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// appSourceFiles 返回 internal/app 包里的 Go 源文件（不含测试文件）。
func appSourceFiles(t *testing.T) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(".")
	require.NoError(t, err, "读不到 internal/app 目录")
	out := make(map[string]string)
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(".", name))
		require.NoError(t, err, "读不到 %s", name)
		out[name] = string(data)
	}
	require.NotEmpty(t, out, "没有找到任何源文件")
	return out
}

// TestComputerSandboxIsCreatedOnlyOnce 验证：
// `wiring.go` 里只有**主沙盒**一个 `computer.New(...)` 调用点；
// `subagent_worktree.go` 是唯一允许创建**临时隔离沙盒**的专用生命周期文件；
// 其他源文件（尤其 app.go）不得创建沙盒副本。
func TestComputerSandboxIsCreatedOnlyOnce(t *testing.T) {
	files := appSourceFiles(t)

	type site struct {
		file string
		line int
	}
	var sites []site
	for name, src := range files {
		for i, line := range strings.Split(src, "\n") {
			if strings.Contains(line, "computer.New(") {
				sites = append(sites, site{file: name, line: i + 1})
			}
		}
	}
	require.Len(t, sites, 2,
		"主沙盒只应有一个；隔离沙盒只应在专用 worktree 生命周期文件创建")

	byFile := map[string]int{}
	for _, item := range sites {
		byFile[item.file]++
	}
	assert.Equal(t, 1, byFile["wiring.go"],
		"主沙盒实例必须由 wiring 创建（工具注册走的是它）")
	assert.Equal(t, 1, byFile["subagent_worktree.go"],
		"worktree 隔离沙盒只应在专用会话生命周期里创建和停止")
}

// TestSystemDoesNotStartASecondComputerSandbox 验证：
// `app.go` 里**不再**对沙盒调用 `Start`（wiring 已经 Start 过了 ✓），
// 也**不再**自己 new 一个（见上一个用例 ✓）。
func TestSystemDoesNotStartASecondComputerSandbox(t *testing.T) {
	files := appSourceFiles(t)
	src, ok := files["app.go"]
	require.True(t, ok, "找不到 app.go")

	assert.False(t, strings.Contains(src, "computer.New("),
		"app.go 不得再创建沙盒实例（应接管 wiring 的那个）")
	assert.False(t, strings.Contains(src, "s.Computer.Start("),
		"沙盒已由 wiring 启动过；重复 Start 会起第二个进程")
	// 接管引用仍然要有 ✓（否则关停路径停不到真正在用的那个 ✓）。
	assert.True(t, strings.Contains(src, "s.Computer = w.computerSvc"),
		"System 必须接管 wiring 的沙盒引用，否则关停时停的是错的实例")
}
