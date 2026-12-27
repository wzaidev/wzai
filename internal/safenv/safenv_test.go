// 本文件覆盖 internal/safenv 的清洗规则与名单解析。
//
//   - TestSafenvScrubRemovesSecretsAndKeepsSafePrefixes：清洗规则本身；
//   - TestSafenvSplitNamesAndIsSecretEnvName：名单解析与凭据名判定。
package safenv

import (
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestSafenvScrubRemovesSecretsAndKeepsSafePrefixes 验证清洗规则：
//
//   - 名字含凭据特征（KEY/TOKEN/SECRET/…）的变量一律剔除，
//     **显式透传也不能豁免**（与 Hermes 的规则顺序一致：秘密屏蔽在 passthrough 之后）；
//   - 安全前缀（PATH/HOME/TEMP/…）保留；
//   - Windows 必需名单（SYSTEMROOT/COMSPEC/PATHEXT/…）保留；
//   - 显式白名单里的变量保留；
//   - 其它变量（HTTP_PROXY 等）默认丢弃。
func TestSafenvScrubRemovesSecretsAndKeepsSafePrefixes(t *testing.T) {
	base := map[string]string{
		"PATH":                   "/usr/local/bin:/usr/bin",
		"HOME":                   "/home/user",
		"TEMP":                   `C:\Users\user\AppData\Local\Temp`,
		"HTTP_PROXY":             "http://proxy.local:8080",
		"CUSTOM_SETTING":         "custom-value",
		"WZAI_TEST_FAKE_API_KEY": "super-secret-value",
		"GITHUB_TOKEN":           "ghp_example_token",
		"DB_DSN":                 "postgres://user:pass@host/db",
	}

	out := Scrub(base, []string{"HTTP_PROXY", "CUSTOM_SETTING", "WZAI_TEST_FAKE_API_KEY"})
	joined := strings.Join(out, "\n")

	// 凭据类变量必须消失（值与名字都不该出现）。
	assert.NotContains(t, joined, "super-secret-value", "API key 的值不应透传")
	assert.NotContains(t, joined, "WZAI_TEST_FAKE_API_KEY", "API key 的变量名不应透传")
	assert.NotContains(t, joined, "ghp_example_token", "GitHub token 不应透传")
	assert.NotContains(t, joined, "GITHUB_TOKEN", "GitHub token 的变量名不应透传")
	assert.NotContains(t, joined, "postgres://user:pass@host/db", "数据库 DSN 不应透传")
	assert.NotContains(t, joined, "DB_DSN", "数据库 DSN 的变量名不应透传")

	// 安全前缀保留。
	assert.Contains(t, joined, "PATH=/usr/local/bin:/usr/bin", "PATH 应保留")
	assert.Contains(t, joined, "HOME=/home/user", "HOME 应保留")
	assert.Contains(t, joined, "TEMP=", "TEMP 应保留")

	// 显式白名单保留。
	assert.Contains(t, joined, "HTTP_PROXY=http://proxy.local:8080", "显式透传的变量应保留")
	assert.Contains(t, joined, "CUSTOM_SETTING=custom-value", "显式透传的变量应保留")

	// 平台必需名单：Windows 才有（缺 SYSTEMROOT / COMSPEC 时子进程起不来）。
	if runtime.GOOS == "windows" {
		windowsEnv := Scrub(map[string]string{
			"SYSTEMROOT": `C:\Windows`,
			"COMSPEC":    `C:\Windows\system32\cmd.exe`,
			"PATHEXT":    ".COM;.EXE;.BAT;.CMD",
			"PATH":       `C:\Windows\system32`,
		}, nil)
		joinedWindows := strings.Join(windowsEnv, "\n")
		assert.Contains(t, joinedWindows, `SYSTEMROOT=C:\Windows`, "Windows 必需变量应保留")
		assert.Contains(t, joinedWindows, `COMSPEC=C:\Windows\system32\cmd.exe`, "Windows 必需变量应保留")
		assert.Contains(t, joinedWindows, "PATHEXT=", "Windows 必需变量应保留")
	}
}

// TestSafenvSplitNamesAndIsSecretEnvName 验证名单解析与凭据名判定。
//
// 名单解析：逗号 / 分号 / 空白都是分隔符，空项直接跳过。
//
// 凭据名判定：名单与 Hermes 的 _SECRET_SUBSTRINGS 一致 ——
// 注意**不含单独的 "API"**（只含 "APIKEY"）：
// "API" 会误伤 RAPID / CAPITAL / SPACING 这类普通词，
// 与 Hermes 把 "PASS" 排除在外的理由相同（见 secretEnvSubstrings 的注释）。
func TestSafenvSplitNamesAndIsSecretEnvName(t *testing.T) {
	names := SplitNames("A, B;C  D,,E")
	assert.Equal(t, []string{"A", "B", "C", "D", "E"}, names, "应解析出 5 个名字，空项被跳过")

	assert.Nil(t, SplitNames(""), "空串应解析出空名单")
	assert.Nil(t, SplitNames("   "), "纯空白应解析出空名单")
	assert.Equal(t, []string{"ONLY"}, SplitNames("ONLY"), "单个名字应原样返回")

	assert.True(t, IsSecretEnvName("MY_API_KEY"), "含 KEY 的名字是凭据名")
	assert.True(t, IsSecretEnvName("GH_TOKEN"), "含 TOKEN 的名字是凭据名")
	assert.True(t, IsSecretEnvName("DB_DSN"), "含 DSN 的名字是凭据名")
	assert.True(t, IsSecretEnvName("my_apikey"), "凭据名判定不区分大小写")
	assert.False(t, IsSecretEnvName("PATH"), "PATH 不是凭据名")
	assert.False(t, IsSecretEnvName("HTTP_PROXY"), "HTTP_PROXY 不是凭据名")
	assert.False(t, IsSecretEnvName("MY_API"), "单独的 API 不是凭据特征（否则会误伤 RAPID/CAPITAL）")
}
