import fs from 'node:fs'
import path from 'node:path'
import {
  DEPLOY_DIR, DEFAULT_BOT_PORT, DEFAULT_HUMAN_PORT, DEFAULT_ROOT_USER, DEFAULT_SQLITE_PATH, META_FILE,
  PLACEHOLDER_API_KEY, PROVIDERS, CLI_VERSION,
} from './constants.mjs'
import {
  copyTree, dirExists, ensureDir, fileExists, readText, templatePath, tomlString, writeText, yamlString,
} from './util.mjs'

/** 部署布局：新统一布局 + 两种旧布局（只读兼容）。 */
export const LAYOUT = {
  UNIFIED: 'unified',
  LEGACY_BOT: 'legacy-bot',
  LEGACY_CORE: 'legacy-core',
}

export function layoutLabel(layout) {
  if (layout === LAYOUT.UNIFIED) return 'wzai（统一布局：Bot + Human Agent）'
  if (layout === LAYOUT.LEGACY_BOT) return '旧 bot 布局（兼容：human/config）'
  if (layout === LAYOUT.LEGACY_CORE) return '旧 core 布局（兼容：config 根目录）'
  return '未知'
}

/** 旧接口兼容：所有模式现在都归一为统一运行时 wzai。 */
export function normalizeMode(mode) {
  const m = String(mode || 'wzai').toLowerCase()
  if (['wzai', 'unified', 'bot', 'core', 'full', 'all', 'agent'].includes(m)) return 'wzai'
  return null
}

export function normalizeAdapter(adapter) {
  const a = String(adapter || 'stdin').toLowerCase()
  if (['stdin', 'console', 'console-stdin'].includes(a)) return 'stdin'
  if (['onebot11', 'onebotv11', 'onebot11-ws', 'ws'].includes(a)) return 'onebot11-ws'
  if (['onebot11-reverse', 'onebotv11-reverse', 'ws-reverse', 'reverse'].includes(a)) return 'onebot11-reverse'
  return null
}

export function replaceTomlSectionLine(text, section, key, value) {
  const lines = text.split(/\r?\n/)
  const header = `[${section}]`
  let start = lines.findIndex((line) => line.trim() === header)
  if (start < 0) {
    lines.push('', header, `${key} = ${value}`, '')
    return lines.join('\n')
  }
  let end = lines.length
  for (let i = start + 1; i < lines.length; i++) {
    if (/^\s*\[/.test(lines[i])) {
      end = i
      break
    }
  }
  const re = new RegExp(`^\\s*${key.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')}\\s*=`)
  for (let i = start + 1; i < end; i++) {
    if (re.test(lines[i])) {
      lines[i] = `${key} = ${value}`
      return lines.join('\n')
    }
  }
  lines.splice(start + 1, 0, `${key} = ${value}`)
  return lines.join('\n')
}

export function patchBotConfig(template, options) {
  let text = template.replace(/\r\n/g, '\n')
  text = replaceTomlSectionLine(text, 'bot', 'nickname', tomlString(options.nickname))
  text = replaceTomlSectionLine(text, 'bot', 'platform', tomlString(options.platform || ''))
  if (options.qqAccount) {
    text = replaceTomlSectionLine(text, 'bot', 'qq_account', tomlString(options.qqAccount))
  }
  text = replaceTomlSectionLine(text, 'http', 'host', tomlString(options.host || '127.0.0.1'))
  text = replaceTomlSectionLine(text, 'http', 'port', String(options.humanPort || DEFAULT_HUMAN_PORT))
  if (options.database) {
    const db = options.database
    const dbType = db.type === 'postgres' ? 'postgres' : 'sqlite'
    text = replaceTomlSectionLine(text, 'database', 'type', tomlString(dbType))
    text = replaceTomlSectionLine(text, 'database', 'dsn', tomlString(dbType === 'postgres' ? db.dsn || '' : ''))
    if (dbType === 'sqlite') {
      text = replaceTomlSectionLine(text, 'database', 'sqlite_path', tomlString(db.sqlitePath || DEFAULT_SQLITE_PATH))
    }
  }
  return `${text.replace(/\s+$/, '')}\n`
}

export function renderModelConfig(options) {
  const provider = PROVIDERS[options.provider] || PROVIDERS.custom
  const providerName = options.providerName || provider.providerName
  const baseUrl = options.baseUrl || provider.baseUrl
  const model = options.model || provider.model
  const apiKey = options.apiKey || (provider.authType === 'none' ? '' : PLACEHOLDER_API_KEY)
  const authType = options.authType || provider.authType || 'bearer'
  const authHeaderName = authType === 'none' ? '' : 'Authorization'
  const authHeaderPrefix = authType === 'none' ? '' : 'Bearer'

  const task = (name, models, maxTokens, temperature, hardTimeout) => `[model_task_config.${name}]
model_list = [${models.map((m) => tomlString(m)).join(', ')}]
max_tokens = ${maxTokens}
temperature = ${temperature}
selection_strategy = 'balance'
hard_timeout = ${hardTimeout}
`
  return `# wzai model configuration
# 可在 WebUI 或直接编辑本文件调整模型与 API Key；保存后运行中的服务会自动热重载。

[[api_providers]]
name = ${tomlString(providerName)}
base_url = ${tomlString(baseUrl)}
api_key = ${tomlString(apiKey)}
client_type = 'openai'
auth_type = ${tomlString(authType)}
auth_header_name = ${tomlString(authHeaderName)}
auth_header_prefix = ${tomlString(authHeaderPrefix)}
auth_query_name = 'api_key'
organization = ''
project = ''
model_list_endpoint = '/models'
reasoning_parse_mode = 'auto'
tool_argument_parse_mode = 'auto'
max_retry = 3
timeout = 120
retry_interval = 4

[api_providers.default_headers]

[api_providers.default_query]

[[models]]
model_type = 'llm'
model_identifier = ${tomlString(model)}
name = ${tomlString(model)}
api_provider = ${tomlString(providerName)}
price_in = 0.0
cache_price_in = 0.0
price_out = 0.0
price_periods = []
send_temperature = true
force_stream_mode = false
visual = false

[models.extra_params]

${[
  task('web_search', [], 8192, 0.3, 60.0),
  task('replyer', [model], 8192, 1.0, 240.0),
  task('planner', [model], 16384, 0.7, 180.0),
  task('memory', [], 8192, 0.3, 240.0),
  task('utils', [model], 8192, 0.5, 120.0),
  task('learner', [], 8192, 0.7, 120.0),
  task('fast_model', [], 8192, 0.3, 120.0),
  task('emoji', [], 8192, 0.7, 120.0),
  task('vlm', [], 8192, 0.7, 240.0),
  task('voice', [], 8192, 0.7, 120.0),
  task('embedding', [], 4096, 0.0, 60.0),
  task('image_embedding', [], 4096, 0.0, 60.0),
].join('\n')}`
}

export function renderWzaiYaml(options) {
  const adapter = options.adapter ? normalizeAdapter(options.adapter) : ''
  if (options.adapter && !adapter) throw new Error(`不支持的适配器：${options.adapter}`)
  const owners = Array.isArray(options.owners) && options.owners.length > 0
    ? options.owners
    : (options.owner ? [options.owner] : [])
  const listBlock = (key, items) => (
    items.length > 0
      ? [`${key}:`, ...items.map((id) => `  - ${yamlString(id)}`)]
      : [`${key}: []`]
  )
  const lines = [
    'prefix: "."',
    ...listBlock('owners', owners),
    ...listBlock('admins', options.admins || []),
    'plugins:',
    '  - system',
    '  - help',
    '  - human',
    'plugins_dir: plugins',
    'external_dir: plugins_ext',
    'log_level: info',
    'dedup: true',
  ]
  if (!adapter) {
    // 默认不预置任何适配器，接入方式（stdin/OneBot 等）在后台配置。
    lines.push('adapters: {}')
  } else {
    lines.push('adapters:')
    if (adapter === 'onebot11-ws' || adapter === 'onebot11-reverse') {
      const protocol = adapter === 'onebot11-reverse' ? 'ws-reverse' : 'ws'
      const host = options.wsHost || '127.0.0.1'
      const port = Number(options.wsPort || 3001)
      lines.push(
        '  onebotv11:',
        '    instances:',
        `      - name: ${yamlString(options.instanceName || 'main')}`,
        `        protocol: ${yamlString(protocol)}`,
        `        host: ${yamlString(host)}`,
        `        port: ${port}`,
      )
      if (protocol === 'ws-reverse') lines.push(`        path: ${yamlString(options.wsPath || '/onebot')}`)
      if (options.wsToken) lines.push(`        token: ${yamlString(options.wsToken)}`)
      lines.push('        reconnect: true', '        reconnect_interval: 3000')
    } else {
      lines.push('  stdin: {}')
    }
  }
  lines.push('plugin_configs:')
  if (options.webui) {
    lines.push(
      '  webui:',
      '    enabled: true',
      `    addr: ${yamlString(`127.0.0.1:${options.botPort || DEFAULT_BOT_PORT}`)}`,
    )
  } else {
    lines.push('  webui:', '    enabled: false')
  }
  const operators = []
  if (adapter === 'stdin') operators.push('stdin:stdin')
  else if (adapter) operators.push(`onebotv11:${options.owner || '123456789'}`)
  else if (options.owner) operators.push(`onebotv11:${options.owner}`)
  lines.push(
    '  human:',
    '    enabled: true',
    '    instance_dir: "."',
    `    disable_webui: ${options.humanWebui ? 'false' : 'true'}`,
    '    ignore_self: true',
    '    fetch_images: true',
    '    max_image_bytes: 8388608',
    '    dynamic_delay_enabled: true',
  )
  if (operators.length > 0) {
    lines.push('    operators:', ...operators.map((op) => `      - ${yamlString(op)}`))
  } else {
    lines.push('    operators: []')
  }
  return `${lines.join('\n')}\n`
}

/** Generate a complete unified deployment directory from templates. */
export function generateProject(root, deployDir, options) {
  const adapter = options.adapter ? normalizeAdapter(options.adapter) : ''
  if (options.adapter && !adapter) throw new Error(`不支持的适配器：${options.adapter}`)

  const tplBot = templatePath(root, 'wzai', 'bot_config.toml')
  if (!fileExists(tplBot)) throw new Error(`缺少配置模板：${tplBot}`)

  ensureDir(deployDir)
  const humanPort = Number(options.humanPort || DEFAULT_HUMAN_PORT)
  const botPort = Number(options.botPort || DEFAULT_BOT_PORT)
  const humanWebui = options.humanWebui !== false
  const webui = options.webui !== false
  const nickname = options.nickname || '小助手'
  const dbType = options.dbType === 'postgres' ? 'postgres' : 'sqlite'
  const sqlitePath = options.sqlitePath || DEFAULT_SQLITE_PATH
  const dbDsn = dbType === 'postgres' ? (options.dbDsn || '') : ''
  const rootUser = options.rootUser || DEFAULT_ROOT_USER

  const yaml = renderWzaiYaml({
    ...options, adapter, nickname, webui, humanWebui, botPort, owner: options.owner,
  })
  writeText(path.join(deployDir, 'wzai.yaml'), yaml)
  ensureDir(path.join(deployDir, 'config'))
  copyTree(templatePath(root, 'wzai', 'config', 'core'), path.join(deployDir, 'config', 'core'))
  writeText(path.join(deployDir, 'config', 'bot_config.toml'), patchBotConfig(readText(tplBot), {
    nickname,
    platform: adapter === 'stdin' ? 'stdin' : adapter ? 'onebotv11' : '',
    qqAccount: options.qqAccount || '',
    host: '127.0.0.1',
    humanPort,
    database: { type: dbType, dsn: dbDsn, sqlitePath },
  }))
  writeText(path.join(deployDir, 'config', 'model_config.toml'), renderModelConfig({
    ...options, provider: options.provider, model: options.model, baseUrl: options.baseUrl, apiKey: options.apiKey,
  }))
  for (const d of ['data', 'logs', 'plugins', 'plugins_ext']) {
    ensureDir(path.join(deployDir, d))
  }

  // 元数据只记录非敏感信息：不保存 DSN、数据库密码、API Key 或 root 密码。
  const meta = {
    schema: 2,
    cliVersion: CLI_VERSION,
    mode: 'wzai',
    provider: options.provider || 'deepseek',
    model: options.model || PROVIDERS[options.provider || 'deepseek']?.model || '',
    adapter: adapter || '',
    owner: options.owner || '',
    webui,
    humanWebui,
    botPort,
    humanPort,
    dbType,
    ...(dbType === 'sqlite' ? { sqlitePath } : {}),
    rootUser,
    createdAt: new Date().toISOString(),
  }
  writeText(path.join(deployDir, META_FILE), `${JSON.stringify(meta, null, 2)}\n`)
  return meta
}

export function loadMeta(deployDir) {
  const p = path.join(deployDir, META_FILE)
  if (fileExists(p)) {
    try {
      return JSON.parse(readText(p))
    } catch {
      return null
    }
  }
  return null
}

export function parseHumanInstanceDir(yamlText) {
  const humanSection = String(yamlText || '').split(/^\s{2}human:\s*$/m)[1]?.split(/^\s{0,2}\S/m)[0] || ''
  const m = humanSection.match(/^\s*instance_dir:\s*["']?([^"'\s#]+)["']?/m)
    || String(yamlText || '').match(/^\s*instance_dir:\s*["']?([^"'\s#]+)["']?/m)
  return m ? m[1] : ''
}

/**
 * 识别部署布局：
 * - unified：新统一布局（meta schema 2 / mode wzai，或 wzai.yaml instance_dir "." + 根 config）
 * - legacy-bot：旧 bot 布局（human/config + wzai.yaml instance_dir human，或 meta schema 1 mode bot）
 * - legacy-core：旧 core 布局（无 wzai.yaml，只有根 config/bot_config.toml + model_config.toml）
 */
export function detectLayout(deployDir) {
  const meta = loadMeta(deployDir)
  if (meta && (Number(meta.schema) >= 2 || meta.mode === 'wzai' || meta.mode === 'unified')) {
    return LAYOUT.UNIFIED
  }
  const yamlPath = path.join(deployDir, 'wzai.yaml')
  const hasYaml = fileExists(yamlPath)
  const rootBot = fileExists(path.join(deployDir, 'config', 'bot_config.toml'))
  const humanBot = fileExists(path.join(deployDir, 'human', 'config', 'bot_config.toml'))

  if (hasYaml) {
    const instanceDir = parseHumanInstanceDir(readText(yamlPath))
    if (humanBot && !rootBot) return LAYOUT.LEGACY_BOT
    if (rootBot && (instanceDir === '.' || !humanBot)) return LAYOUT.UNIFIED
    if (instanceDir === 'human' || humanBot) return LAYOUT.LEGACY_BOT
    if (rootBot) return LAYOUT.UNIFIED
    return instanceDir === 'human' ? LAYOUT.LEGACY_BOT : LAYOUT.UNIFIED
  }
  if (meta?.mode === 'core' || rootBot) return LAYOUT.LEGACY_CORE
  if (humanBot || meta?.mode === 'bot') return LAYOUT.LEGACY_BOT
  return null
}

/** 兼容旧接口：返回逻辑模式名（wzai / bot / core）。 */
export function detectMode(deployDir) {
  const layout = detectLayout(deployDir)
  if (!layout) return null
  if (layout === LAYOUT.UNIFIED) return 'wzai'
  if (layout === LAYOUT.LEGACY_BOT) return 'bot'
  return 'core'
}

export function configDirPath(deployDir, layout = detectLayout(deployDir)) {
  return layout === LAYOUT.LEGACY_BOT
    ? path.join(deployDir, 'human', 'config')
    : path.join(deployDir, 'config')
}

export function modelConfigPath(deployDir, layout = detectLayout(deployDir)) {
  return path.join(configDirPath(deployDir, layout), 'model_config.toml')
}

export function botConfigPath(deployDir, layout = detectLayout(deployDir)) {
  return path.join(configDirPath(deployDir, layout), 'bot_config.toml')
}

export function readConfigSummary(deployDir) {
  const layout = detectLayout(deployDir)
  const mode = layout === LAYOUT.UNIFIED ? 'wzai' : layout === LAYOUT.LEGACY_BOT ? 'bot' : layout === LAYOUT.LEGACY_CORE ? 'core' : null
  const summary = {
    layout,
    mode,
    deployDir,
    meta: loadMeta(deployDir),
    files: [],
    providerName: '',
    baseUrl: '',
    apiKey: '',
    apiKeyPlaceholder: false,
    model: '',
    nickname: '',
    botPort: DEFAULT_BOT_PORT,
    humanPort: DEFAULT_HUMAN_PORT,
    dbType: '',
    rootUser: '',
  }
  if (!layout) return summary
  const mPath = modelConfigPath(deployDir, layout)
  if (fileExists(mPath)) {
    summary.files.push(mPath)
    const text = readText(mPath)
    const grab = (key) => {
      const m = text.match(new RegExp(`^\\s*${key}\\s*=\\s*["']([^"']*)["']`, 'm'))
      return m ? m[1] : ''
    }
    summary.providerName = grab('name')
    summary.baseUrl = grab('base_url')
    summary.apiKey = grab('api_key')
    summary.apiKeyPlaceholder = !summary.apiKey || summary.apiKey === PLACEHOLDER_API_KEY
    const modelsSection = text.split('[[models]]')[1] || ''
    const modelMatch = modelsSection.match(/^\s*name\s*=\s*["']([^"']*)["']/m)
    summary.model = modelMatch ? modelMatch[1] : ''
  }
  const bPath = botConfigPath(deployDir, layout)
  if (fileExists(bPath)) {
    summary.files.push(bPath)
    const text = readText(bPath)
    const nick = text.match(/^\s*nickname\s*=\s*["']([^"']*)["']/m)
    if (nick) summary.nickname = nick[1]
    const httpSection = text.split(/^\[http\]\s*$/m)[1]?.split(/^\[/m)[0] || ''
    const port = httpSection.match(/^\s*port\s*=\s*(\d+)/m)
    if (port) summary.humanPort = Number(port[1])
    const dbSection = text.split(/^\[database\]\s*$/m)[1]?.split(/^\[/m)[0] || ''
    const dbType = dbSection.match(/^\s*type\s*=\s*["']([^"']*)["']/m)
    if (dbType) summary.dbType = dbType[1]
  }
  if (summary.meta) {
    if (summary.meta.dbType) summary.dbType = summary.meta.dbType
    if (summary.meta.rootUser) summary.rootUser = summary.meta.rootUser
  }
  const yamlPath = path.join(deployDir, 'wzai.yaml')
  if (layout !== LAYOUT.LEGACY_CORE && fileExists(yamlPath)) {
    summary.files.push(yamlPath)
    const yml = readText(yamlPath)
    const addr = yml.match(/addr:\s*["']?([^"'\n]+)["']?/)
    if (addr) {
      const portMatch = addr[1].match(/:(\d+)$/)
      if (portMatch) summary.botPort = Number(portMatch[1])
    }
  }
  return summary
}

export function validateProject(deployDir) {
  const errors = []
  const warnings = []
  const layout = detectLayout(deployDir)
  if (!layout) {
    errors.push(`未找到部署配置：${deployDir}，请先运行 wzai init`)
    return { ok: false, layout: null, mode: null, errors, warnings, summary: null }
  }
  const required = [modelConfigPath(deployDir, layout), botConfigPath(deployDir, layout)]
  if (layout !== LAYOUT.LEGACY_CORE) required.push(path.join(deployDir, 'wzai.yaml'))
  for (const f of required) {
    if (!fileExists(f)) errors.push(`缺少配置文件：${f}`)
  }
  if (layout === LAYOUT.UNIFIED) {
    const ac = path.join(deployDir, 'config', 'core', 'access-control.json')
    if (!fileExists(ac)) warnings.push(`缺少核心访问控制默认配置：${ac}`)
  }
  const summary = readConfigSummary(deployDir)
  if (summary.apiKeyPlaceholder) {
    warnings.push(`API Key 仍是占位符（your-api-key），请编辑 ${modelConfigPath(deployDir, layout)} 或在 WebUI 中配置`)
  }
  if (!summary.model) warnings.push('model_config.toml 未解析到模型名称')
  if (!summary.nickname) errors.push('bot_config.toml 缺少 bot.nickname')
  return { ok: errors.length === 0, layout, mode: layout === LAYOUT.UNIFIED ? 'wzai' : layout === LAYOUT.LEGACY_BOT ? 'bot' : 'core', errors, warnings, summary }
}

/** Minimal TOML/YAML sanity check for the files generated by the wizard. */
export function quickSyntaxCheck(deployDir) {
  const problems = []
  const layout = detectLayout(deployDir)
  if (!layout) return problems
  for (const f of [modelConfigPath(deployDir, layout), botConfigPath(deployDir, layout)]) {
    if (!fileExists(f)) continue
    const text = readText(f)
    const opens = (text.match(/\[/g) || []).length
    const closes = (text.match(/\]/g) || []).length
    if (opens !== closes) problems.push(`TOML 方括号不配对：${f}`)
    if (/[\u0000]/.test(text)) problems.push(`配置文件包含 NUL 字符：${f}`)
  }
  if (layout !== LAYOUT.LEGACY_CORE) {
    const y = path.join(deployDir, 'wzai.yaml')
    if (fileExists(y) && /\t/.test(readText(y))) problems.push(`wzai.yaml 包含制表符（YAML 不允许）：${y}`)
  }
  return problems
}

export { DEPLOY_DIR }
