import test from 'node:test'
import assert from 'node:assert/strict'
import fs from 'node:fs'
import os from 'node:os'
import path from 'node:path'
import { spawnSync } from 'node:child_process'
import { fileURLToPath } from 'node:url'

const cliRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..')
const repoRoot = path.resolve(cliRoot, '..')
const cli = path.join(cliRoot, 'bin', 'wzai.mjs')

function tmpDir() {
  return fs.mkdtempSync(path.join(os.tmpdir(), 'wzai-next-cli-test-'))
}

function run(args, opts = {}) {
  return spawnSync(process.execPath, [cli, ...args], {
    cwd: repoRoot,
    encoding: 'utf8',
    env: { ...process.env, WZAI_REPO_ROOT: repoRoot, ...(opts.env || {}) },
    timeout: 20000,
  })
}

test('init --yes generates a runnable bot deployment (stdin + ollama)', () => {
  const dir = tmpDir()
  const r = run([
    'init', '--yes', '--dir', dir,
    '--mode', 'bot', '--provider', 'ollama', '--model', 'qwen2.5:7b',
    '--adapter', 'stdin', '--nickname', '测试助手',
    '--bot-port', '18080', '--human-port', '18010',
  ])
  assert.equal(r.status, 0, r.stderr + r.stdout)
  assert.match(r.stdout, /初始化完成/)

  const yaml = fs.readFileSync(path.join(dir, 'wzai.yaml'), 'utf8')
  assert.match(yaml, /owners:\n\s+- "stdin"/)
  assert.match(yaml, /stdin: \{\}/)
  assert.match(yaml, /operators:\n\s+- "stdin:stdin"/)
  assert.match(yaml, /addr: "127\.0\.0\.1:18080"/)

  const model = fs.readFileSync(path.join(dir, 'human', 'config', 'model_config.toml'), 'utf8')
  assert.match(model, /auth_type = "none"/)
  assert.match(model, /model_identifier = "qwen2\.5:7b"/)
  assert.doesNotMatch(model, /your-api-key/)
  const bot = fs.readFileSync(path.join(dir, 'human', 'config', 'bot_config.toml'), 'utf8')
  assert.match(bot, /nickname = "测试助手"/)
  assert.match(bot, /port = 18010/)
  assert.match(bot, /host = "127\.0\.0\.1"/)

  const meta = JSON.parse(fs.readFileSync(path.join(dir, '.wzai-meta.json'), 'utf8'))
  assert.equal(meta.mode, 'bot')
  assert.equal(meta.provider, 'ollama')
  assert.equal(meta.adapter, 'stdin')
  assert.equal(meta.botPort, 18080)

  // config show 必须脱敏 API Key（none 模式下显示为空）
  const show = run(['config', 'show', dir])
  assert.equal(show.status, 0, show.stderr)
  assert.match(show.stdout, /运行模式: bot/)
  assert.match(show.stdout, /qwen2\.5:7b/)

  const validate = run(['config', 'validate', dir])
  assert.equal(validate.status, 0, validate.stderr + validate.stdout)
  assert.match(validate.stdout, /配置校验通过/)

  const doctor = run(['doctor', dir])
  assert.equal(doctor.status, 0, doctor.stderr + doctor.stdout)
  assert.match(doctor.stdout, /一切就绪/)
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
  const model = fs.readFileSync(path.join(dir, 'human', 'config', 'model_config.toml'), 'utf8')
  assert.match(model, new RegExp(secret))
  assert.match(model, /auth_type = "bearer"/)
  const yaml = fs.readFileSync(path.join(dir, 'wzai.yaml'), 'utf8')
  assert.match(yaml, /protocol: "ws"/)
  assert.match(yaml, /port: 13001/)
  assert.match(yaml, /owners:\n\s+- "987654321"/)
  assert.match(yaml, /onebotv11:987654321/)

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
})

test('init --yes --mode core creates maisaka core config only', () => {
  const dir = tmpDir()
  const r = run([
    'init', '--yes', '--dir', dir, '--mode', 'core', '--provider', 'openai',
    '--api-key', 'sk-openai-demo-key', '--model', 'gpt-4o-mini',
  ])
  assert.equal(r.status, 0, r.stderr + r.stdout)
  assert.equal(fs.existsSync(path.join(dir, 'wzai.yaml')), false)
  assert.equal(fs.existsSync(path.join(dir, 'config', 'bot_config.toml')), true)
  const model = fs.readFileSync(path.join(dir, 'config', 'model_config.toml'), 'utf8')
  assert.match(model, /https:\/\/api\.openai\.com\/v1/)
  assert.match(model, /gpt-4o-mini/)
  const validate = run(['config', 'validate', dir])
  assert.equal(validate.status, 0, validate.stderr + validate.stdout)
})

test('help/version and unknown command behavior', () => {
  const help = run(['help'])
  assert.equal(help.status, 0)
  assert.match(help.stdout, /开箱即用 CLI/)
  assert.match(help.stdout, /wzai init/)
  assert.match(help.stdout, /wzai start/)
  const version = run(['--version'])
  assert.equal(version.status, 0)
  assert.match(version.stdout, /wzai-next CLI v/)
  const unknown = run(['no-such-command'])
  assert.equal(unknown.status, 2)
  assert.match(unknown.stderr + unknown.stdout, /未知命令/)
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
