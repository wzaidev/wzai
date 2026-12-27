# 安全策略

## 支持的版本

| 版本 | 是否接收安全更新 |
| --- | --- |
| 最新 Release / `main` | ✅ |
| 旧版本 | ❌（请升级到最新版本） |

## 报告安全漏洞

**请不要在公开 Issue 中披露安全漏洞。**

请通过 GitHub 的私密漏洞报告功能提交：

1. 打开 https://github.com/wzaidev/wzai-next/security/advisories/new
2. 描述漏洞影响、复现步骤、受影响版本与可能的修复建议；
3. 如无法使用 GitHub 私密报告，可发送邮件至 `yeqiu6080@gmail.com`，标题注明 `[SECURITY] wzai-next`。

我们会尽快确认收到报告，评估影响并与你协调修复与披露时间。请在修复发布前避免公开漏洞细节。

## 安全提示

- **API Key / Token** 只保存在本地部署目录（如 `.wzai/human/config/model_config.toml`）或环境变量中，不要提交到仓库或分享截图时未脱敏；
- WebUI 默认绑定 `127.0.0.1`，首次使用请设置 root 密码；
- `[computer]` 电脑沙盒工具与命令执行审批默认关闭，请仅对可信模型/会话开启并配置 allowlist；
- 部署目录 `.wzai/`、`reference/` 与运行数据默认不会进入 Git，请不要强制添加。
