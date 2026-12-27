# wzai-next CLI

零运行时依赖的 Node.js（ESM）命令行工具，负责 wzai-next 的开箱向导、启动、诊断与构建。

```bash
node cli/bin/wzai.mjs init        # 交互式向导，生成 .wzai/
node cli/bin/wzai.mjs start       # 自动编译并按需启动
node cli/bin/wzai.mjs doctor      # 环境 / 配置 / 端口诊断
node cli/bin/wzai.mjs config show # 查看配置（API Key 脱敏）
```

完整参数与示例见仓库根目录 `README.md` 或文档站 `docs/cli.md`。

## 开发

```bash
node --test cli/test/*.test.mjs
node --check cli/bin/wzai.mjs
```

要求 Node.js 18+，无第三方依赖。
