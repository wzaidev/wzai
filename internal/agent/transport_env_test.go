// 本文件覆盖 ACP 子进程的环境清洗接线（规则在 internal/safenv）。
//
//   - TestACPChildEnvDoesNotInheritHostSecrets：ACP 子进程**不继承**宿主秘密，
//     但配置里显式写的变量一定在；
//   - TestACPChildEnvPassthroughListSemantics：显式透传名单的语义 ——
//     普通变量进得来，凭据特征名字的**进不来**（哪怕列在名单里）。
//
// 语义要点（两处透传**故意不同**）：
//   - 配置里显式写的 agent.env 键值对**永远保留**（哪怕名字像凭据）——
//     那是配置作者的明确意图；
//   - WZAI_AGENT_PASSTHROUGH 只是“宿主环境里的**变量名**名单”，
//     凭据特征的名字照样会被剔除（与沙盒那半一致）。
package agent

import (
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
)

// startEnvProbeTransport 启动一个“立刻退出”的 ACP 子进程，供环境断言用。
func startEnvProbeTransport(t *testing.T, env map[string]string) *StdioTransport {
	t.Helper()
	command, args := "true", []string(nil)
	if runtime.GOOS == "windows" {
		command, args = "cmd", []string{"/c", "exit", "0"}
	}
	cfg := config.AgentConfig{
		Enabled:        true,
		Command:        command,
		Args:           args,
		WorkDir:        t.TempDir(),
		TimeoutSeconds: 5,
		Env:            env,
	}
	transport, err := StartStdioTransport(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = transport.Close() })
	return transport
}

// TestACPChildEnvDoesNotInheritHostSecrets 验证 ACP 子进程拿到的环境：
//
//   - 宿主传下来的秘密变量**不在**里面（清洗生效）；
//   - 配置里显式写的变量**在**里面 —— 哪怕名字看着像凭据（配置是明确意图）。
func TestACPChildEnvDoesNotInheritHostSecrets(t *testing.T) {
	// 宿主环境：注入一个假秘密、一个假普通变量。
	const secretName = "WZAI_TEST_HOST_API_KEY"
	const secretValue = "host-secret-must-not-leak"
	t.Setenv(secretName, secretValue)
	t.Setenv("WZAI_TEST_HOST_PLAIN", "plain-host-value")
	// 显式透传入口：只透传普通变量（凭据特征的名字透传不了）。
	t.Setenv(EnvPassthrough, "WZAI_TEST_HOST_PLAIN")

	transport := startEnvProbeTransport(t, map[string]string{
		// 配置里显式写的变量：名字像凭据，但**必须保留**。
		"WZAI_TEST_CONFIG_TOKEN": "config-value-must-keep",
	})
	joined := strings.Join(transport.cmd.Env, "\n")

	// 宿主传下来的秘密变量不在里面。
	assert.NotContains(t, joined, secretValue, "宿主秘密的值不应进入 ACP 子进程")
	assert.NotContains(t, joined, secretName, "宿主秘密的变量名不应进入 ACP 子进程")

	// 显式透传的普通变量在。
	assert.Contains(t, joined, "WZAI_TEST_HOST_PLAIN=plain-host-value", "显式透传的变量应保留")

	// 配置里显式写的变量在（哪怕名字像凭据）。
	assert.Contains(t, joined, "WZAI_TEST_CONFIG_TOKEN=config-value-must-keep",
		"配置里显式写的变量应保留（配置是明确意图，与按名字透传不同）")

	// 安全变量仍在（清洗不是把环境清空）。
	assert.Contains(t, joined, "PATH=", "ACP 子进程仍应拿到 PATH")
}

// TestACPChildEnvPassthroughListSemantics 验证显式透传名单的语义：
//
//   - 名单里的**普通**变量进得来（显式透传生效）；
//   - 名单里**名字含凭据特征**的变量进不来 —— 清洗第 1 步优先，
//     与沙盒那半（internal/computer）保持一致。
func TestACPChildEnvPassthroughListSemantics(t *testing.T) {
	t.Setenv("WZAI_TEST_HOST_PLAIN", "plain-host-value")
	t.Setenv("WZAI_TEST_HOST_API_KEY", "secret-host-value")
	// 名单里两个都列上：普通变量应进，凭据特征名字的不该进。
	t.Setenv(EnvPassthrough, "WZAI_TEST_HOST_PLAIN,WZAI_TEST_HOST_API_KEY")

	transport := startEnvProbeTransport(t, nil)
	joined := strings.Join(transport.cmd.Env, "\n")

	// 普通变量进得来。
	assert.Contains(t, joined, "WZAI_TEST_HOST_PLAIN=plain-host-value", "名单里的普通变量应进入 ACP 子进程")
	// 凭据特征名字的进不来（哪怕列在名单里）。
	assert.NotContains(t, joined, "WZAI_TEST_HOST_API_KEY", "名单里的凭据名变量不应进入 ACP 子进程")
	assert.NotContains(t, joined, "secret-host-value", "名单里的凭据变量值不应进入 ACP 子进程")
}
