package runtime

// 插件 IPC 环境变量的**弃用别名**兼容层。
//
// 这是整个 wzai 模块里**唯一**保留旧品牌名前缀的地方 ——
// 因为「认出还在用旧变量名的插件与部署」这件事**必须**写出旧名字。
// 等所有插件与部署都升级完，这个文件就可以删。
//
// 语义：
//   - **读**：新名优先，旧名兜底；命中旧名时打**一次性** deprecation 告警（不刷屏）。
//   - **写/注入**：宿主给子进程**同时注入新旧两套**（新名优先），
//     这样还没升级的插件继续可用 —— 这是「改名但不破坏生态」的关键。

import (
	"fmt"
	"os"
	"sync"
)

// 旧的环境变量名（弃用别名）。
const (
	legacyEnvIPCAddress               = "MAIBOT_IPC_ADDRESS"
	legacyEnvSessionToken             = "MAIBOT_SESSION_TOKEN"
	legacyEnvPluginDirs               = "MAIBOT_PLUGIN_DIRS"
	legacyEnvPluginTypeFilter         = "MAIBOT_PLUGIN_TYPE_FILTER"
	legacyEnvTrustedPluginDirs        = "MAIBOT_TRUSTED_PLUGIN_DIRS"
	legacyEnvHostVersion              = "MAIBOT_HOST_VERSION"
	legacyEnvHostPID                  = "MAIBOT_HOST_PID"
	legacyEnvSDKVersion               = "MAIBOT_SDK_VERSION"
	legacyEnvForcePluginCompatibility = "MAIBOT_FORCE_PLUGIN_COMPATIBILITY"
	legacyEnvExternalPluginIDs        = "MAIBOT_EXTERNAL_PLUGIN_IDS"
	legacyEnvBlockedPluginReasons     = "MAIBOT_BLOCKED_PLUGIN_REASONS"
	legacyEnvRunnerGroup              = "MAIBOT_RUNNER_GROUP"
	legacyEnvGlobalConfigSnapshot     = "MAIBOT_GLOBAL_CONFIG_SNAPSHOT"
)

// legacyEnvAliases 是「新名 → 旧名」的对应关系。
//
// 宿主注入子进程环境时**新旧两套都注入**；读取时**新名优先、旧名兜底**。
var legacyEnvAliases = map[string]string{
	EnvIPCAddress:               legacyEnvIPCAddress,
	EnvSessionToken:             legacyEnvSessionToken,
	EnvPluginDirs:               legacyEnvPluginDirs,
	EnvPluginTypeFilter:         legacyEnvPluginTypeFilter,
	EnvTrustedPluginDirs:        legacyEnvTrustedPluginDirs,
	EnvHostVersion:              legacyEnvHostVersion,
	EnvHostPID:                  legacyEnvHostPID,
	EnvSDKVersion:               legacyEnvSDKVersion,
	EnvForcePluginCompatibility: legacyEnvForcePluginCompatibility,
	EnvExternalPluginIDs:        legacyEnvExternalPluginIDs,
	EnvBlockedPluginReasons:     legacyEnvBlockedPluginReasons,
	EnvRunnerGroup:              legacyEnvRunnerGroup,
	EnvGlobalConfigSnapshot:     legacyEnvGlobalConfigSnapshot,
}

// legacyEnvWarned 保证每个旧变量名**只告警一次**（别刷屏）。
var legacyEnvWarned sync.Map

// LookupEnv 读取插件 IPC 环境变量：**新名优先，旧名兜底**。
//
// 命中旧名时打一条一次性 deprecation 告警。
func LookupEnv(name string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	legacy, ok := legacyEnvAliases[name]
	if !ok {
		return ""
	}
	v := os.Getenv(legacy)
	if v == "" {
		return ""
	}
	warnLegacyEnv(name, legacy)
	return v
}

// warnLegacyEnv 在命中旧环境变量名时打一条 deprecation 告警（每个名字只打一次）。
func warnLegacyEnv(newName, legacyName string) {
	if _, loaded := legacyEnvWarned.LoadOrStore(legacyName, struct{}{}); loaded {
		return
	}
	fmt.Fprintf(os.Stderr,
		"[弃用] 环境变量 %s 已更名，请改用 %s（旧名仍可用，但会告警）\n",
		legacyName, newName)
}

// appendEnvWithLegacy 把一个环境变量**连同它的旧名**一起追加到 env 切片。
//
// 这是「改名但不破坏插件生态」的落点：宿主注入两套，插件读哪套都拿得到。
func appendEnvWithLegacy(env []string, name, value string) []string {
	env = append(env, name+"="+value)
	if legacy, ok := legacyEnvAliases[name]; ok {
		env = append(env, legacy+"="+value)
	}
	return env
}
