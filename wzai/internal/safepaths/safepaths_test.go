// 本文件覆盖 internal/safepaths 的两件事：
//
//   - TestSafepathsRedirectTargetsExtractsTargetsOnly：命令里重定向目标的解析（只取目标）；
//   - TestSafepathsMatchKeepsExistingBehaviour：受保护路径的匹配语义（从 computer 搬家后逐字未变）。
package safepaths

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSafepathsRedirectTargetsExtractsTargetsOnly 验证重定向目标解析：
//
//   - `echo x > ~/.ssh/authorized_keys` ⇒ 只拿到目标，且 ~ 已展开成家目录；
//   - `cmd 2> err.log` ⇒ 只拿到 err.log（不含命令词）；
//   - `echo plain` ⇒ 没有目标（空）。
//
// 同时钉住**明确解析不了**的情形（宁可漏判也不误判 ⇒ 返回空 ⇒ 不拦）。
func TestSafepathsRedirectTargetsExtractsTargetsOnly(t *testing.T) {
	home, err := os.UserHomeDir()
	require.NoError(t, err, "应能取到用户家目录")

	cases := []struct {
		name    string
		command string
		want    []string
	}{
		{
			name:    "重定向到家目录下的凭据文件",
			command: "echo x > ~/.ssh/authorized_keys",
			want:    []string{filepath.Join(home, ".ssh", "authorized_keys")},
		},
		{
			name:    "带描述符前缀的重定向",
			command: "cmd 2> err.log",
			want:    []string{"err.log"},
		},
		{
			name:    "没有重定向",
			command: "echo plain",
			want:    nil,
		},
		{
			name:    "追加重定向",
			command: "cat a >> out.txt",
			want:    []string{"out.txt"},
		},
		{
			name:    "合并重定向",
			command: "cmd &> both.log",
			want:    []string{"both.log"},
		},
		{
			name:    "管道式重定向",
			command: "cmd >| pipe.log",
			want:    []string{"pipe.log"},
		},
		{
			name:    "描述符复制不是路径",
			command: "cmd 2>&1",
			want:    nil,
		},
		{
			name:    "带引号的命令整体放弃解析",
			command: `echo "x" > out.txt`,
			want:    nil,
		},
		{
			name:    "带转义的命令整体放弃解析",
			command: `echo a\>b`,
			want:    nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RedirectTargets(tc.command)
			assert.Equal(t, tc.want, got, "命令 %q 的重定向目标解析不符", tc.command)
			// 目标里不应出现命令词本身。
			for _, target := range got {
				assert.NotContains(t, target, "echo", "目标里不应混入命令词")
				assert.NotContains(t, target, "cmd", "目标里不应混入命令词")
			}
		})
	}
}

// TestSafepathsMatchKeepsExistingBehaviour 验证匹配语义（从 internal/computer 搬家后逐字未变）：
//
//   - `~/.ssh` 保护整个目录（以及目录下的文件）；
//   - `~/.bashrc` 只保护该文件（`.bashrc.bak` 不受影响）；
//   - `**/.git/config` 在任意位置生效；
//   - 裸 `~` 被拒（不能把整个家目录都保护掉）；
//   - 用户追加 / 移除条目按预期生效。
func TestSafepathsMatchKeepsExistingBehaviour(t *testing.T) {
	home, err := os.UserHomeDir()
	require.NoError(t, err, "应能取到用户家目录")

	// ① ~/.ssh 保护整个目录。
	assert.Equal(t, "~/.ssh", Match(filepath.Join(home, ".ssh"), nil, nil), "~/.ssh 本身应命中")
	assert.Equal(t, "~/.ssh", Match(filepath.Join(home, ".ssh", "authorized_keys"), nil, nil),
		"~/.ssh 下的文件应命中")

	// ② ~/.bashrc 只保护该文件。
	assert.Equal(t, "~/.bashrc", Match(filepath.Join(home, ".bashrc"), nil, nil), "~/.bashrc 应命中")
	assert.Equal(t, "", Match(filepath.Join(home, ".bashrc.bak"), nil, nil),
		"~/.bashrc.bak 不是 ~/.bashrc，不应命中")

	// ③ **/.git/config 在任意位置生效。
	assert.Equal(t, "**/.git/config", Match(filepath.Join(t.TempDir(), "repo", ".git", "config"), nil, nil),
		"任意位置的 .git/config 应命中")

	// ④ 裸 ~ 被拒：家目录本身不受保护。
	_, ok := resolveEntry("~")
	assert.False(t, ok, "裸 ~ 不应被解析成规则")
	assert.Equal(t, "", Match(home, nil, nil), "家目录本身不应被保护")
	assert.Equal(t, "", Match(filepath.Join(home, "notes.txt"), nil, nil), "家目录下的普通文件不应被保护")

	// ⑤ 用户追加 / 移除条目。
	workspace := filepath.Join(t.TempDir(), "workspace")
	extraEntry := filepath.Join(workspace, "secrets")
	assert.Equal(t, "", Match(filepath.Join(workspace, "notes.txt"), nil, nil), "默认不保护普通路径")
	assert.Equal(t, extraEntry,
		Match(filepath.Join(workspace, "secrets", "id_rsa"), []string{extraEntry}, nil),
		"用户追加的条目应生效")
	assert.Equal(t, "", Match(filepath.Join(home, ".ssh", "authorized_keys"), nil, []string{"~/.ssh"}),
		"用户移除的条目应不再命中")
}
