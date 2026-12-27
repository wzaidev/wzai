# 常见问题排查

## 先运行诊断

```bash
wzai doctor
# 源码仓库：node cli/bin/wzai.mjs doctor
```

它会列出环境、配置文件、资源目录、`bin/wzai` 二进制和端口问题，并区分「阻塞错误」与「警告」，同时显示识别到的部署布局（统一布局 / 旧 bot 布局 / 旧 core 布局）。

## 启动报错「未找到部署配置」

```text
未找到部署配置：...。请先运行 wzai init，或直接运行 wzai init --yes。
```

说明当前目录和 `.wzai/` 下都没有配置。执行：

```bash
wzai init
# 或直接使用预置参数
wzai init --yes --provider deepseek --api-key sk-xxx
```

## 模型不回复 / 报 401、模型不存在

- 检查 `<部署目录>/config/model_config.toml` 的 `api_key` 是否仍为 `your-api-key`；
- 检查 `base_url` 与 `model_identifier` 是否匹配服务商；
- 使用 `wzai config show` 确认脱敏后的配置，或 `wzai config edit` 修改；旧 bot 布局会自动指向 `human/config/model_config.toml`。

Ollama 本地模式需要先启动 Ollama 并拉取对应模型：

```bash
ollama pull qwen2.5:7b
```

## 端口占用

默认端口：

- wzai WebUI：`127.0.0.1:8080`（被占用时框架会自动选择空闲端口，日志会打印实际地址）
- Human Agent WebUI：`127.0.0.1:8010`

修改方式：

```bash
wzai init --force --human-port 8011 --bot-port 8081
```

或直接编辑 `wzai.yaml` 的 `plugin_configs.webui.addr` 与 `config/bot_config.toml` 的 `[http] port`（旧 bot 布局位于 `human/config/bot_config.toml`）。

## 控制台输入后没有管理员权限

`stdin` 适配器产生的用户 ID 固定为 `stdin`。请确保 `wzai.yaml` 中：

```yaml
owners:
  - "stdin"
```

向导在 `--adapter stdin` 模式下会自动这样配置。

## OneBot v11 连不上

- 正向 WS（`protocol: ws`）：wzai 会主动连接 `host:port`，请确认 NapCat / Lagrange 已开启正向 WS 服务且 token 一致；
- 反向 WS（`protocol: ws-reverse`）：wzai 在本机监听配置端口（默认 3001，路径 `/onebot`），请在 OneBot 实现里填写对应反向 WS 地址。

## 命令 `go` 找不到 / 编译失败

- 从源码启动或运行 `wzai build` 需要 Go 1.26+，并确保 `go` 在 PATH 中；
- 使用 npm 安装的 `wzai` 或 GitHub Releases 发布包时无需 Go（npm 版首次启动会自动下载预编译运行时）；
- 网络受限时可设置 Go 代理：

  ```bash
  go env -w GOPROXY=https://goproxy.cn,direct
  go env -w GOSUMDB=sum.golang.google.cn
  ```

## 文档构建失败

```bash
wzai docs build
# 或手动
cd docs
npm install
npm run build
```

## 需要完全重置部署目录

部署数据在 `.wzai/`（或你指定的目录），删除后重新初始化即可；如需保留记忆/数据库请先备份 `config/` 与 `data/`（旧 bot 布局为 `human/config/` 与 `human/data/`）。

```bash
# 示例：自定义部署目录
wzai init --force --dir ./my-wzai
```

## npm 安装版首次启动下载运行时失败

- 检查网络能否访问 `https://github.com/wzaidev/wzai/releases`（必要时配置代理）；
- 也可手动下载对应平台压缩包并解压后运行包内的 `node cli/bin/wzai.mjs start`；
- 下载的运行时只有一个二进制 `bin/wzai(.exe)`，缓存目录为 `~/.wzai/runtime/`，删除后可重新下载。

## 旧版部署目录还能用吗？

可以。CLI 会自动识别：

- 旧 bot 布局：`human/config/bot_config.toml`、`human/config/model_config.toml`、`human/data/`、`wzai.yaml` 中 `instance_dir: human`；
- 旧 core 布局：没有 `wzai.yaml`，只有根 `config/bot_config.toml` 与 `config/model_config.toml`。

`config show/validate/path/edit/doctor/start` 都会按对应布局工作；旧 core 布局启动时会自动改用 `bin/wzai core run` 并注入 `WZAI_INSTANCE_DIR`。重新执行 `wzai init --force` 可迁移为统一布局，但旧目录中的配置文件不会自动搬迁。