import fs from 'node:fs'
import path from 'node:path'
import net from 'node:net'
import readline from 'node:readline/promises'
import { spawn, spawnSync } from 'node:child_process'
import { stdin as processStdin, stdout as processStdout } from 'node:process'
import { fileURLToPath } from 'node:url'
import {
  CLI_VERSION, DEFAULT_BOT_PORT, DEFAULT_HUMAN_PORT, DEFAULT_ROOT_USER, PROVIDERS,
} from './constants.mjs'
import {
  LAYOUT, detectLayout, generateProject, layoutLabel, modelConfigPath, quickSyntaxCheck, readConfigSummary, validateProject,
} from './config.mjs'
import { askYesNo, collectWizardOptions } from './wizard.mjs'
import { ensureReleaseRuntime, runtimeBinaryPath } from './release.mjs'
import {
  childEnv, copyTree, dirExists, ensureDir, exeName, fileExists, hasFlag, maskSecret,
  resolveDeployDir, resolveProjectRoot, resourceDir,
} from './util.mjs'

const ok = (s) => `✓ ${s}`
const fail = (s) => `✗ ${s}`
const warn = (s) => `! ${s}`

function requireRoot() {
  const root = resolveProjectRoot()
  if (!root) {
    throw new Error(
      '未找到 wzai 运行目录（模板/资源）。请在源码仓库、发布包或 npm 安装的 wzai 包内运行，或设置 WZAI_REPO_ROOT。',
    )
  }
  return root
}

/** 源码仓库/发布包用 node cli/bin/wzai.mjs；npm 全局安装用 wzai。 */
function invocationPrefix(root) {
  const pkgRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..')
  const entry = process.argv[1] ? path.resolve(process.argv[1]) : ''
  if (root && path.resolve(root) === pkgRoot && !fileExists(path.join(root, 'wzai', 'go.mod'))) {
    if (entry.toLowerCase().startsWith(path.join(pkgRoot, 'bin').toLowerCase())) return 'wzai'
  }
  return 'node cli/bin/wzai.mjs'
}

function deployFromArgs(positionals, root, flags = {}) {
  return resolveDeployDir(flags.dir || positionals[0], root)
}

function isInteractive(flags) {
  return Boolean(processStdin.isTTY) && !hasFlag(flags, 'yes', 'y') && !flags.json
}

async function confirmOverwrite(deployDir) {
  const rl = readline.createInterface({ input: processStdin, output: processStdout })
  try {
    return await askYesNo(rl, `部署目录已存在配置：${deployDir}\n是否覆盖现有配置？`, false)
  } finally {
    rl.close()
  }
}

export async function runInit(parsed, options = {}) {
  const root = requireRoot()
  const { flags, positionals } = parsed
  const deployDir = options.deployDir || deployFromArgs(positionals, root, flags)
  const existing = detectLayout(deployDir) !== null
  const force = hasFlag(flags, 'force', 'f')
  if (existing && !force) {
    if (isInteractive(flags)) {
      const yes = await confirmOverwrite(deployDir)
      if (!yes) {
        console.log('已取消，未修改现有配置。')
        return 0
      }
    } else {
      throw new Error(`部署目录已存在配置：${deployDir}。如需覆盖请追加 --force。`)
    }
  }
  const wizardOptions = await collectWizardOptions({
    flags,
    interactive: isInteractive(flags) && !options.nonInteractive,
    input: processStdin,
    output: processStdout,
  })
  const meta = generateProject(root, deployDir, wizardOptions)
  const skipDb = hasFlag(flags, 'skip-db') || process.env.WZAI_SKIP_DB_INIT === '1'
  const redact = (text) => {
    let out = String(text ?? '')
    for (const secret of [wizardOptions.rootPassword, wizardOptions.dbDsn]) {
      if (secret && secret.length >= 3) out = out.split(secret).join('***')
    }
    return out
  }
  let dbStatus = 'skipped'
  if (!skipDb) {
    try {
      const binPath = await ensureBinary(root, {
        moduleDir: 'wzai', pkg: './cmd/wzai', baseName: 'wzai', flags, quiet: true,
      })
      const runCore = (args, extra = {}) => spawnSync(binPath, args, {
        cwd: deployDir,
        env: childEnv({ WZAI_INSTANCE_DIR: deployDir }),
        encoding: 'utf8',
        ...extra,
      })
      const migrate = runCore(['core', 'db', 'migrate'])
      if (migrate.error) throw new Error(`无法运行 core db migrate：${migrate.error.message}`)
      if (migrate.status !== 0) {
        throw new Error(`core db migrate 失败（退出码 ${migrate.status}）${redact(migrate.stderr || migrate.stdout || '')}`)
      }
      // root 密码仅通过 stdin 传递，不出现在命令行参数、日志或配置中。
      const bootstrap = runCore(
        ['core', 'auth', 'bootstrap-root', '--username', wizardOptions.rootUser, '--password-stdin'],
        { input: `${wizardOptions.rootPassword}\n` },
      )
      if (bootstrap.error) throw new Error(`无法运行 core auth bootstrap-root：${bootstrap.error.message}`)
      if (bootstrap.status !== 0) {
        throw new Error(`core auth bootstrap-root 失败（退出码 ${bootstrap.status}）${redact(bootstrap.stderr || bootstrap.stdout || '')}`)
      }
      dbStatus = 'ready'
    } catch (err) {
      const detail = redact(err?.message || err).trim()
      throw new Error(
        `数据库初始化失败：${detail}\n已生成的配置文件保留在 ${deployDir}。修复后请重新运行 wzai start 或 wzai init --force，也可使用 --skip-db 跳过并稍后手动初始化。`,
      )
    }
  }
  console.log('\n✅ 初始化完成')
  console.log(`   部署目录: ${deployDir}`)
  console.log('   运行实例: wzai（Bot + Human Agent 统一运行时）')
  console.log(`   模型服务: ${PROVIDERS[meta.provider]?.label || meta.provider}${meta.model ? ` / ${meta.model}` : ''}（可在后台修改）`)
  if (wizardOptions.apiKey === 'your-api-key') {
    console.log('   ⚠ API Key 仍是占位符 your-api-key，请启动后登录后台或在 WebUI 中填写后再开始聊天。')
    console.log(`     模型配置: ${modelConfigPath(deployDir, LAYOUT.UNIFIED)}`)
  }
  console.log(`   接入方式: ${meta.adapter || '后台配置（adapters: {}）'}`)
  const dbLabel = wizardOptions.dbType === 'postgres'
    ? 'PostgreSQL'
    : `SQLite（${wizardOptions.sqlitePath || 'data/wzai.db'}）`
  console.log(`   数据库:   ${dbLabel}`)
  if (dbStatus === 'ready') {
    console.log(`   root 账号: ${wizardOptions.rootUser}（已创建）`)
  } else {
    console.log(`   root 账号: ${wizardOptions.rootUser}（未创建）`)
    console.log('   数据库初始化已跳过：稍后运行 wzai start，或手动执行 wzai core db migrate 与 wzai core auth bootstrap-root 完成初始化。')
  }
  if (meta.webui) console.log(`   wzai WebUI:     http://127.0.0.1:${meta.botPort}`)
  if (meta.humanWebui) console.log(`   Human Agent UI: http://127.0.0.1:${meta.humanPort}`)
  console.log('   提示: 模型 / API Key / 接入方式 / 适配器 / Agent 可在启动后登录 WebUI 后台配置。')
  const cli = invocationPrefix(root)
  const target = flags.dir || positionals[0]
  console.log('\n下一步：')
  console.log(`  ${cli} start${target ? ` ${target}` : ''}`)
  if (cli === 'node cli/bin/wzai.mjs') console.log('  或直接运行  npm start')
  console.log(`  修改配置后可运行  ${cli} config show`)
  return 0
}

function moduleInvocation(root, moduleDir) {
  const modulePath = path.resolve(root, moduleDir)
  return { modulePath, hasSource: fileExists(path.join(modulePath, 'go.mod')) }
}

function maxGoSourceMtime(dir, rootSkip = new Set()) {
  let latest = 0
  const skipDirs = new Set(['.git', 'node_modules', 'data', 'logs', 'bin', 'temp', 'human', 'reference', 'docs', 'cli', 'frontend'])
  const walk = (current) => {
    let entries
    try {
      entries = fs.readdirSync(current, { withFileTypes: true })
    } catch {
      return
    }
    for (const entry of entries) {
      const p = path.join(current, entry.name)
      if (entry.isDirectory()) {
        if (skipDirs.has(entry.name) || rootSkip.has(p)) continue
        walk(p)
      } else if (entry.isFile()) {
        if (entry.name.endsWith('.go') || entry.name === 'go.mod' || entry.name === 'go.sum') {
          try {
            const t = fs.statSync(p).mtimeMs
            if (t > latest) latest = t
          } catch {}
        }
      }
    }
  }
  walk(dir)
  return latest
}

export async function ensureBinary(root, { moduleDir, pkg, baseName, flags = {}, force = false, quiet = false, rootSkip = [] }) {
  const binPath = path.join(root, 'bin', exeName(baseName))
  const { modulePath, hasSource } = moduleInvocation(root, moduleDir)
  const rebuild = force || hasFlag(flags, 'rebuild')
  if (!rebuild && fileExists(binPath)) {
    if (!hasSource) return binPath // release bundle prebuilt binary
    let binMtime = 0
    try {
      binMtime = fs.statSync(binPath).mtimeMs
    } catch {}
    if (binMtime >= maxGoSourceMtime(modulePath, new Set(rootSkip.map((p) => path.resolve(root, p))))) return binPath
  }
  if (!hasSource) {
    if (fileExists(binPath)) return binPath
    // npm 安装包：首次启动自动下载对应版本的 GitHub Release 预编译运行时。
    const runtimeRoot = await ensureReleaseRuntime({ quiet })
    const runtimeBin = path.join(runtimeRoot, 'bin', exeName(baseName))
    if (fileExists(runtimeBin)) return runtimeBin
    throw new Error(`发布包运行时缺少 ${baseName}：${runtimeBin}`)
  }
  const goCheck = spawnSync('go', ['version'], { encoding: 'utf8' })
  if (goCheck.status !== 0) {
    throw new Error('未找到可用的 Go 工具链，请安装 Go 1.26+ 并确保 go 在 PATH 中。')
  }
  ensureDir(path.dirname(binPath))
  if (!quiet) console.log(`🔨 正在编译 ${baseName} ...`)
  const res = spawnSync('go', ['build', '-trimpath', '-o', binPath, pkg], {
    cwd: modulePath,
    stdio: 'inherit',
    env: childEnv({ CGO_ENABLED: process.env.CGO_ENABLED || '0' }),
  })
  if (res.status !== 0) throw new Error(`编译 ${baseName} 失败（退出码 ${res.status}）`)
  if (!fileExists(binPath)) throw new Error(`编译完成但未找到输出文件：${binPath}`)
  return binPath
}

export async function buildBinaries(root, flags = {}, { quiet = false } = {}) {
  // 统一运行时：只构建 wzai/cmd/wzai 到 bin/wzai(.exe)。
  return [
    await ensureBinary(root, { moduleDir: 'wzai', pkg: './cmd/wzai', baseName: 'wzai', flags, quiet }),
  ]
}

/**
 * 启动参数：统一布局与旧 bot 布局直接运行 bin/wzai（默认启动 Bot + Human Agent）；
 * 旧 core 布局使用 `bin/wzai core run` 运行原核心。
 */
export function startArgsForLayout(layout) {
  return layout === LAYOUT.LEGACY_CORE ? ['core', 'run'] : []
}

/**
 * 启动环境变量：统一/旧 bot 布局由 wzai.yaml 的 instance_dir 决定实例目录（不注入 WZAI_INSTANCE_DIR）；
 * 旧 core 布局注入 WZAI_INSTANCE_DIR=部署目录。
 */
export function startEnvForLayout(layout, deployDir, res, currentResourceDir = process.env.WZAI_RESOURCE_DIR) {
  const envExtra = {}
  if (res && !currentResourceDir) envExtra.WZAI_RESOURCE_DIR = res
  if (layout === LAYOUT.LEGACY_CORE) envExtra.WZAI_INSTANCE_DIR = deployDir
  return envExtra
}

function runCommand(command, args, options = {}) {
  const res = spawnSync(command, args, { stdio: 'inherit', ...options })
  if (res.error) throw res.error
  return res.status ?? 0
}

export async function runStart(parsed) {
  const root = requireRoot()
  const { flags, positionals } = parsed
  let deployDir = deployFromArgs(positionals, root, flags)

  if (detectLayout(deployDir) === null) {
    if (isInteractive(flags)) {
      console.log('尚未初始化部署目录，先启动开箱向导...\n')
      const code = await runInit({ flags: { ...flags, force: true, dir: deployDir }, positionals: [] })
      if (code !== 0) return code
    } else {
      throw new Error(`未找到部署配置：${deployDir}。请先运行 wzai init，或直接运行 wzai init --yes。`)
    }
  }

  const validation = validateProject(deployDir)
  for (const msg of validation.errors) console.error(fail(msg))
  if (!validation.ok) return 1
  for (const msg of validation.warnings) console.warn(warn(msg))
  for (const msg of quickSyntaxCheck(deployDir)) console.warn(warn(msg))

  const layout = validation.layout
  const binPath = await ensureBinary(root, {
    moduleDir: 'wzai', pkg: './cmd/wzai', baseName: 'wzai', flags, quiet: flags.quiet,
  })

  const res = layout === LAYOUT.LEGACY_CORE
    ? (resourceDir(root, 'core') || resourceDir(root, 'bot'))
    : resourceDir(root, 'bot')
  const envExtra = startEnvForLayout(layout, deployDir, res)
  if (layout === LAYOUT.LEGACY_BOT) {
    ensureDir(path.join(deployDir, 'human', 'data'))
    ensureDir(path.join(deployDir, 'human', 'logs'))
  } else if (layout === LAYOUT.LEGACY_CORE) {
    ensureDir(path.join(deployDir, 'data'))
    ensureDir(path.join(deployDir, 'logs'))
  } else {
    for (const d of ['data', 'logs', 'plugins', 'plugins_ext']) ensureDir(path.join(deployDir, d))
  }

  const meta = validation.summary.meta || {}
  console.log('\n🚀 wzai 启动中...')
  console.log(`   部署布局: ${layoutLabel(layout)}`)
  console.log(`   配置: ${deployDir}`)
  if (layout === LAYOUT.LEGACY_CORE) {
    console.log(`   Agent WebUI:    http://127.0.0.1:${validation.summary.humanPort}`)
  } else {
    if (meta.webui !== false) console.log(`   wzai WebUI:     http://127.0.0.1:${validation.summary.botPort}`)
    if (meta.humanWebui !== false) console.log(`   Human Agent UI: http://127.0.0.1:${validation.summary.humanPort}`)
  }
  if (meta.adapter === 'stdin') console.log('   控制台模式：直接输入消息并回车；Ctrl+C 退出。')
  console.log('')

  const args = startArgsForLayout(layout)
  const env = childEnv(envExtra)
  return await new Promise((resolve, reject) => {
    const child = spawn(binPath, args, { cwd: deployDir, env, stdio: 'inherit' })
    let stopping = false
    const forward = (signal) => {
      if (stopping) return
      stopping = true
      try {
        child.kill(signal)
      } catch {
        try { child.kill() } catch {}
      }
      setTimeout(() => {
        try { child.kill('SIGKILL') } catch {}
      }, 5000).unref()
    }
    const onSigInt = () => forward('SIGINT')
    const onSigTerm = () => forward('SIGTERM')
    process.on('SIGINT', onSigInt)
    process.on('SIGTERM', onSigTerm)
    child.on('error', (err) => {
      process.off('SIGINT', onSigInt)
      process.off('SIGTERM', onSigTerm)
      reject(err)
    })
    child.on('exit', (code, signal) => {
      process.off('SIGINT', onSigInt)
      process.off('SIGTERM', onSigTerm)
      if (signal) {
        console.log(`\n进程已停止（${signal}）`)
        resolve(0)
        return
      }
      if (code === 42) {
        console.log('\n核心请求重启（退出码 42）。已由核心自身处理重启；可重新执行 wzai start。')
        resolve(42)
        return
      }
      resolve(code ?? 0)
    })
  })
}

function canListen(host, port) {
  return new Promise((resolve) => {
    const server = net.createServer()
    server.once('error', () => resolve(false))
    server.once('listening', () => server.close(() => resolve(true)))
    try {
      server.listen(port, host)
    } catch {
      resolve(false)
    }
  })
}

export async function runDoctor(parsed) {
  const root = resolveProjectRoot()
  const { flags, positionals } = parsed
  const problems = []
  const warnings = []
  console.log('🩺 wzai doctor\n')
  const nodeMajor = Number(process.versions.node.split('.')[0])
  if (nodeMajor >= 18) console.log(ok(`Node.js ${process.versions.node}`))
  else { problems.push(`Node.js 版本过低：${process.versions.node}（需要 >= 18）`); console.log(fail(problems.at(-1))) }

  if (root) {
    console.log(ok(`项目根目录：${root}`))
    const hasSource = fileExists(path.join(root, 'wzai', 'go.mod'))
    const hasBundled = fileExists(path.join(root, 'bin', exeName('wzai')))
    if (hasSource || hasBundled) {
      const go = spawnSync('go', ['version'], { encoding: 'utf8' })
      if (go.status === 0) console.log(ok(go.stdout.trim()))
      else if (hasBundled) console.log(ok('使用发布包预编译二进制（无需 Go 工具链）'))
      else {
        warnings.push('未检测到 Go 工具链：从源码启动需要 Go 1.26+')
        console.log(warn(warnings.at(-1)))
      }
    } else {
      const cached = fileExists(runtimeBinaryPath('wzai'))
      if (cached) console.log(ok('npm 模式：已缓存预编译运行时（无需 Go 工具链）'))
      else console.log(ok('npm 模式：首次 start 会自动下载对应版本的预编译运行时（无需 Go 工具链）'))
    }
  } else {
    problems.push('未找到 wzai 运行目录（请在源码仓库/发布包内运行，或设置 WZAI_REPO_ROOT）')
    console.log(fail(problems.at(-1)))
  }

  const deployDir = resolveDeployDir(flags.dir || positionals[0], root)
  const validation = validateProject(deployDir)
  if (validation.layout) {
    const layout = validation.layout
    console.log(ok(`部署目录：${deployDir}（${layoutLabel(layout)}）`))
    for (const e of validation.errors) { problems.push(e); console.log(fail(e)) }
    for (const w of validation.warnings) { warnings.push(w); console.log(warn(w)) }
    for (const p of quickSyntaxCheck(deployDir)) { problems.push(p); console.log(fail(p)) }
    const summary = validation.summary
    if (summary?.providerName) console.log(ok(`模型提供方：${summary.providerName} ${summary.baseUrl} / ${summary.model}`))
    if (summary?.apiKey) console.log(ok(`API Key：${maskSecret(summary.apiKey)}`))
    if (summary?.dbType) console.log(ok(`数据库：${summary.dbType === 'postgres' ? 'PostgreSQL' : 'SQLite'}`))
    if (summary?.rootUser) console.log(ok(`root 账号：${summary.rootUser}`))
    if (summary?.nickname) console.log(ok(`Bot 昵称：${summary.nickname}`))
    if (root) {
      const res = layout === LAYOUT.LEGACY_CORE
        ? (resourceDir(root, 'core') || resourceDir(root, 'bot'))
        : resourceDir(root, 'bot')
      if (res) console.log(ok(`资源目录（prompts/locales）：${res}`))
      else { warnings.push('未找到 prompts/locales 资源目录，WebUI/提示词可能无法加载'); console.log(warn(warnings.at(-1))) }
      const bin = path.join(root, 'bin', exeName('wzai'))
      const sourceMod = fileExists(path.join(root, 'wzai', 'go.mod'))
      if (fileExists(bin)) console.log(ok(`已编译二进制：${bin}`))
      else if (!sourceMod) {
        const cached = runtimeBinaryPath('wzai')
        if (fileExists(cached)) console.log(ok(`已缓存预编译运行时：${cached}`))
        else console.log(warn('npm 模式：首次 start 时会自动下载对应版本的预编译运行时'))
      } else console.log(warn('尚未编译二进制，首次 start 时会自动编译'))
    }
    if (layout !== LAYOUT.LEGACY_CORE && summary?.meta?.webui !== false) {
      const free = await canListen('127.0.0.1', summary.botPort)
      if (free) console.log(ok(`端口 ${summary.botPort} 可用（wzai WebUI）`))
      else console.log(warn(`端口 ${summary.botPort} 已被占用（wzai WebUI 会自动尝试其他空闲端口）`))
    }
    if (layout === LAYOUT.LEGACY_CORE || summary?.meta?.humanWebui !== false) {
      const free = await canListen('127.0.0.1', summary.humanPort)
      if (free) console.log(ok(`端口 ${summary.humanPort} 可用（Human Agent WebUI）`))
      else { warnings.push(`端口 ${summary.humanPort} 已被占用（Human Agent WebUI）`); console.log(warn(warnings.at(-1))) }
    }
  } else {
    problems.push(`未初始化部署目录：${deployDir}`)
    console.log(warn(problems.at(-1)))
    console.log(`  运行 ${invocationPrefix(root)} init 开始开箱向导。`)
  }
  console.log('')
  if (problems.length > 0) {
    console.log(`诊断完成：${problems.length} 个问题，${warnings.length} 个警告`)
    return 1
  }
  console.log(`诊断完成：一切就绪 ✓（${warnings.length} 个警告）`)
  return 0
}

export async function runConfig(parsed) {
  const root = resolveProjectRoot()
  const { flags, positionals } = parsed
  const sub = positionals[0] || 'show'
  if (sub === 'wizard' || sub === 'init') {
    const targetDir = resolveDeployDir(flags.dir || positionals[1], root)
    return await runInit({ flags: { ...flags, force: hasFlag(flags, 'force', 'f'), dir: targetDir }, positionals: [] })
  }
  const deployDir = resolveDeployDir(flags.dir || positionals[1], root)
  const layout = detectLayout(deployDir)
  if (!layout) throw new Error(`未找到部署配置：${deployDir}，请先运行 wzai init`)
  if (sub === 'show') {
    const s = readConfigSummary(deployDir)
    console.log(`部署目录: ${deployDir}`)
    console.log(`部署布局: ${layoutLabel(layout)}`)
    console.log(`提供方:   ${s.providerName || '(未设置)'}`)
    console.log(`Base URL: ${s.baseUrl || '(未设置)'}`)
    console.log(`模型:     ${s.model || '(未设置)'}`)
    console.log(`API Key:  ${s.apiKeyPlaceholder ? '(占位符 your-api-key，需要填写)' : maskSecret(s.apiKey)}`)
    if (s.dbType) console.log(`数据库:   ${s.dbType === 'postgres' ? 'PostgreSQL' : 'SQLite'}`)
    if (s.rootUser) console.log(`root:     ${s.rootUser}`)
    console.log(`昵称:     ${s.nickname || '(未设置)'}`)
    console.log(`文件:`)
    for (const f of s.files) console.log(`  - ${f}`)
    return 0
  }
  if (sub === 'path') {
    console.log(modelConfigPath(deployDir, layout))
    return 0
  }
  if (sub === 'validate') {
    const v = validateProject(deployDir)
    for (const e of v.errors) console.error(fail(e))
    for (const w of v.warnings) console.warn(warn(w))
    for (const p of quickSyntaxCheck(deployDir)) console.error(fail(p))
    if (!v.ok || quickSyntaxCheck(deployDir).length > 0) return 1
    console.log('配置校验通过 ✓')
    return 0
  }
  if (sub === 'edit') {
    const target = modelConfigPath(deployDir, layout)
    const editor = process.env.EDITOR || process.env.VISUAL || (process.platform === 'win32' ? 'notepad' : 'nano')
    console.log(`打开 ${target}（编辑器：${editor}）`)
    const status = runCommand(editor, [target], { cwd: deployDir })
    return status
  }
  throw new Error(`未知 config 子命令：${sub}（可用 show/validate/edit/path/wizard）`)
}

export async function runBuild(parsed) {
  const root = requireRoot()
  if (!fileExists(path.join(root, 'wzai', 'go.mod'))) {
    throw new Error('当前目录不包含 Go 源码（npm 安装包仅提供运行时下载）；请在源码仓库或完整发布包中运行 wzai build。')
  }
  const { flags } = parsed
  const binPaths = await buildBinaries(root, flags)
  for (const p of binPaths) console.log(ok(`构建完成：${p}`))
  if (hasFlag(flags, 'frontend', 'all')) {
    const feDir = path.join(root, 'frontend')
    if (!dirExists(feDir)) throw new Error(`未找到前端目录：${feDir}`)
    console.log('🎨 构建 WebUI 前端（需要 pnpm）...')
    const pnpm = spawnSync('pnpm', ['--version'], { encoding: 'utf8' })
    if (pnpm.status !== 0) {
      throw new Error('未找到 pnpm。请先安装 pnpm（npm install -g pnpm），再运行 wzai build --frontend。')
    }
    if (!dirExists(path.join(feDir, 'node_modules'))) {
      const code = runCommand('pnpm', ['install'], { cwd: feDir })
      if (code !== 0) throw new Error('pnpm install 失败')
    }
    const code = runCommand('pnpm', ['build:antd'], { cwd: feDir })
    if (code !== 0) throw new Error('前端构建失败')
    const dist = path.join(feDir, 'apps', 'web-antd', 'dist')
    if (!dirExists(dist)) throw new Error(`未找到前端构建产物：${dist}`)
    const target = path.join(root, 'wzai', 'webui_dist')
    fs.rmSync(target, { recursive: true, force: true })
    copyTree(dist, target)
    console.log(ok(`前端已同步到 ${target}；如需嵌入二进制请重新运行 wzai build --rebuild。`))
  }
  return 0
}

export async function runDocs(parsed) {
  const root = requireRoot()
  const { flags, positionals } = parsed
  const sub = positionals[0] || 'dev'
  const docsDir = path.join(root, 'docs')
  if (!fileExists(path.join(docsDir, 'package.json'))) throw new Error(`未找到文档工程：${docsDir}`)
  const script = sub === 'dev' || sub === 'build' || sub === 'preview' ? sub : null
  if (!script) throw new Error(`未知 docs 子命令：${sub}（可用 dev/build/preview）`)
  if (!dirExists(path.join(docsDir, 'node_modules'))) {
    console.log('📦 首次运行文档站点，安装 VitePress 依赖...')
    const install = runCommand('npm', ['install', '--no-audit', '--no-fund'], { cwd: docsDir })
    if (install !== 0) throw new Error('文档依赖安装失败')
  }
  const args = ['run', script]
  if (hasFlag(flags, 'host')) args.push('--', '--host', '0.0.0.0')
  return runCommand('npm', args, { cwd: docsDir })
}

export function printVersion() {
  console.log(`wzai CLI v${CLI_VERSION}`)
  console.log('npm:    https://www.npmjs.com/package/@wzai/cli')
  console.log('GitHub: https://github.com/wzaidev/wzai')
  console.log('Docs:   https://wzaidev.github.io/wzai/')
}

export function printHelp() {
  console.log(`wzai CLI v${CLI_VERSION} — wzai 开箱即用 CLI

用法:
  wzai init [部署目录] [选项]       交互式向导：只问数据库 + root 账号，生成统一部署目录并初始化数据库
  wzai start [部署目录] [选项]      启动 wzai 运行时（未初始化时自动进入向导）
  wzai doctor [部署目录]            检查环境、配置、资源目录与端口
  wzai config show [部署目录]       查看当前配置摘要（API Key 脱敏，显示数据库与 root 账号）
  wzai config validate [部署目录]   校验配置文件
  wzai config edit [部署目录]       用系统编辑器打开模型配置
  wzai config path [部署目录]       输出模型配置文件路径
  wzai config wizard [部署目录]     重新运行配置向导（覆盖现有配置）
  wzai build [--rebuild] [--frontend]  编译 wzai 二进制到 bin/wzai（仅源码仓库/完整发布包）
  wzai docs [dev|build|preview]     启动 / 构建 VitePress 文档（仅源码仓库）
  wzai version | help               版本与帮助

统一运行时说明:
  默认启动 wzai Bot + Human Agent（Agent 核心已内嵌），单二进制 bin/wzai。
  高级用法可直接运行 bin/wzai core run 运行原 Agent 核心；旧 bot/core 部署布局仍可被自动识别并启动。
  wzai init 只询问数据库与 root 管理员账号；模型 / API Key / 接入方式 / 适配器 / Agent 在启动后登录 WebUI 后台配置。

常用 init 选项:
  --yes, -y                     非交互，使用默认值/传入参数
  --dir <目录>                  指定部署目录（等价于位置参数）
  --db sqlite|postgres          数据库类型（默认 sqlite）
  --sqlite-path <路径>          SQLite 路径（相对部署目录，默认 data/wzai.db）
  --db-dsn <DSN>                PostgreSQL DSN，例如 postgres://user:pass@host:5432/wzai?sslmode=disable
  --db-host/--db-port/--db-user/--db-password/--db-name/--db-sslmode
                                使用分段参数拼出 PostgreSQL DSN
  --root-user <名称>            root 管理员用户名（默认 ${DEFAULT_ROOT_USER}）
  --root-password <密码>        非交互必填：root 管理员密码（不写入配置/日志/meta）
  --force, -f                   覆盖已有部署配置
  --skip-db                     跳过数据库初始化与 root 创建（测试/稍后手动初始化）
                               也可用环境变量 WZAI_SKIP_DB_INIT=1

高级/兼容选项（不再询问，仍可用 flags 覆盖）:
  --provider deepseek|openai|openrouter|siliconflow|ollama|custom
  --api-key <KEY>               模型 API Key（占位符 your-api-key；不是 root 密码）
  --model <名称>                模型名称，例如 deepseek-chat
  --base-url <URL>              自定义模型接口地址
  --adapter stdin|onebot11-ws|onebot11-reverse
                                显式指定时按旧逻辑写入 adapters，默认留空由后台配置
  --owner <ID> / --nickname <昵称>
  --no-webui / --no-human-webui 关闭对应 WebUI
  --human-port <端口>           Human Agent WebUI 端口（默认 ${DEFAULT_HUMAN_PORT}）
  --bot-port <端口>             wzai WebUI 端口（默认 ${DEFAULT_BOT_PORT}）
  --ws-host/--ws-port/--ws-token/--ws-path  OneBot 连接参数（配合 --adapter）

示例:
  # npm 全局安装后
  npm install -g @wzai/cli
  wzai init
  wzai init --yes --root-user root --root-password 'your-root-password'
  wzai start

  # PostgreSQL
  wzai init --yes --db postgres --db-host 127.0.0.1 --db-port 5432 \\
    --db-user wzai --db-password secret --db-name wzai --db-sslmode disable \\
    --root-password 'your-root-password'

  # 或免安装直接运行
  npx @wzai/cli init

  # 从源码仓库运行
  npm run wzai -- init
  npm start
`)
}
