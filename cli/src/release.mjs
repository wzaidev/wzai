import fs from 'node:fs'
import path from 'node:path'
import os from 'node:os'
import { spawnSync } from 'node:child_process'
import { CLI_VERSION } from './constants.mjs'
import { ensureDir, exeName, fileExists, homeDir } from './util.mjs'

export const RELEASE_REPO = 'wzaidev/wzai'

function platformName() {
  if (process.platform === 'win32') return 'windows'
  if (process.platform === 'darwin') return 'darwin'
  if (process.platform === 'linux') return 'linux'
  return process.platform
}

function archName() {
  if (process.arch === 'x64') return 'amd64'
  if (process.arch === 'arm64') return 'arm64'
  return process.arch
}

export function releaseTag() {
  return `v${CLI_VERSION}`
}

/** Cached download directory for the prebuilt runtime of this CLI version. */
export function runtimeCacheRoot() {
  return path.join(homeDir(), '.wzai', 'runtime', releaseTag(), `${platformName()}-${archName()}`)
}

export function runtimeBinaryPath(baseName) {
  return path.join(runtimeCacheRoot(), 'bin', exeName(baseName))
}

function findExtractedRoot(dir) {
  const entries = fs.readdirSync(dir, { withFileTypes: true }).filter((e) => e.isDirectory())
  for (const entry of entries) {
    const candidate = path.join(dir, entry.name)
    if (fileExists(path.join(candidate, 'bin', exeName('wzai-bot'))) || fileExists(path.join(candidate, 'bin', exeName('maisaka')))) {
      return candidate
    }
  }
  return dir
}

function extractArchive(archive, extractDir, format) {
  if (format === 'zip') {
    let res = spawnSync('tar', ['-xf', archive, '-C', extractDir], { encoding: 'utf8' })
    if (res.status !== 0) res = spawnSync('unzip', ['-q', archive, '-d', extractDir], { encoding: 'utf8' })
    return res
  }
  return spawnSync('tar', ['-xzf', archive, '-C', extractDir], { encoding: 'utf8' })
}

/**
 * Download the matching GitHub Release bundle into ~/.wzai/runtime when the
 * CLI was installed from npm (no Go source, no bundled binaries).
 */
export async function ensureReleaseRuntime({ quiet = false } = {}) {
  const root = runtimeCacheRoot()
  const needBot = fileExists(runtimeBinaryPath('wzai-bot'))
  const needCore = fileExists(runtimeBinaryPath('maisaka'))
  if (needBot && needCore) return root

  const platform = platformName()
  const arch = archName()
  if (!['windows', 'linux', 'darwin'].includes(platform) || !['amd64', 'arm64'].includes(arch)) {
    throw new Error(`当前平台 ${process.platform}/${process.arch} 没有预编译发布包，请从源码仓库构建（需要 Go 1.26+）。`)
  }
  const tag = releaseTag()
  const name = `wzai-${tag}-${platform}-${arch}`
  const format = platform === 'windows' ? 'zip' : 'tar.gz'
  const url = `https://github.com/${RELEASE_REPO}/releases/download/${tag}/${name}.${format}`
  if (typeof fetch !== 'function') {
    throw new Error('当前 Node.js 不支持内置 fetch（需要 Node.js 18+），无法自动下载运行时。')
  }
  if (!quiet) console.log(`📥 首次运行：下载预编译运行时 ${url}`)
  const res = await fetch(url, {
    redirect: 'follow',
    headers: { 'User-Agent': `wzai-cli/${CLI_VERSION}` },
  })
  if (!res.ok) {
    throw new Error(
      `下载预编译运行时失败（HTTP ${res.status}）：${url}\n` +
      `请检查网络，或从 https://github.com/${RELEASE_REPO}/releases 手动下载发布包解压后运行。`,
    )
  }
  const tmpBase = fs.mkdtempSync(path.join(os.tmpdir(), 'wzai-runtime-'))
  try {
    const archive = path.join(tmpBase, `${name}.${format}`)
    fs.writeFileSync(archive, Buffer.from(await res.arrayBuffer()))
    const extractDir = path.join(tmpBase, 'extract')
    ensureDir(extractDir)
    const extracted = extractArchive(archive, extractDir, format)
    if (extracted.error || extracted.status !== 0) {
      throw new Error(`解压发布包失败：${extracted.error?.message || extracted.stderr || '未知错误'}`)
    }
    const source = findExtractedRoot(extractDir)
    if (!fileExists(path.join(source, 'bin', exeName('wzai-bot'))) && !fileExists(path.join(source, 'bin', exeName('maisaka')))) {
      throw new Error('发布包内未找到 bin/wzai-bot 或 bin/maisaka 可执行文件。')
    }
    fs.rmSync(root, { recursive: true, force: true })
    ensureDir(path.dirname(root))
    fs.cpSync(source, root, { recursive: true })
    return root
  } finally {
    fs.rmSync(tmpBase, { recursive: true, force: true })
  }
}
