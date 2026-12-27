import readline from 'node:readline/promises'
import { stdin as processStdin, stdout as processStdout } from 'node:process'
import {
  DEFAULT_BOT_PORT, DEFAULT_HUMAN_PORT, DEFAULT_NICKNAME, DEFAULT_OWNER, PLACEHOLDER_API_KEY, PROVIDERS,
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

/**
 * 精简后的初始化向导：只询问必要选项（模型服务商 / API Key / 消息接入方式，
 * OneBot 模式再问管理员 QQ）；其余使用默认值，仍可通过 flags 覆盖。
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
      console.log('只需选择模型和接入方式，其余配置使用默认值（可用 --help 查看高级参数）。')
    }

    const providerKeys = Object.keys(PROVIDERS)
    let providerKey = String(flags.provider || 'deepseek').toLowerCase()
    if (!PROVIDERS[providerKey]) throw new Error(`不支持的模型服务商：${flags.provider}`)
    if (!nonInteractive) {
      const idx = await askChoice(rl, '① 模型服务商', providerKeys.map((k) => ({ label: PROVIDERS[k].label })),
        Math.max(0, providerKeys.indexOf(providerKey)))
      providerKey = providerKeys[idx]
    }
    const preset = PROVIDERS[providerKey]
    const defaultProviderName = providerKey === 'custom' ? 'Custom' : preset.providerName

    let baseUrl = flags['base-url'] || preset.baseUrl
    let model = flags.model || preset.model
    if (!nonInteractive && providerKey === 'custom') {
      baseUrl = await ask(rl, '模型接口 Base URL', baseUrl || 'https://api.example.com/v1')
      model = await ask(rl, '模型名称（model_identifier）', model || 'your-model')
    }
    if (!baseUrl) throw new Error('自定义服务商必须提供 --base-url，或在交互向导中填写 Base URL')
    if (!model) throw new Error('必须提供模型名称（--model）')

    let apiKey = flags['api-key'] ?? flags.apiKey ?? ''
    if (!nonInteractive) {
      if (preset.authType === 'none' && providerKey !== 'custom') {
        apiKey = apiKey || ''
      } else {
        const entered = await ask(rl, 'API Key（留空则稍后在配置文件中填写）', apiKey || '')
        apiKey = entered || PLACEHOLDER_API_KEY
      }
    }
    if (!apiKey) apiKey = preset.authType === 'none' && providerKey !== 'custom' ? '' : PLACEHOLDER_API_KEY

    let adapter = normalizeAdapter(flags.adapter || 'stdin')
    if (!adapter) throw new Error(`不支持的适配器：${flags.adapter}（可选 stdin / onebot11-ws / onebot11-reverse）`)
    const nickname = flags.nickname || DEFAULT_NICKNAME
    let owner = flags.owner || ''
    const wsHost = flags['ws-host'] || '127.0.0.1'
    let wsPort = Number(flags['ws-port'] || 3001)
    const wsToken = flags['ws-token'] || ''
    const wsPath = flags['ws-path'] || '/onebot'

    if (!nonInteractive) {
      const adapterIdx = await askChoice(rl, '② 消息接入方式', [
        { label: '本地控制台 stdin（最快体验）' },
        { label: 'OneBot v11 正向 WebSocket（连接 NapCat / Lagrange 等）' },
        { label: 'OneBot v11 反向 WebSocket（OneBot 实现连接 wzai）' },
      ], ['stdin', 'onebot11-ws', 'onebot11-reverse'].indexOf(adapter))
      adapter = ['stdin', 'onebot11-ws', 'onebot11-reverse'][adapterIdx]
      if (adapter !== 'stdin') {
        owner = await ask(rl, '③ 管理员 QQ 号', owner || DEFAULT_OWNER)
      }
    } else if (!owner) {
      owner = adapter === 'stdin' ? 'stdin' : DEFAULT_OWNER
    }
    if (adapter === 'stdin') owner = 'stdin'

    let webui = flags['no-webui'] ? false : true
    let humanWebui = flags['no-human-webui'] ? false : true
    const botPort = Number(flags['bot-port'] || DEFAULT_BOT_PORT)
    const humanPort = Number(flags['human-port'] || DEFAULT_HUMAN_PORT)
    if (!Number.isInteger(botPort) || botPort <= 0 || botPort > 65535) throw new Error(`无效的 --bot-port：${flags['bot-port']}`)
    if (!Number.isInteger(humanPort) || humanPort <= 0 || humanPort > 65535) throw new Error(`无效的 --human-port：${flags['human-port']}`)
    if (Number.isNaN(wsPort) || wsPort <= 0 || wsPort > 65535) wsPort = 3001

    return {
      mode: 'wzai',
      provider: providerKey,
      providerName: defaultProviderName,
      baseUrl,
      model,
      apiKey,
      authType: preset.authType,
      adapter,
      nickname,
      owner,
      qqAccount: adapter === 'stdin' ? '' : owner,
      owners: adapter === 'stdin' ? ['stdin'] : [owner],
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
