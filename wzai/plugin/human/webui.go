package human

// 本文件声明 human 插件的 WebUI 页面（配置在 WebUI 中编辑）。

import (
	servicewebui "github.com/wzai/wzai/service/webui"
)

// webuiPage 返回 human 插件的 WebUI 页面声明。
func webuiPage() servicewebui.PluginPage {
	return servicewebui.PluginPage{
		Plugin:      pluginName,
		Title:       "人格与记忆",
		Path:        "/plugins/human",
		Icon:        "lucide:sparkles",
		Desc:        "聊天人格、长期记忆、技能、触发器、命令审批",
		ConfigNames: []string{"base"},
	}
}
