package runtime

// Host 与 Runner 子进程之间传递的环境变量名称常量。
// 对应 Python 版 src/plugin_runtime/__init__.py。
//
// 命名统一为 `WZAI_` 前缀；旧前缀（`MAIBOT_`）作为**弃用别名**仍然可读，
// 兼容逻辑集中在 env_compat.go —— 这里是唯一出现新名字的文件。
const (
	// EnvIPCAddress 是 IPC 传输地址：stdio 或 host:port（TCP）。
	// 对应 ENV_IPC_ADDRESS。
	EnvIPCAddress = "WZAI_IPC_ADDRESS"

	// EnvSessionToken 是本次会话的认证令牌（每次 spawn / reload 重新生成）。
	// 对应 ENV_SESSION_TOKEN。
	EnvSessionToken = "WZAI_SESSION_TOKEN"

	// EnvPluginDirs 是 Runner 需要加载的插件目录列表（os.PathListSeparator 分隔）。
	// 对应 ENV_PLUGIN_DIRS。
	EnvPluginDirs = "WZAI_PLUGIN_DIRS"

	// EnvPluginTypeFilter 是 Runner 对插件 manifest plugin_type 的过滤模式。
	// 对应 ENV_PLUGIN_TYPE_FILTER。
	EnvPluginTypeFilter = "WZAI_PLUGIN_TYPE_FILTER"

	// EnvTrustedPluginDirs 是过滤插件类型时始终信任的插件根目录列表。
	// 对应 ENV_TRUSTED_PLUGIN_DIRS。
	EnvTrustedPluginDirs = "WZAI_TRUSTED_PLUGIN_DIRS"

	// EnvHostVersion 是 Runner 读取的 Host 应用版本号，用于 manifest 兼容性校验。
	// 对应 ENV_HOST_VERSION。
	EnvHostVersion = "WZAI_HOST_VERSION"

	// EnvHostPID 是 Host 进程 PID。
	// 对应 ENV_HOST_PID。
	EnvHostPID = "WZAI_HOST_PID"

	// EnvSDKVersion 是 Host 的 SDK 版本号（Runner 用它做 manifest 兼容性校验）。
	EnvSDKVersion = "WZAI_SDK_VERSION"

	// EnvForcePluginCompatibility 表示 Runner 是否跳过插件 Host / SDK 版本范围校验；
	// 值为 "1" 表示开启。对应 ENV_FORCE_PLUGIN_COMPATIBILITY。
	EnvForcePluginCompatibility = "WZAI_FORCE_PLUGIN_COMPATIBILITY"

	// EnvExternalPluginIDs 是 Runner 启动时可视为已满足的外部插件依赖版本映射（JSON 对象）。
	// 对应 ENV_EXTERNAL_PLUGIN_IDS。
	EnvExternalPluginIDs = "WZAI_EXTERNAL_PLUGIN_IDS"

	// EnvBlockedPluginReasons 是 Runner 启动时收到的拒绝加载插件原因映射（JSON 对象）。
	// 对应 ENV_BLOCKED_PLUGIN_REASONS。
	EnvBlockedPluginReasons = "WZAI_BLOCKED_PLUGIN_REASONS"

	// EnvRunnerGroup 是 Runner 所属运行时分组名称（builtin / third_party）。
	// 对应 ENV_RUNNER_GROUP。
	EnvRunnerGroup = "WZAI_RUNNER_GROUP"

	// EnvGlobalConfigSnapshot 是 Runner 启动时注入的全局配置快照（JSON 对象）。
	// 对应 ENV_GLOBAL_CONFIG_SNAPSHOT。
	EnvGlobalConfigSnapshot = "WZAI_GLOBAL_CONFIG_SNAPSHOT"
)

// 运行时分组名称，与 Python 版 _RUNTIME_GROUP_DESCRIPTIONS 对应。
const (
	GroupBuiltin    = "builtin"
	GroupThirdParty = "third_party"
)

// RuntimeGroupDescription 返回分组的人类可读描述。
func RuntimeGroupDescription(group string) string {
	switch group {
	case GroupBuiltin:
		return "核心插件（内置插件与适配器）"
	case GroupThirdParty:
		return "扩展插件（第三方扩展）"
	default:
		return ""
	}
}
