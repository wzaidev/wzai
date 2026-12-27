import readline from 'node:readline/promises'
import { stdin as processStdin, stdout as processStdout } from 'node:process'
import {
  DB_TYPES, DEFAULT_BOT_PORT, DEFAULT_DB_HOST, DEFAULT_DB_NAME, DEFAULT_DB_PORT, DEFAULT_DB_SSLMODE,
  DEFAULT_DB_USER, DEFAULT_HUMAN_PORT, DEFAULT_NICKNAME, DEFAULT_OWNER, DEFAULT_ROOT_USER,
  DEFAULT_SQLITE_PATH, PLACEHOLDER_API_KEY, PROVIDERS,
} from './constants.mjs'
import { normalizeAdapter } from './config.mjs'
import { hasFlag } from './util.mjs'

function ask(rl, question, defaultValue = '') {
  const suffix = defaultValue !== '' && defaultValue !== undefined ? ` [${defaultValue}]` : ''
  return rl.question(`${question}${suffix}: `).then((ans) => {
    const v = String(ans ?? '').trim()
    return v === '' ? defaultValue : v
  })
}

async function askYesNo(rl, question, defaultValue = true) {
  const hint = defaultValue ? 'Y/n' : 'y/N'
  const ans = (await rl.question(`${question} (${hint}): `)).trim().toLowerCase()
  if (!ans) return defaultValue
  return ['y', 'yes', '1', 'true', '是'].includes(ans)
}

/** 提问但不在提示中回显默认值（用于密码、DSN 等敏感输入）。 */
async function askWithoutDefault(rl, question, fallback = '') {
  const raw = await rl.question(`${question}: `)
  const v = String(raw ?? '').trim()
  return v === '' ? fallback : v
}

async function askRequired(rl, question, fallback = '') {
  while (true) {
    const raw = await rl.question(`${question}: `)
    const v = String(raw ?? '').trim()
    if (v !== '') return v
    if (fallback !== '') return fallback
    console.log('该项为必填，请输入。')
  }
}

async function askChoice(rl, title, choices, defaultIndex = 0) {
  console.log(`\n${title}`)
  choices.forEach((c, i) => {
    const mark = i === defaultIndex ? '（默认）' : ''
    console.log(`  ${i + 1}. ${c.label}${mark}`)
  })
  while (true) {
    const raw = await ask(rl, '请选择编号', String(defaultIndex + 1))
    const idx = Number(raw) - 1
    if (Number.isInteger(idx) && idx >= 0 && idx < choices.length) return idx
    console.log(`请输入 1-${choices.length} 之间的编号。`)
  }
}

function stringFlag(flags, name) {
  const v = flags[name]
  if (typeof v === 'string') return v.trim()
  return ''
}

function rawStringFlag(flags, name) {
  const v = flags[name]
  if (typeof v === 'string') return v
  return ''
}

export function normalizeDbType(value) {
  const v = String(value ?? '').trim().toLowerCase()
  if (v === '' || v === 'sqlite' || v === 'sqlite3') return 'sqlite'
  if (v === 'postgres' || v === 'postgresql' || v === 'pg') return 'postgres'
  return null
}

/** 将 PostgreSQL 分段参数拼成 postgres://... DSN（保持原始密码，写入 TOML 时再转义）。 */
export function buildPostgresDsn({
  host = DEFAULT_DB_HOST,
  port = DEFAULT_DB_PORT,
  user = DEFAULT_DB_USER,
  password = '',
  name = DEFAULT_DB_NAME,
  sslmode = DEFAULT_DB_SSLMODE,
} = {}) {
  const auth = password !== '' ? `${user}:${password}` : `${user}`
  const query = sslmode ? `?sslmode=${sslmode}` : ''
  return `postgres://${auth}@${host}:${port}/${name}${query}`
}

function resolveDbOptions(flags, { interactive, rl, dbType: initialType }) {
  const flagDsn = rawStringFlag(flags, 'db-dsn')
  const flagSqlitePath = stringFlag(flags, 'sqlite-path') || DEFAULT_SQLITE_PATH
  const segmented = {
    host: stringFlag(flags, 'db-host') || DEFAULT_DB_HOST,
    port: stringFlag(flags, 'db-port') || String(DEFAULT_DB_PORT),
    user: stringFlag(flags, 'db-user') || DEFAULT_DB_USER,
    password: rawStringFlag(flags, 'db-password'),
    name: stringFlag(flags, 'db-name') || DEFAULT_DB_NAME,
    sslmode: stringFlag(flags, 'db-sslmode') || DEFAULT_DB_SSLMODE,
  }

  return (async () => {
    let dbType = initialType
    let sqlitePath = flagSqlitePath
    let dsn = flagDsn

    if (interactive) {
      const idx = await askChoice(rl, '① 数据库', [
        { label: `SQLite（默认，本地文件 ${DEFAULT_SQLITE_PATH}）` },
        { label: 'PostgreSQL（使用已有 PostgreSQL 服务）' },
      ], dbType === 'postgres' ? 1 : 0)
      dbType = idx === 1 ? 'postgres' : 'sqlite'
    }

    if (dbType === 'sqlite') {
      if (interactive) {
        sqlitePath = await ask(rl, 'SQLite 数据库路径（相对部署目录）', sqlitePath)
      }
      if (!sqlitePath) sqlitePath = DEFAULT_SQLITE_PATH
      return { dbType, sqlitePath, dsn: '' }
    }

    // PostgreSQL
    if (!dsn && interactive) {
      dsn = await askWithoutDefault(rl, 'PostgreSQL DSN（留空则逐项填写 host/port/user/password/dbname/sslmode）')
    }
    if (!dsn) {
      if (interactive) {
        segmented.host = await ask(rl, 'PostgreSQL 主机', segmented.host)
        const portAns = await ask(rl, 'PostgreSQL 端口', segmented.port)
        segmented.port = portAns
        segmented.user = await ask(rl, 'PostgreSQL 用户名', segmented.user)
        segmented.password = await askWithoutDefault(rl, 'PostgreSQL 密码（可为空）', segmented.password)
        segmented.name = await ask(rl, 'PostgreSQL 数据库名', segmented.name)
        segmented.sslmode = await ask(rl, 'PostgreSQL sslmode', segmented.sslmode || 'disable')
      }
      const portNum = Number(segmented.port)
      if (!Number.isInteger(portNum) || portNum <= 0 || portNum > 65535) {
        throw new Error(`无效的 PostgreSQL 端口：${segmented.port}`)
      }
      dsn = buildPostgresDsn({ ...segmented, port: portNum })
    } else if (!/^postgres(?:ql)?:\/\//i.test(dsn)) {
      throw new Error('PostgreSQL DSN 必须以 postgres:// 或 postgresql:// 开头')
    }
    return { dbType: 'postgres', sqlitePath, dsn }
  })()
}

/**
 * 初始化向导：只询问数据库与 root 账号；模型服务商/API Key/模型/接入方式/适配器等
 * 均使用默认或 flags，也可在启动后通过 WebUI 后台配置。
 */
export async function collectWizardOptions({
  flags = {},
  interactive = true,
  input = processStdin,
  output = processStdout,
} = {}) {
  const nonInteractive = !interactive || hasFlag(flags, 'yes', 'y') || flags.yes === true
  const rl = nonInteractive ? null : readline.createInterface({ input, output })

  try {
    if (!nonInteractive) {
      console.log('\n=== wzai 初始化 ===')
      console.log('只需填写数据库与 root 管理员账号；其余配置可在启动后登录 WebUI 后台完成。')
    }

    // ---- 数据库 ----
    const rawDbType = stringFlag(flags, 'db')
    let initialDbType = normalizeDbType(rawDbType)
    if (rawDbType && !initialDbType) {
      throw new Error(`不支持的数据库类型：${flags.db}（可选 sqlite / postgres）`)
    }
    // 显式 --db-dsn 时即使未写 --db 也按 PostgreSQL 处理。
    if (!rawDbType && rawStringFlag(flags, 'db-dsn')) initialDbType = 'postgres'
    if (!initialDbType) initialDbType = 'sqlite'

    const db = await resolveDbOptions(flags, { interactive: !nonInteractive, rl, dbType: initialDbType })
    if (!DB_TYPES.includes(db.dbType)) throw new Error(`不支持的数据库类型：${db.dbType}`)

    // ---- root 账号 ----
    let rootUser = stringFlag(flags, 'root-user') || DEFAULT_ROOT_USER
    let rootPassword = rawStringFlag(flags, 'root-password')
    if (!nonInteractive) {
      rootUser = await ask(rl, '② root 管理员用户名', rootUser)
      rootPassword = await askRequired(rl, 'root 管理员密码（必填，不会写入配置或日志）', rootPassword)
    } else if (!rootPassword) {
      throw new Error('非交互模式必须通过 --root-password 提供 root 管理员密码')
    }
    if (!rootUser) rootUser = DEFAULT_ROOT_USER
    if (!rootPassword) throw new Error('root 管理员密码不能为空')

    // ---- 模型（高级/兼容：默认 DeepSeek 占位，不再询问） ----
    const providerKeys = Object.keys(PROVIDERS)
    const providerKey = String(flags.provider || 'deepseek').toLowerCase()
    if (!PROVIDERS[providerKey]) throw new Error(`不支持的模型服务商：${flags.provider}`)
    const preset = PROVIDERS[providerKey]
    const defaultProviderName = providerKey === 'custom' ? 'Custom' : preset.providerName
    const baseUrl = flags['base-url'] || preset.baseUrl
    const model = flags.model || preset.model
    if (!baseUrl) throw new Error('自定义服务商必须提供 --base-url')
    if (!model) throw new Error('必须提供模型名称（--model）')
    let apiKey = flags['api-key'] ?? flags.apiKey ?? ''
    if (typeof apiKey !== 'string') apiKey = ''
    if (!apiKey) apiKey = preset.authType === 'none' && providerKey !== 'custom' ? '' : PLACEHOLDER_API_KEY

    // ---- 适配器（默认留空 = 后台配置） ----
    let adapter = ''
    if (flags.adapter !== undefined && flags.adapter !== '') {
      adapter = normalizeAdapter(flags.adapter)
      if (!adapter) {
        throw new Error(`不支持的适配器：${flags.adapter}（可选 stdin / onebot11-ws / onebot11-reverse）`)
      }
    }
    const nickname = flags.nickname || DEFAULT_NICKNAME
    let owner = flags.owner || (adapter === 'stdin' ? 'stdin' : adapter ? DEFAULT_OWNER : '')
    if (adapter === 'stdin') owner = 'stdin'
    const wsHost = flags['ws-host'] || '127.0.0.1'
    let wsPort = Number(flags['ws-port'] || 3001)
    const wsToken = flags['ws-token'] || ''
    const wsPath = flags['ws-path'] || '/onebot'
    const webui = flags['no-webui'] ? false : true
    const humanWebui = flags['no-human-webui'] ? false : true
    const botPort = Number(flags['bot-port'] || DEFAULT_BOT_PORT)
    const humanPort = Number(flags['human-port'] || DEFAULT_HUMAN_PORT)
    if (!Number.isInteger(botPort) || botPort <= 0 || botPort > 65535) throw new Error(`无效的 --bot-port：${flags['bot-port']}`)
    if (!Number.isInteger(humanPort) || humanPort <= 0 || humanPort > 65535) throw new Error(`无效的 --human-port：${flags['human-port']}`)
    if (Number.isNaN(wsPort) || wsPort <= 0 || wsPort > 65535) wsPort = 3001

    return {
      mode: 'wzai',
      dbType: db.dbType,
      dbDsn: db.dsn,
      sqlitePath: db.sqlitePath,
      rootUser,
      rootPassword,
      provider: providerKey,
      providerName: defaultProviderName,
      baseUrl,
      model,
      apiKey,
      authType: preset.authType,
      adapter,
      nickname,
      owner,
      qqAccount: adapter && adapter !== 'stdin' ? owner : '',
      owners: adapter === 'stdin' ? ['stdin'] : adapter ? [owner] : (owner ? [owner] : []),
      admins: flags.admin ? [String(flags.admin)] : [],
      wsHost,
      wsPort,
      wsToken,
      wsPath,
      webui,
      humanWebui,
      botPort,
      humanPort,
      quiet: hasFlag(flags, 'quiet'),
    }
  } finally {
    if (rl) rl.close()
  }
}

export { askYesNo, ask }
