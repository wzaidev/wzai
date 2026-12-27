import readline from 'node:readline/promises'
import { stdin as processStdin, stdout as processStdout } from 'node:process'
import {
  DEFAULT_BOT_PORT, DEFAULT_HUMAN_PORT, DEFAULT_NICKNAME, DEFAULT_OWNER, PLACEHOLDER_API_KEY, PROVIDERS,
} from './constants.mjs'
import { normalizeAdapter, normalizeMode } from './config.mjs'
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

export async function collectWizardOptions({
  flags = {},
  interactive = true,
  input = processStdin,
  output = processStdout,
} = {}) {
  const nonInteractive = !interactive || hasFlag(flags, 'yes', 'y') || flags.yes === true
  const rl = nonInteractive ? null : readline.createInterface({ input, output })

  try {
    let mode = normalizeMode(flags.mode || (flags.core ? 'core' : hasFlag(flags, 'core') ? 'core' : ''))
    if (!mode) {
      if (flags.mode) throw new Error(`不支持的模式：${flags.mode}（可选 bot / core）`)
      mode = 'bot'
    }
    if (!nonInteractive) {
      console.log('\n=== wzai-next 开箱即用向导 ===')
      console.log('只需回答几个问题，向导会自动生成可直接运行的配置。')
      const modeIdx = await askChoice(rl, '① 选择运行模式', [
        { label: '完整模式（推荐）：wzai Bot + Human Agent + 双 WebUI' },
        { label: '仅 Maisaka Agent 核心（无 IM Bot 适配器）' },
      ], mode === 'core' ? 1 : 0)
      mode = modeIdx === 1 ? 'core' : 'bot'
    }

    const providerKeys = Object.keys(PROVIDERS)
    let providerKey = String(flags.provider || 'deepseek').toLowerCase()
    if (!PROVIDERS[providerKey]) throw new Error(`不支持的模型服务商：${flags.provider}`)
    if (!nonInteractive) {
      const idx = await askChoice(rl, '② 选择模型服务商', providerKeys.map((k) => ({ label: PROVIDERS[k].label })),
        Math.max(0, providerKeys.indexOf(providerKey)))
      providerKey = providerKeys[idx]
    }
    const preset = PROVIDERS[providerKey]
    const defaultProviderName = providerKey === 'custom' ? 'Custom' : preset.providerName

    let baseUrl = flags['base-url'] || preset.baseUrl
    let model = flags.model || preset.model
    if (!nonInteractive) {
      if (providerKey === 'custom' || flags['base-url'] !== undefined) {
        baseUrl = await ask(rl, '模型接口 Base URL', baseUrl || 'https://api.example.com/v1')
      }
      if (providerKey === 'custom' || flags.model !== undefined) {
        model = await ask(rl, '模型名称（model_identifier）', model || 'your-model')
      } else if (!nonInteractive) {
        model = await ask(rl, `模型名称（回车使用 ${preset.model}）`, preset.model)
      }
    }
    if (!baseUrl) throw new Error('自定义服务商必须提供 --base-url，或在交互向导中填写 Base URL')
    if (!model) throw new Error('必须提供模型名称（--model）')

    let apiKey = flags['api-key'] ?? flags.apiKey ?? ''
    if (!nonInteractive) {
      if (preset.authType === 'none' && providerKey !== 'custom') {
        apiKey = apiKey || ''
      } else {
        const entered = await ask(rl, 'API Key（可留空，稍后在 WebUI/配置文件中填写）', apiKey || '')
        apiKey = entered || PLACEHOLDER_API_KEY
      }
    }
    if (!apiKey) apiKey = preset.authType === 'none' && providerKey !== 'custom' ? '' : PLACEHOLDER_API_KEY

    let adapter = normalizeAdapter(flags.adapter || 'stdin')
    if (!adapter) throw new Error(`不支持的适配器：${flags.adapter}（可选 stdin / onebot11-ws / onebot11-reverse）`)
    let nickname = flags.nickname || DEFAULT_NICKNAME
    let owner = flags.owner || ''
    let wsHost = flags['ws-host'] || '127.0.0.1'
    let wsPort = Number(flags['ws-port'] || 3001)
    let wsToken = flags['ws-token'] || ''
    let wsPath = flags['ws-path'] || '/onebot'

    if (mode === 'bot' && !nonInteractive) {
      const adapterIdx = await askChoice(rl, '③ 选择消息接入方式', [
        { label: '本地控制台 stdin（最快体验，输入一行即对话）' },
        { label: 'OneBot v11 正向 WebSocket（wzai 连接 NapCat / Lagrange 等）' },
        { label: 'OneBot v11 反向 WebSocket（OneBot 实现连接 wzai）' },
      ], ['stdin', 'onebot11-ws', 'onebot11-reverse'].indexOf(adapter))
      adapter = ['stdin', 'onebot11-ws', 'onebot11-reverse'][adapterIdx]
      nickname = await ask(rl, '④ Bot 昵称', nickname)
      if (adapter === 'stdin') {
        owner = await ask(rl, '管理员 ID（控制台模式固定为 stdin）', 'stdin')
        if (owner !== 'stdin') owner = 'stdin'
      } else {
        owner = await ask(rl, '主人/管理员 QQ 号', owner || DEFAULT_OWNER)
        wsHost = await ask(rl, adapter === 'onebot11-ws' ? 'OneBot WS 主机' : '反向 WS 监听地址', wsHost)
        wsPort = Number(await ask(rl, 'OneBot WS 端口', String(wsPort)))
        wsToken = await ask(rl, 'OneBot access token（可留空）', wsToken)
        if (adapter === 'onebot11-reverse') wsPath = await ask(rl, '反向 WS 路径', wsPath)
      }
    } else if (mode === 'bot') {
      if (!owner) owner = adapter === 'stdin' ? 'stdin' : DEFAULT_OWNER
      if (adapter === 'stdin') owner = 'stdin'
    }

    let webui = flags['no-webui'] ? false : true
    let humanWebui = true
    let botPort = Number(flags['bot-port'] || DEFAULT_BOT_PORT)
    let humanPort = Number(flags['human-port'] || DEFAULT_HUMAN_PORT)
    if (mode === 'bot' && !nonInteractive) {
      webui = await askYesNo(rl, '⑤ 启用 wzai WebUI（默认 http://127.0.0.1:' + botPort + '）', true)
      humanWebui = await askYesNo(rl, '启用 Human Agent WebUI（默认 http://127.0.0.1:' + humanPort + '）', true)
    }
    if (flags['no-human-webui']) humanWebui = false
    if (!Number.isInteger(botPort) || botPort <= 0 || botPort > 65535) botPort = DEFAULT_BOT_PORT
    if (!Number.isInteger(humanPort) || humanPort <= 0 || humanPort > 65535) humanPort = DEFAULT_HUMAN_PORT
    if (Number.isNaN(wsPort) || wsPort <= 0 || wsPort > 65535) wsPort = 3001
    if (adapter === 'stdin') owner = 'stdin'
    else if (!owner) owner = DEFAULT_OWNER

    return {
      mode,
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
