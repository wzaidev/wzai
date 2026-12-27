import test from 'node:test'
import assert from 'node:assert/strict'
import fs from 'node:fs'
import os from 'node:os'
import path from 'node:path'
import { spawnSync } from 'node:child_process'
import { fileURLToPath } from 'node:url'
import { buildBinaries, ensureBinary, startArgsForLayout, startEnvForLayout } from '../src/commands.mjs'
import { LAYOUT, detectLayout } from '../src/config.mjs'

const cliRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..')
const repoRoot = path.resolve(cliRoot, '..')
const cli = path.join(cliRoot, 'bin', 'wzai.mjs')

function tmpDir() {
  return fs.mkdtempSync(path.join(os.tmpdir(), 'wzai-cli-test-'))
}

function run(args, opts = {}) {
  return spawnSync(process.execPath, [cli, ...args], {
    cwd: repoRoot,
    encoding: 'utf8',
    env: { ...process.env, WZAI_REPO_ROOT: repoRoot, ...(opts.env || {}) },
    timeout: 20000,
  })
}

test('init --yes generates a unified wzai deployment (stdin + ollama)', () => {
  const dir = tmpDir()
  const r = run([
    'init', '--yes', '--dir', dir,
    '--provider', 'ollama', '--model', 'qwen2.5:7b',
    '--adapter', 'stdin', '--nickname', '测试助手',
    '--bot-port', '18080', '--human-port', '18010',
  ])
  assert.equal(r.status, 0, r.stderr + r.stdout)
  assert.match(r.stdout, /初始化完成/)

  const yaml = fs.readFileSync(path.join(dir, 'wzai.yaml'), 'utf8')
  assert.match(yaml, /owners:\n\s+- "stdin"/)
  assert.match(yaml, /stdin: \{\}/)
  assert.match(yaml, /instance_dir: "\."/)
  assert.match(yaml, /operators:\n\s+- "stdin:stdin"/)
  assert.match(yaml, /addr: "127\.0\.0\.1:18080"/)

  const model = fs.readFileSync(path.join(dir, 'config', 'model_config.toml'), 'utf8')
  assert.match(model, /auth_type = "none"/)
  assert.match(model, /model_identifier = "qwen2\.5:7b"/)
  assert.doesNotMatch(model, /your-api-key/)
  const bot = fs.readFileSync(path.join(dir, 'config', 'bot_config.toml'), 'utf8')
  assert.match(bot, /nickname = "测试助手"/)
  assert.match(bot, /port = 18010/)
  assert.match(bot, /host = "127\.0\.0\.1"/)

  for (const name of ['base.json', 'groups.json', 'personalization.json', 'settings.json']) {
    assert.equal(fs.existsSync(path.join(dir, 'config', 'chat', name)), true, `missing config/chat/${name}`)
  }
  assert.equal(fs.existsSync(path.join(dir, 'config', 'core', 'access-control.json')), true)
  for (const d of ['data', 'logs', 'plugins', 'plugins_ext']) {
    assert.equal(fs.statSync(path.join(dir, d)).isDirectory(), true, `missing dir ${d}`)
  }
  assert.equal(fs.existsSync(path.join(dir, 'human', 'config')), false)
  assert.equal(fs.existsSync(path.join(dir, 'human')), false)

  const meta = JSON.parse(fs.readFileSync(path.join(dir, '.wzai-meta.json'), 'utf8'))
  assert.equal(meta.schema, 2)
  assert.equal(meta.mode, 'wzai')
  assert.equal(meta.provider, 'ollama')
  assert.equal(meta.adapter, 'stdin')
  assert.equal(meta.botPort, 18080)
  assert.equal(meta.humanPort, 18010)
  assert.equal(detectLayout(dir), LAYOUT.UNIFIED)

  // config show 必须脱敏 API Key（none 模式下显示为空）
  const show = run(['config', 'show', dir])
  assert.equal(show.status, 0, show.stderr)
  assert.match(show.stdout, /部署布局: wzai/)
  assert.match(show.stdout, /qwen2\.5:7b/)
  assert.match(show.stdout, /config[\\/]model_config\.toml/)

  const cfgPath = run(['config', 'path', dir])
  assert.equal(cfgPath.status, 0, cfgPath.stderr)
  assert.equal(path.resolve(cfgPath.stdout.trim()), path.resolve(dir, 'config', 'model_config.toml'))

  const validate = run(['config', 'validate', dir])
  assert.equal(validate.status, 0, validate.stderr + validate.stdout)
  assert.match(validate.stdout, /配置校验通过/)

  const doctor = run(['doctor', dir])
  assert.equal(doctor.status, 0, doctor.stderr + doctor.stdout)
  assert.match(doctor.stdout, /一切就绪/)
  assert.match(doctor.stdout, /尚未编译二进制|bin[\\/]wzai/)
  assert.doesNotMatch(doctor.stdout, /wzai-bot/)
})

test('init --yes with api key generates bearer config and config show masks secret', () => {
  const dir = tmpDir()
  const secret = 'sk-super-secret-value-12345'
  const r = run([
    'init', '--yes', '--dir', dir, '--provider', 'deepseek',
    '--api-key', secret, '--adapter', 'onebot11-ws', '--owner', '987654321',
    '--ws-port', '13001', '--human-port', '18012', '--bot-port', '18082',
  ])
  assert.equal(r.status, 0, r.stderr + r.stdout)
  assert.doesNotMatch(r.stdout, new RegExp(secret))
  const model = fs.readFileSync(path.join(dir, 'config', 'model_config.toml'), 'utf8')
  assert.match(model, new RegExp(secret))
  assert.match(model, /auth_type = "bearer"/)
  const yaml = fs.readFileSync(path.join(dir, 'wzai.yaml'), 'utf8')
  assert.match(yaml, /protocol: "ws"/)
  assert.match(yaml, /port: 13001/)
  assert.match(yaml, /owners:\n\s+- "987654321"/)
  assert.match(yaml, /onebotv11:987654321/)
  assert.match(yaml, /instance_dir: "\."/)

  const show = run(['config', 'show', dir])
  assert.equal(show.status, 0)
  assert.doesNotMatch(show.stdout, new RegExp(secret))
  assert.match(show.stdout, /sk-\*+45/)

  // overwrite protection: without --force non-interactive fails, with --force succeeds
  const again = run(['init', '--yes', '--dir', dir, '--provider', 'deepseek'])
  assert.notEqual(again.status, 0)
  assert.match(again.stderr + again.stdout, /--force/)
  const forced = run(['init', '--yes', '--force', '--dir', dir, '--provider', 'deepseek', '--api-key', 'sk-new-key-123456'])
  assert.equal(forced.status, 0, forced.stderr + forced.stdout)
  const meta = JSON.parse(fs.readFileSync(path.join(dir, '.wzai-meta.json'), 'utf8'))
  assert.equal(meta.mode, 'wzai')
  assert.equal(meta.schema, 2)
})

test('legacy --mode core flag is harmless and still generates the unified layout', () => {
  const dir = tmpDir()
  const r = run([
    'init', '--yes', '--dir', dir, '--mode', 'core', '--provider', 'openai',
    '--api-key', 'sk-openai-demo-key', '--model', 'gpt-4o-mini', '--adapter', 'stdin',
  ])
  assert.equal(r.status, 0, r.stderr + r.stdout)
  assert.equal(fs.existsSync(path.join(dir, 'wzai.yaml')), true)
  assert.equal(fs.existsSync(path.join(dir, 'config', 'bot_config.toml')), true)
  assert.equal(fs.existsSync(path.join(dir, 'config', 'model_config.toml')), true)
  assert.equal(fs.existsSync(path.join(dir, 'config', 'core', 'access-control.json')), true)
  assert.equal(fs.existsSync(path.join(dir, 'human', 'config')), false)
  const model = fs.readFileSync(path.join(dir, 'config', 'model_config.toml'), 'utf8')
  assert.match(model, /https:\/\/api\.openai\.com\/v1/)
  assert.match(model, /gpt-4o-mini/)
  const meta = JSON.parse(fs.readFileSync(path.join(dir, '.wzai-meta.json'), 'utf8'))
  assert.equal(meta.mode, 'wzai')
  assert.equal(meta.schema, 2)
  const validate = run(['config', 'validate', dir])
  assert.equal(validate.status, 0, validate.stderr + validate.stdout)
})

test('legacy core layout (config/bot_config.toml + model_config.toml, no wzai.yaml) is detected and works', () => {
  const dir = tmpDir()
  const seed = run([
    'init', '--yes', '--dir', dir, '--provider', 'openai',
    '--api-key', 'sk-openai-legacy-key', '--model', 'gpt-4o-mini',
    '--adapter', 'stdin', '--human-port', '18013',
  ])
  assert.equal(seed.status, 0, seed.stderr + seed.stdout)
  // 还原旧 core 布局：只有根 config/bot_config.toml + model_config.toml，无 wzai.yaml / meta / chat / core。
  fs.rmSync(path.join(dir, 'wzai.yaml'))
  fs.rmSync(path.join(dir, '.wzai-meta.json'))
  fs.rmSync(path.join(dir, 'config', 'chat'), { recursive: true, force: true })
  fs.rmSync(path.join(dir, 'config', 'core'), { recursive: true, force: true })
  assert.equal(fs.existsSync(path.join(dir, 'config', 'bot_config.toml')), true)
  assert.equal(fs.existsSync(path.join(dir, 'config', 'model_config.toml')), true)
  assert.equal(detectLayout(dir), LAYOUT.LEGACY_CORE)

  const show = run(['config', 'show', dir])
  assert.equal(show.status, 0, show.stderr + show.stdout)
  assert.match(show.stdout, /部署布局: 旧 core 布局/)
  assert.match(show.stdout, /gpt-4o-mini/)
  assert.doesNotMatch(show.stdout, /sk-openai-legacy-key/)
  assert.match(show.stdout, /config[\\/]model_config\.toml/)

  const cfgPath = run(['config', 'path', dir])
  assert.equal(cfgPath.status, 0, cfgPath.stderr)
  assert.equal(path.resolve(cfgPath.stdout.trim()), path.resolve(dir, 'config', 'model_config.toml'))

  const validate = run(['config', 'validate', dir])
  assert.equal(validate.status, 0, validate.stderr + validate.stdout)
  assert.match(validate.stdout, /配置校验通过/)

  const doctor = run(['doctor', dir])
  assert.equal(doctor.status, 0, doctor.stderr + doctor.stdout)
  assert.match(doctor.stdout, /旧 core 布局/)
  assert.match(doctor.stdout, /一切就绪/)
})

test('legacy bot layout (human/config + wzai.yaml instance_dir human) is detected and works', () => {
  const dir = tmpDir()
  const secret = 'sk-legacy-bot-secret-67890'
  const seed = run([
    'init', '--yes', '--dir', dir, '--provider', 'deepseek',
    '--api-key', secret, '--adapter', 'stdin', '--nickname', '旧助手',
    '--bot-port', '18083', '--human-port', '18014',
  ])
  assert.equal(seed.status, 0, seed.stderr + seed.stdout)

  // 还原旧 bot 布局：配置移动到 human/config，数据在 human/data，wzai.yaml instance_dir: human，meta schema 1 mode bot。
  fs.mkdirSync(path.join(dir, 'human', 'config'), { recursive: true })
  fs.mkdirSync(path.join(dir, 'human', 'data'), { recursive: true })
  fs.mkdirSync(path.join(dir, 'human', 'logs'), { recursive: true })
  fs.renameSync(path.join(dir, 'config', 'bot_config.toml'), path.join(dir, 'human', 'config', 'bot_config.toml'))
  fs.renameSync(path.join(dir, 'config', 'model_config.toml'), path.join(dir, 'human', 'config', 'model_config.toml'))
  const yamlPath = path.join(dir, 'wzai.yaml')
  fs.writeFileSync(yamlPath, fs.readFileSync(yamlPath, 'utf8').replace('instance_dir: "."', 'instance_dir: "human"'))
  const metaPath = path.join(dir, '.wzai-meta.json')
  const meta = JSON.parse(fs.readFileSync(metaPath, 'utf8'))
  meta.schema = 1
  meta.mode = 'bot'
  fs.writeFileSync(metaPath, `${JSON.stringify(meta, null, 2)}\n`)
  fs.writeFileSync(path.join(dir, 'human', 'data', 'keep.txt'), 'existing user data')
  assert.equal(fs.existsSync(path.join(dir, 'config', 'bot_config.toml')), false)
  assert.equal(detectLayout(dir), LAYOUT.LEGACY_BOT)

  const show = run(['config', 'show', dir])
  assert.equal(show.status, 0, show.stderr + show.stdout)
  assert.match(show.stdout, /部署布局: 旧 bot 布局/)
  assert.match(show.stdout, /旧助手/)
  assert.doesNotMatch(show.stdout, new RegExp(secret))
  assert.match(show.stdout, /human[\\/]config[\\/]model_config\.toml/)

  const cfgPath = run(['config', 'path', dir])
  assert.equal(cfgPath.status, 0, cfgPath.stderr)
  assert.equal(path.resolve(cfgPath.stdout.trim()), path.resolve(dir, 'human', 'config', 'model_config.toml'))

  const validate = run(['config', 'validate', dir])
  assert.equal(validate.status, 0, validate.stderr + validate.stdout)
  assert.match(validate.stdout, /配置校验通过/)

  const doctor = run(['doctor', dir])
  assert.equal(doctor.status, 0, doctor.stderr + doctor.stdout)
  assert.match(doctor.stdout, /旧 bot 布局/)
  assert.match(doctor.stdout, /一切就绪/)
  // 兼容读取不得改动已有用户数据
  assert.equal(fs.readFileSync(path.join(dir, 'human', 'data', 'keep.txt'), 'utf8'), 'existing user data')
})

test('help/version and unknown command behavior', () => {
  const help = run(['help'])
  assert.equal(help.status, 0)
  assert.match(help.stdout, /开箱即用 CLI/)
  assert.match(help.stdout, /wzai init/)
  assert.match(help.stdout, /wzai start/)
  assert.match(help.stdout, /bin\/wzai/)
  assert.doesNotMatch(help.stdout, /--mode\s/)
  const version = run(['--version'])
  assert.equal(version.status, 0)
  assert.match(version.stdout, /wzai CLI v/)
  assert.match(version.stdout, /npmjs\.com\/package\/@wzai\/cli/)
  const unknown = run(['no-such-command'])
  assert.equal(unknown.status, 2)
  assert.match(unknown.stderr + unknown.stdout, /未知命令/)
})

test('npm package @wzai/cli is self-contained and works outside the repository', () => {
  const packDir = tmpDir()
  const npmExec = process.env.npm_execpath
  const pack = npmExec && npmExec.endsWith('.js')
    ? spawnSync(process.execPath, [npmExec, 'pack', '--pack-destination', packDir], {
      cwd: cliRoot, encoding: 'utf8', timeout: 60000,
    })
    : spawnSync(process.platform === 'win32' ? 'npm.cmd' : 'npm', ['pack', '--pack-destination', packDir], {
      cwd: cliRoot, encoding: 'utf8', timeout: 60000, shell: process.platform === 'win32',
    })
  assert.equal(pack.status, 0, `${pack.error?.message || ''}\n${pack.stderr || ''}${pack.stdout || ''}`)
  const tgzName = fs.readdirSync(packDir).find((f) => f.endsWith('.tgz'))
  assert.ok(tgzName, 'npm pack should produce a tarball')
  assert.match(tgzName, /^wzai-cli-\d+\.\d+\.\d+.*\.tgz$/)

  const installDir = tmpDir()
  const extracted = spawnSync('tar', ['-xzf', path.join(packDir, tgzName), '-C', installDir], { encoding: 'utf8' })
  assert.equal(extracted.status, 0, extracted.stderr)
  const pkgRoot = path.join(installDir, 'node_modules', 'wzai')
  fs.mkdirSync(path.dirname(pkgRoot), { recursive: true })
  fs.renameSync(path.join(installDir, 'package'), pkgRoot)

  const pkg = JSON.parse(fs.readFileSync(path.join(pkgRoot, 'package.json'), 'utf8'))
  assert.equal(pkg.name, '@wzai/cli')
  assert.equal(pkg.publishConfig.access, 'public')
  assert.equal(pkg.bin.wzai, 'bin/wzai.mjs')
  assert.equal(fs.existsSync(path.join(pkgRoot, 'templates', 'wzai', 'bot_config.toml')), true)
  assert.equal(fs.existsSync(path.join(pkgRoot, 'templates', 'wzai', 'model_config.toml')), true)
  assert.equal(fs.existsSync(path.join(pkgRoot, 'templates', 'wzai', 'config', 'core', 'access-control.json')), true)
  assert.equal(fs.existsSync(path.join(pkgRoot, 'resources', 'prompts')), true)
  assert.equal(fs.existsSync(path.join(pkgRoot, 'resources', 'locales')), true)
  assert.equal(fs.existsSync(path.join(pkgRoot, 'LICENSE')), true)

  const env = { ...process.env }
  delete env.WZAI_REPO_ROOT
  delete env.WZAI_DEPLOY_DIR
  const deployDir = tmpDir()
  const cli = path.join(pkgRoot, 'bin', 'wzai.mjs')
  const init = spawnSync(process.execPath, [
    cli, 'init', '--yes', '--dir', deployDir, '--provider', 'ollama',
    '--model', 'qwen2.5:7b', '--adapter', 'stdin', '--bot-port', '18090', '--human-port', '18011',
  ], { cwd: installDir, encoding: 'utf8', env, timeout: 20000 })
  assert.equal(init.status, 0, init.stderr + init.stdout)
  assert.match(init.stdout, /wzai start/)
  assert.doesNotMatch(init.stdout, /node cli\/bin\/wzai\.mjs start/)
  assert.equal(fs.existsSync(path.join(deployDir, 'config', 'model_config.toml')), true)
  assert.equal(fs.existsSync(path.join(deployDir, 'config', 'chat', 'base.json')), true)
  assert.equal(fs.existsSync(path.join(deployDir, 'human', 'config')), false)

  const doctor = spawnSync(process.execPath, [cli, 'doctor', deployDir], {
    cwd: installDir, encoding: 'utf8', env, timeout: 20000,
  })
  assert.equal(doctor.status, 0, doctor.stderr + doctor.stdout)
  assert.match(doctor.stdout, /npm 模式/)
  assert.match(doctor.stdout, /资源目录（prompts\/locales）/)
  assert.match(doctor.stdout, /一切就绪/)

  const show = spawnSync(process.execPath, [cli, 'config', 'show', deployDir], {
    cwd: installDir, encoding: 'utf8', env, timeout: 20000,
  })
  assert.equal(show.status, 0, show.stderr + show.stdout)
  assert.match(show.stdout, /qwen2\.5:7b/)
})

test('validate reports missing deployment and placeholder api key', () => {
  const dir = tmpDir()
  const missing = run(['config', 'validate', dir])
  assert.notEqual(missing.status, 0)

  const r = run(['init', '--yes', '--dir', dir, '--provider', 'deepseek', '--adapter', 'stdin'])
  assert.equal(r.status, 0, r.stderr + r.stdout)
  assert.match(r.stdout, /your-api-key/)
  const validate = run(['config', 'validate', dir])
  assert.equal(validate.status, 0)
  assert.match(validate.stderr + validate.stdout, /your-api-key/)
})

test('start command plan and single binary path helpers', async () => {
  // 统一布局与旧 bot 布局：直接运行 bin/wzai，无参数、不注入 WZAI_INSTANCE_DIR
  assert.deepEqual(startArgsForLayout(LAYOUT.UNIFIED), [])
  assert.deepEqual(startArgsForLayout(LAYOUT.LEGACY_BOT), [])
  // 旧 core 布局：bin/wzai core run，且注入 WZAI_INSTANCE_DIR=部署目录
  assert.deepEqual(startArgsForLayout(LAYOUT.LEGACY_CORE), ['core', 'run'])

  const unifiedEnv = startEnvForLayout(LAYOUT.UNIFIED, '/deploy', '/res', '')
  assert.equal(unifiedEnv.WZAI_RESOURCE_DIR, '/res')
  assert.equal(unifiedEnv.WZAI_INSTANCE_DIR, undefined)
  const botEnv = startEnvForLayout(LAYOUT.LEGACY_BOT, '/deploy', '/res', '')
  assert.equal(botEnv.WZAI_RESOURCE_DIR, '/res')
  assert.equal(botEnv.WZAI_INSTANCE_DIR, undefined)
  const coreEnv = startEnvForLayout(LAYOUT.LEGACY_CORE, '/deploy', '/res', '')
  assert.equal(coreEnv.WZAI_RESOURCE_DIR, '/res')
  assert.equal(coreEnv.WZAI_INSTANCE_DIR, '/deploy')

  // 已存在的预编译 bin/wzai 会被直接复用，不会去找 wzai-bot / maibot
  const root = tmpDir()
  fs.mkdirSync(path.join(root, 'bin'), { recursive: true })
  const binPath = path.join(root, 'bin', process.platform === 'win32' ? 'wzai.exe' : 'wzai')
  fs.writeFileSync(binPath, '')
  const found = await ensureBinary(root, { moduleDir: 'wzai', pkg: './cmd/wzai', baseName: 'wzai' })
  assert.equal(path.resolve(found), path.resolve(binPath))
  const built = await buildBinaries(root, {}, { quiet: true })
  assert.equal(built.length, 1)
  assert.equal(path.resolve(built[0]), path.resolve(binPath))
  assert.equal(fs.existsSync(path.join(root, 'bin', process.platform === 'win32' ? 'wzai-bot.exe' : 'wzai-bot')), false)
})
