package webui

import (
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/maibot/maibot/internal/common/logger"
)

// WebUI 相关环境变量的新旧名称。
//
// 命名约定：产品名统一为小写 wzai，因此环境变量统一使用 WZAI_ 前缀；
// 旧的 MAIBOT_ 前缀作为弃用别名继续可读，但会打印一条迁移提示。
const (
	// EnvWebUIToken 是 WebUI 访问令牌的环境变量名。
	EnvWebUIToken = "WZAI_WEBUI_TOKEN"
	// legacyEnvWebUIToken 是旧的环境变量名（已弃用，仅为兼容保留）。
	legacyEnvWebUIToken = "MAIBOT_WEBUI_TOKEN"
)

// envCompat 实现“新名优先、旧名兜底”的环境变量兼容逻辑。
type envCompat struct {
	mu     sync.Mutex
	warned map[string]bool
	// warnHook 用于输出弃用告警；非 nil 时用它代替默认日志（便于测试观察）。
	warnHook func(legacy, replacement string)
}

// get 按新名优先、旧名兜底读取环境变量；命中旧名时告警一次。
func (c *envCompat) get(name, legacy string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	if legacy == "" {
		return ""
	}
	v := strings.TrimSpace(os.Getenv(legacy))
	if v == "" {
		return ""
	}
	c.warnOnce(legacy, name)
	return v
}

// warnOnce 同一个旧变量名只告警一次，避免每次调用都刷屏。
func (c *envCompat) warnOnce(legacy, replacement string) {
	c.mu.Lock()
	if c.warned == nil {
		c.warned = map[string]bool{}
	}
	if c.warned[legacy] {
		c.mu.Unlock()
		return
	}
	c.warned[legacy] = true
	c.mu.Unlock()

	msg := fmt.Sprintf("环境变量 %s 已弃用，请改用 %s", legacy, replacement)
	if c.warnHook != nil {
		c.warnHook(legacy, replacement)
		return
	}
	logger.Get("webui").Warn(msg)
}

// webuiEnv 是包级默认实例，供各调用点复用（保证弃用告警只打印一次）。
var webuiEnv = &envCompat{}

// lookupEnv 按新名优先、旧名兜底读取环境变量；命中旧名时告警一次。
func lookupEnv(name, legacy string) string {
	return webuiEnv.get(name, legacy)
}
