// 本文件覆盖沙盒子子进程的环境清洗（对应 Hermes tools/code_execution_env.py）：
//   - 纯函数层：凭据类变量被剔除，安全前缀/平台必需变量/显式白名单保留；
//   - 端到端层：真的起一条命令打印环境变量，确认宿主的秘密传不下去。
package computer

import (
	"context"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// envDumpCommand 返回一条打印全部环境变量的命令。
func envDumpCommand() string {
	if runtime.GOOS == "windows" {
		return "cmd /c set"
	}
	return "/usr/bin/env"
}

// TestScrubEnvRemovesSecretsAndKeepsSafePrefixes 验证清洗规则本身：
//
//   - 名字含凭据特征（KEY/TOKEN/SECRET/…）的变量一律剔除，
//     **显式透传也不能豁免**（与 Hermes 的规则顺序一致：秘密屏蔽在 passthrough 之后）；
//   - 安全前缀（PATH/HOME/TEMP/…）保留；
//   - Windows 必需名单（SYSTEMROOT/COMSPEC/PATHEXT/…）保留；
//   - 显式白名单（WZAI_SANDBOX_PASSTHROUGH）里的变量保留；
//   - 其它变量（HTTP_PROXY 等）默认丢弃。
func TestScrubEnvRemovesSecretsAndKeepsSafePrefixes(t *testing.T) {
	base := map[string]string{
		"PATH":                     "/usr/local/bin:/usr/bin",
		"HOME":                     "/home/user",
		"TEMP":                     `C:\Users\user\AppData\Local\Temp`,
		"HTTP_PROXY":               "http://proxy.local:8080",
		"CUSTOM_SETTING":           "custom-value",
		"WZAI_TEST_FAKE_API_KEY":   "super-secret-value",
		"GITHUB_TOKEN":             "ghp_example_token",
		"DB_DSN":                   "postgres://user:pass@host/db",
		"WZAI_SANDBOX_PASSTHROUGH": "HTTP_PROXY,CUSTOM_SETTING,WZAI_TEST_FAKE_API_KEY",
	}

	out := scrubEnv(base)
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
		windowsEnv := scrubEnv(map[string]string{
			"SYSTEMROOT": `C:\Windows`,
			"COMSPEC":    `C:\Windows\system32\cmd.exe`,
			"PATHEXT":    ".COM;.EXE;.BAT;.CMD",
			"PATH":       `C:\Windows\system32`,
		})
		joinedWindows := strings.Join(windowsEnv, "\n")
		assert.Contains(t, joinedWindows, `SYSTEMROOT=C:\Windows`, "Windows 必需变量应保留")
		assert.Contains(t, joinedWindows, `COMSPEC=C:\Windows\system32\cmd.exe`, "Windows 必需变量应保留")
		assert.Contains(t, joinedWindows, "PATHEXT=", "Windows 必需变量应保留")
	}
}

// TestSandboxCommandDoesNotInheritHostSecrets 是端到端验证：
// 真的起一条命令打印环境变量，确认宿主的秘密变量没有传进子进程。
//
// 这条比只测纯函数强 —— 它证明 bridge.go 里 cmd.Env 真的被设了，
// 而不是清洗函数写对了却没人调用。
func TestSandboxCommandDoesNotInheritHostSecrets(t *testing.T) {
	const secretName = "WZAI_TEST_HOST_API_KEY"
	const secretValue = "host-secret-must-not-leak"
	// 先确认宿主进程里确实有这个变量（否则下面的断言没有意义）。
	t.Setenv(secretName, secretValue)
	require.Equal(t, secretValue, os.Getenv(secretName), "宿主环境应先注入测试秘密")

	service := newHardeningServiceWithTimeout(t, 30)

	result, err := service.RunCommand(context.Background(), envDumpCommand())
	require.NoError(t, err, "打印环境变量的命令应执行成功")

	assert.NotContains(t, result.Stdout, secretValue, "子进程输出里不应出现宿主秘密")
	assert.NotContains(t, result.Stdout, secretName, "子进程输出里不应出现宿主秘密的变量名")

	// 清洗不是“把环境清空”：安全变量仍然要在（否则命令连 PATH 都找不到）。
	assert.Contains(t, result.Stdout, "PATH=", "子进程仍应拿到 PATH")
}
