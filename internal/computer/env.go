// 本文件实现沙盒子子进程的环境清洗（对应 Hermes tools/code_execution_env.py）。
//
// 背景：电脑沙盒把命令跑在宿主用户的权限下，命令虽然被限制在工作目录里，
// 但如果子进程继承了宿主全部环境变量，模型只要执行一条 `env` 就能把
// API key、数据库 DSN、Webhook 地址等凭据读出来 —— 文件边界守住了，
// 凭据边界却没守住。
//
// 通用规则（安全前缀 / 凭据特征 / Windows 必需名单 / 精确白名单 / Scrub）
// 已经抽到 internal/safenv，本包只保留**沙盒专属**的部分：
// 透传入口 WZAI_SANDBOX_PASSTHROUGH 与它的解析。
package computer

import (
	"strings"

	"github.com/maibot/maibot/internal/safenv"
)

// EnvPassthrough 是显式透传入口。
//
// 宿主环境里这个变量的值是一串环境变量名（逗号 / 分号 / 空白分隔），
// 这些变量会被原样带进沙盒子进程。对应 Hermes 的 env_passthrough（skill/config 声明透传）。
//
// 注意：名字含凭据特征的变量**不能**靠它透传（清洗第 1 步优先）。
//
// ⚠️ 这与 internal/agent 的 WZAI_AGENT_PASSTHROUGH 是**两个不同的变量** ✓：
// 沙盒与 ACP 各用一个，不要混用。
const EnvPassthrough = "WZAI_SANDBOX_PASSTHROUGH"

// scrubEnv 按“秘密剔除 + 安全白名单”的口径清洗沙盒子进程环境。
//
// base 是宿主环境（通常来自 safenv.EnvironMap()）；返回 "KEY=VALUE" 形式的列表，
// 可直接赋给 exec.Cmd.Env。返回结果按名字排序，保证可复现。
func scrubEnv(base map[string]string) []string {
	return safenv.Scrub(base, passthroughEnvNames(base))
}

// passthroughEnvNames 解析显式透传名单（宿主环境里的 EnvPassthrough 变量）。
func passthroughEnvNames(base map[string]string) []string {
	raw, ok := lookupEnvName(base, EnvPassthrough)
	if !ok {
		return nil
	}
	return safenv.SplitNames(raw)
}

// lookupEnvName 按名字查环境变量（大小写不敏感，Windows 上环境变量名不敏感）。
func lookupEnvName(base map[string]string, name string) (string, bool) {
	if value, ok := base[name]; ok {
		return value, true
	}
	upper := strings.ToUpper(name)
	for key, value := range base {
		if strings.ToUpper(key) == upper {
			return value, true
		}
	}
	return "", false
}
