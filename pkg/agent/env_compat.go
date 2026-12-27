package agent

// env_compat.go —— 旧环境变量名的兼容层（集中在本包内的单独文件里）。
//
// ## 为什么需要这一层
//
// 实例目录与资源目录原先由 MAIBOT_INSTANCE_DIR / MAIBOT_RESOURCE_DIR 指定，
// 品牌改名后新名字是 WZAI_INSTANCE_DIR / WZAI_RESOURCE_DIR。
// 但这些变量可能出现在用户的启动脚本、容器编排文件、CI 配置里 ——
// 直接改名会让老部署**静默失效**（找不到实例目录，数据库落到别处）。
//
// 所以这里保留旧名作为**弃用别名**：
//   - 新名优先（WZAI_* > MAIBOT_* > Options 里的字段）；
//   - 命中旧名时打一条 deprecation 告警（不能静默 —— 用户需要知道该改名了）；
//   - 告警**每个变量只打一次**（不能每次调用都刷屏，那会把日志淹掉）。
//
// 注意：internal/paths 里的同名环境变量由别的负责人处理（要动数据库/日志
// 文件名迁移）。本包只负责「读取」这两个变量时的优先级与告警。

import (
	"os"
	"strings"
	"sync"

	"github.com/maibot/maibot/internal/common/logger"
)

// 新旧环境变量名。
//
// 新名优先；旧名是弃用别名，仅为向后兼容保留。
const (
	// EnvInstanceDir 是实例目录的新环境变量名。
	EnvInstanceDir = "WZAI_INSTANCE_DIR"
	// EnvResourceDir 是只读资源目录的新环境变量名。
	EnvResourceDir = "WZAI_RESOURCE_DIR"
)

// 旧环境变量名（弃用别名）。
const (
	// legacyEnvInstanceDir 是实例目录的旧环境变量名（已弃用）。
	legacyEnvInstanceDir = "MAIBOT_INSTANCE_DIR"
	// legacyEnvResourceDir 是只读资源目录的旧环境变量名（已弃用）。
	legacyEnvResourceDir = "MAIBOT_RESOURCE_DIR"
)

// 目录来源标记（供调用方与测试判断「这个值是从哪来的」）。
const (
	// sourceNone 表示没有任何来源（未设置环境变量且选项为空）。
	sourceNone = ""
	// sourceOptions 表示来自调用方传入的 Options 字段。
	sourceOptions = "options"
	// sourceEnvNew 表示来自新环境变量名。
	sourceEnvNew = "env:new"
	// sourceEnvLegacy 表示来自旧（弃用）环境变量名。
	sourceEnvLegacy = "env:legacy"
)

// deprecationMu 保护去重状态。
//
// 告警必须「每个变量只打一次」：prepareInstanceDir 在每次 Start 时都会被调用，
// 逐次告警会把日志刷满，真正的告警反而被淹没。
var deprecationMu sync.Mutex

// deprecationWarnings 记录每个旧变量名**实际发出**的弃用告警条数（正常恒为 1）。
//
// 它同时是「可观察的记录」：除了写日志，这里还留一份可查询的痕迹，
// 这样测试与排障都能确认「旧名确实被报告过」，而不是只能去翻日志文件。
var deprecationWarnings = map[string]int{}

// internalWrites 记录由本包自己写进去的旧变量名与值。
//
// 用途：兼容层会把解析出的目录同时写进「新名」与 paths 实际读取的变量名
// （改名过渡期 paths 可能仍在读旧名）。那是我们自己写的，不是用户设置的，
// 所以**不能**因此报一条「用户还在用旧变量」的弃用告警 ——
// 否则用户明明已经改好了，告警却还在刷。
var internalWrites = map[string]string{}

// markInternalWrite 记录一次由本包写下的旧变量值。
func markInternalWrite(name, value string) {
	if name == "" {
		return
	}
	deprecationMu.Lock()
	defer deprecationMu.Unlock()
	internalWrites[name] = value
}

// isInternalWrite 判断某个旧变量值是否是本包自己写进去的。
func isInternalWrite(name, value string) bool {
	deprecationMu.Lock()
	defer deprecationMu.Unlock()
	written, ok := internalWrites[name]
	return ok && written == value
}

// warnLegacyEnvOnce 对某个旧环境变量名打一次弃用告警。
//
// 第二次及以后调用**不再**告警（避免刷屏），但仍然返回 true，
// 让调用方知道「这个值来自旧变量」。
//
// 注意：deprecationWarnings 统计的是**真正发出的告警条数**（正常恒为 1），
// 不是命中次数 —— 命中次数可以有很多次，但告警只能有一条。
func warnLegacyEnvOnce(name string) bool {
	deprecationMu.Lock()
	defer deprecationMu.Unlock()
	if deprecationWarnings[name] > 0 {
		// 已经告警过了：不再刷屏。
		return true
	}
	deprecationWarnings[name]++
	logger.Get("pkg.agent").Warnf(
		"环境变量 %s 已弃用，请改用 %s（本次仍按旧变量生效，仅此一次告警）", name, newEnvNameFor(name))
	return true
}

// newEnvNameFor 返回旧变量名对应的新变量名。
func newEnvNameFor(legacy string) string {
	switch legacy {
	case legacyEnvInstanceDir:
		return EnvInstanceDir
	case legacyEnvResourceDir:
		return EnvResourceDir
	default:
		return strings.TrimPrefix(legacy, "MAIBOT_")
	}
}

// lookupDirEnv 按「新名 > 旧名」的优先级读取目录类环境变量。
//
// 返回值：
//   - value：生效的目录（未设置任何环境变量时为空）；
//   - fromLegacy：是否来自旧（弃用）变量名 —— 调用方据此决定要不要告警。
//
// 命中旧名时**在这里**就打弃用告警（保证「不能静默」），
// 并且只打一次（见 warnLegacyEnvOnce）。
func lookupDirEnv(newName, legacyName string) (value string, fromLegacy bool) {
	if v := strings.TrimSpace(os.Getenv(newName)); v != "" {
		return v, false
	}
	if v := strings.TrimSpace(os.Getenv(legacyName)); v != "" {
		// 只有「用户自己设的」旧变量才值得报弃用告警；
		// 本包自己写进去的（兼容层回写）不报 —— 否则用户改完名后告警还在刷。
		if !isInternalWrite(legacyName, v) {
			warnLegacyEnvOnce(legacyName)
		}
		return v, true
	}
	return "", false
}

// resolveDir 按优先级解析目录：新名 > 旧名 > 调用方选项。
//
// 返回生效的目录与来源标记（sourceEnvNew / sourceEnvLegacy / sourceOptions）。
func resolveDir(newName, legacyName, optionsDir string) (dir string, source string) {
	if v, legacy := lookupDirEnv(newName, legacyName); v != "" {
		if legacy {
			return v, sourceEnvLegacy
		}
		return v, sourceEnvNew
	}
	if v := strings.TrimSpace(optionsDir); v != "" {
		return v, sourceOptions
	}
	return "", sourceNone
}

// resolveInstanceDir 按优先级解析实例目录：新名 > 旧名 > Options.InstanceDir。
func resolveInstanceDir(optionsDir string) (dir string, source string) {
	return resolveDir(EnvInstanceDir, legacyEnvInstanceDir, optionsDir)
}

// resolveResourceDir 按优先级解析资源目录：新名 > 旧名 > Options.ResourceDir。
func resolveResourceDir(optionsDir string) (dir string, source string) {
	return resolveDir(EnvResourceDir, legacyEnvResourceDir, optionsDir)
}

// legacyEnvWarningCount 返回某个旧变量名累计发出的弃用告警次数。
//
// 正常情况下恒为 1（只告警一次）；测试用它断言「不会每次调用都刷屏」。
func legacyEnvWarningCount(legacyName string) int {
	deprecationMu.Lock()
	defer deprecationMu.Unlock()
	return deprecationWarnings[legacyName]
}

// resetLegacyEnvWarnings 清空弃用告警记录（供测试隔离用例）。
func resetLegacyEnvWarnings() {
	deprecationMu.Lock()
	defer deprecationMu.Unlock()
	deprecationWarnings = map[string]int{}
}
