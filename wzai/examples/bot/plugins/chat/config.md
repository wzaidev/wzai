---
- key: base.enable_groups
  label: 允许群聊触发
  type: switch
  defaultValue: true
  description: 是否响应群消息
- key: base.enable_private
  label: 允许私聊触发
  type: switch
  defaultValue: true
- key: base.trigger_prefix
  label: 触发前缀
  type: text
  placeholder: 留空表示所有消息都触发
- key: base.cooldown_ms
  label: 冷却毫秒
  type: number
  defaultValue: 3000
- key: base.max_history
  label: 上下文条数
  type: number
  defaultValue: 40
- key: personalization.persona
  label: 人格设定
  type: textarea
  placeholder: 描述机器人的人格/风格
- key: personalization.nickname
  label: 显示昵称
  type: text
---
# 聊天插件配置

此页面通过 `config.md` 声明式生成，保存后立即热更新生效。

- 勾选表中开关型字段为 switch
- API 密钥等敏感字段应使用 `secret` 类型

```mioku-fields
base.enable_groups
base.enable_private
base.trigger_prefix
```
