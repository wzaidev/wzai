// Package runtime 内置命名 Hook 目录注册器。
//
// 对应 Python 版 plugin_runtime/hook_catalog.py：
// 各业务模块向注册中心写入 Hook 规格，这里汇总内置注册器。
package runtime

import "sync"

// HookSpecRegistrar 是单个业务模块向注册中心写入 Hook 规格的注册器签名。
type HookSpecRegistrar func(registry *HookSpecRegistry) []HookSpec

var (
	registrarMu      sync.RWMutex
	customRegistrars []HookSpecRegistrar
)

// builtinHookSpecRegistrars 返回当前内置 Hook 规格注册器列表。
// Go 版按模块拆分注册函数；对应 Python 版 _get_builtin_hook_spec_registrars：
// chat / desktop_pet / emoji / jargon / expression / send_service / maisaka。
func builtinHookSpecRegistrars() []HookSpecRegistrar {
	return []HookSpecRegistrar{
		RegisterBuiltinChatHookSpecs,
	}
}

// RegisterExtraHookSpecRegistrar 追加外部模块的 Hook 注册器（供 app 组装层注入）。
func RegisterExtraHookSpecRegistrar(registrar HookSpecRegistrar) {
	registrarMu.Lock()
	defer registrarMu.Unlock()
	customRegistrars = append(customRegistrars, registrar)
}

// RegisterBuiltinHookSpecs 向注册中心写入全部内置 Hook 规格，返回本次注册的规格。
func RegisterBuiltinHookSpecs(registry *HookSpecRegistry) []HookSpec {
	registrarMu.RLock()
	registrars := append([]HookSpecRegistrar{}, builtinHookSpecRegistrars()...)
	registrars = append(registrars, customRegistrars...)
	registrarMu.RUnlock()

	registered := []HookSpec{}
	for _, registrar := range registrars {
		registered = append(registered, registrar(registry)...)
	}
	return registered
}
