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
# 或直接使用预置参数（root 密码非交互必填）
wzai init --yes --root-password '你的root密码'
```

模型 / API Key / 接入方式 / 适配器在启动后登录 WebUI 后台配置；如使用兼容参数 `--provider/--api-key/--adapter` 仍会按旧逻辑写入配置。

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
wzai init --force --root-password '你的root密码' --human-port 8011 --bot-port 8081
```

> 覆盖初始化会重新生成配置并执行数据库迁移与 `core auth bootstrap-root`；root 密码通过 stdin 传入，不写入配置或 meta。如只想修改端口，也可直接编辑配置文件。

或直接编辑 `wzai.yaml` 的 `plugin_configs.webui.addr` 与 `config/bot_config.toml` 的 `[http] port`（旧 bot 布局位于 `human/config/bot_config.toml`）。

## 控制台输入后没有管理员权限

`stdin` 适配器产生的用户 ID 固定为 `stdin`。请确保 `wzai.yaml` 中：

```yaml
owners:
  - "stdin"
```

默认 `init` 不再预置适配器（`adapters: {}`），可在 WebUI 后台添加；显式传 `--adapter stdin` 时向导会自动这样配置。

## 无法登录后台 / 数据库初始化失败

- 正常 `wzai init` 会依次执行 `wzai core db migrate` 与 `wzai core auth bootstrap-root --username <rootUser> --password-stdin` 创建 root 账号；失败时会非 0 退出但保留已生成的配置，修复后重试 `wzai start` 或 `wzai init --force`。
- 若初始化时使用了 `--skip-db` 或 `WZAI_SKIP_DB_INIT=1`，数据库与 root 账号尚未创建：在部署目录执行 `bin/wzai core db migrate`，再执行 `bin/wzai core auth bootstrap-root --username root --password-stdin`（交互输入密码），或直接重新运行 `wzai init --force`。
- PostgreSQL 请确认 `config/bot_config.toml` 的 `[database] type = "postgres"` 与 `dsn` 正确（也支持 `WZAI_DATABASE_URL` / `WZAI_DB_TYPE` 覆盖）；`wzai config show` 只显示数据库类型，不会打印 DSN 密码。

## OneBot v11 连不上

- 默认 `adapters: {}`，需在 wzai WebUI 后台配置接入方式；兼容参数 `--adapter onebot11-ws|onebot11-reverse` 可按旧逻辑预置。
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
wzai init --force --dir ./my-wzai --root-password '你的root密码'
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