import fs from 'node:fs'
import path from 'node:path'
import os from 'node:os'
import { fileURLToPath } from 'node:url'

export function fileExists(p) {
  try {
    return fs.statSync(p).isFile()
  } catch {
    return false
  }
}

export function dirExists(p) {
  try {
    return fs.statSync(p).isDirectory()
  } catch {
    return false
  }
}

export function ensureDir(p) {
  fs.mkdirSync(p, { recursive: true })
}

export function readText(p) {
  return fs.readFileSync(p, 'utf8')
}

export function writeText(p, text) {
  ensureDir(path.dirname(p))
  const tmp = `${p}.${process.pid}.tmp`
  fs.writeFileSync(tmp, text, 'utf8')
  fs.renameSync(tmp, p)
}

export function copyFile(src, dst) {
  ensureDir(path.dirname(dst))
  fs.copyFileSync(src, dst)
}

export function copyTree(src, dst, filter = () => true) {
  if (!dirExists(src)) return
  ensureDir(dst)
  for (const entry of fs.readdirSync(src, { withFileTypes: true })) {
    const from = path.join(src, entry.name)
    const to = path.join(dst, entry.name)
    if (!filter(from, entry)) continue
    if (entry.isDirectory()) copyTree(from, to, filter)
    else if (entry.isFile()) copyFile(from, to)
  }
}

/** Parse simple CLI flags. Supports --key=value, --key value, -abc booleans. */
export function parseArgs(argv) {
  const flags = {}
  const positionals = []
  const booleanFlags = new Set([
    'yes', 'y', 'force', 'f', 'rebuild', 'help', 'h', 'version', 'v', 'no-webui',
    'skip-doctor', 'frontend', 'all', 'json', 'quiet', 'no-color',
  ])
  for (let i = 0; i < argv.length; i++) {
    const arg = argv[i]
    if (!arg.startsWith('-') || arg === '-') {
      positionals.push(arg)
      continue
    }
    if (arg.startsWith('--')) {
      const eq = arg.indexOf('=')
      const rawKey = eq >= 0 ? arg.slice(2, eq) : arg.slice(2)
      if (eq >= 0) {
        flags[rawKey] = arg.slice(eq + 1)
      } else if (booleanFlags.has(rawKey) || rawKey.startsWith('no-')) {
        flags[rawKey] = true
      } else {
        const next = argv[i + 1]
        if (next !== undefined && !next.startsWith('-')) {
          flags[rawKey] = next
          i++
        } else {
          flags[rawKey] = true
        }
      }
    } else {
      const body = arg.slice(1)
      if (body === 'y') flags.yes = true
      else if (body === 'f') flags.force = true
      else if (body === 'h') flags.help = true
      else if (body === 'v') flags.version = true
      else flags[body] = true
    }
  }
  return { flags, positionals }
}

export function flag(flags, name) {
  return flags[name]
}

export function hasFlag(flags, ...names) {
  return names.some((n) => flags[n] === true || flags[n] === 'true' || flags[n] === '1')
}

export function tomlString(value) {
  return JSON.stringify(String(value ?? ''))
}

export function yamlString(value) {
  return JSON.stringify(String(value ?? ''))
}

export function tomlEscape(value) {
  return String(value ?? '').replaceAll('\\', '\\\\').replaceAll('"', '\\"').replaceAll('\n', '\\n')
}

export function isWindows() {
  return process.platform === 'win32'
}

export function exeName(base) {
  return isWindows() ? `${base}.exe` : base
}

export function homeDir() {
  return process.env.HOME || process.env.USERPROFILE || os.homedir()
}

function looksLikeProjectRoot(dir) {
  return (
    (dirExists(path.join(dir, 'templates')) && dirExists(path.join(dir, 'templates', 'wzai'))) &&
    (fileExists(path.join(dir, 'wzai', 'go.mod')) ||
      fileExists(path.join(dir, 'wzai', 'go.mod')) ||
      dirExists(path.join(dir, 'resources')) ||
      dirExists(path.join(dir, 'bin')))
  )
}

/** Locate repository / release bundle root. */
export function resolveProjectRoot(start = process.cwd()) {
  const envRoot = process.env.WZAI_REPO_ROOT
  if (envRoot && looksLikeProjectRoot(path.resolve(envRoot))) return path.resolve(envRoot)

  const candidates = [start]
  const here = path.dirname(fileURLToPath(import.meta.url))
  candidates.push(here)
  for (const candidate of candidates) {
    let current = path.resolve(candidate)
    for (let depth = 0; depth < 12; depth++) {
      if (looksLikeProjectRoot(current)) return current
      const parent = path.dirname(current)
      if (parent === current) break
      current = parent
    }
  }
  // Release bundle fallback: cwd with templates + bin/resources.
  for (const candidate of [start, here]) {
    let current = path.resolve(candidate)
    for (let depth = 0; depth < 12; depth++) {
      if (dirExists(path.join(current, 'templates')) && (dirExists(path.join(current, 'bin')) || dirExists(path.join(current, 'resources')))) {
        return current
      }
      const parent = path.dirname(current)
      if (parent === current) break
      current = parent
    }
  }
  return null
}

/** Resolve deployment data directory from explicit argument or cwd defaults. */
export function resolveDeployDir(explicit, root) {
  if (explicit) return path.resolve(process.cwd(), explicit)
  if (process.env.WZAI_DEPLOY_DIR) return path.resolve(process.env.WZAI_DEPLOY_DIR)
  const cwd = process.cwd()
  if (fileExists(path.join(cwd, 'wzai.yaml')) || fileExists(path.join(cwd, 'config', 'bot_config.toml'))) {
    return cwd
  }
  const nested = path.join(cwd, '.wzai')
  if (fileExists(path.join(nested, 'wzai.yaml')) || fileExists(path.join(nested, 'config', 'bot_config.toml'))) {
    return nested
  }
  // When running from repo root, default to <root>/.wzai
  if (root && path.resolve(cwd) === path.resolve(root)) return path.join(root, '.wzai')
  return path.join(cwd, '.wzai')
}

export function templatePath(root, ...parts) {
  return path.join(root, 'templates', ...parts)
}

export function resourceDir(root, mode) {
  const bundleResources = path.join(root, 'resources')
  if (dirExists(path.join(bundleResources, 'prompts')) && dirExists(path.join(bundleResources, 'locales'))) {
    return bundleResources
  }
  if (mode === 'core') {
    if (dirExists(path.join(root, 'prompts')) && dirExists(path.join(root, 'locales'))) return root
  }
  if (dirExists(path.join(root, 'wzai', 'prompts')) && dirExists(path.join(root, 'wzai', 'locales'))) {
    return path.join(root, 'wzai')
  }
  return ''
}

export function childEnv(extra = {}) {
  return { ...process.env, ...extra }
}

export function maskSecret(value) {
  const s = String(value ?? '')
  if (!s) return ''
  if (s.length <= 6) return '*'.repeat(s.length)
  return `${s.slice(0, 3)}${'*'.repeat(Math.min(8, s.length - 5))}${s.slice(-2)}`
}
