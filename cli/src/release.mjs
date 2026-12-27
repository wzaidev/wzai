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
    if (fileExists(path.join(candidate, 'bin', exeName('wzai')))) {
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

function fileHasContent(p) {
  try {
    return fs.statSync(p).size > 0
  } catch {
    return false
  }
}

function downloadWithFetch(url, archive) {
  if (typeof fetch !== 'function') return Promise.resolve(false)
  return new Promise((resolve) => {
    const controller = new AbortController()
    const timer = setTimeout(() => controller.abort(), 20000)
    fetch(url, {
      redirect: 'follow',
      signal: controller.signal,
      headers: { 'User-Agent': `wzai-cli/${CLI_VERSION}` },
    })
      .then(async (res) => {
        if (!res.ok) throw new Error(`HTTP ${res.status}`)
        fs.writeFileSync(archive, Buffer.from(await res.arrayBuffer()))
        resolve(fileHasContent(archive))
      })
      .catch(() => resolve(false))
      .finally(() => clearTimeout(timer))
  })
}

function downloadWithCommand(command, args, options = {}) {
  try {
    const res = spawnSync(command, args, { encoding: 'utf8', timeout: 600000, ...options })
    return res.status === 0
  } catch {
    return false
  }
}

async function downloadArchive(url, archive, tag, assetName) {
  if (process.platform === 'win32') {
    // Windows 上 Node/curl 不读取系统 IE/WinINET 代理，而 PowerShell Invoke-WebRequest 会读取；
    // 优先走 PowerShell，避免直连 GitHub 超时拖慢首次启动。
    const script = "$ProgressPreference='SilentlyContinue'; Invoke-WebRequest -UseBasicParsing -Uri $env:WZAI_DL_URL -OutFile $env:WZAI_DL_DEST"
    const ps = downloadWithCommand('powershell.exe', ['-NoProfile', '-ExecutionPolicy', 'Bypass', '-Command', script], {
      env: { ...process.env, WZAI_DL_URL: url, WZAI_DL_DEST: archive },
    })
    if (ps && fileHasContent(archive)) return
  }

  if (await downloadWithFetch(url, archive)) return

  const curl = process.platform === 'win32' ? 'curl.exe' : 'curl'
  if (downloadWithCommand(curl, ['-fL', '--retry', '2', '--connect-timeout', '20', '--max-time', '600', '-o', archive, url]) && fileHasContent(archive)) {
    return
  }

  const gh = downloadWithCommand('gh', ['release', 'download', tag, '-R', RELEASE_REPO, '-p', assetName, '-D', path.dirname(archive), '--clobber'])
  if (gh && fileHasContent(archive)) return

  throw new Error(
    `下载预编译运行时失败：${url}\n` +
    `请检查网络或代理（Node fetch / curl 可能需要 HTTPS_PROXY；Windows 已尝试系统代理），` +
    `也可设置 WZAI_RUNTIME_URL 指向镜像地址，或从 https://github.com/${RELEASE_REPO}/releases 手动下载发布包。`,
  )
}

/**
 * Download the matching GitHub Release bundle into ~/.wzai/runtime when the
 * CLI was installed from npm (no Go source, no bundled binaries).
 */
export async function ensureReleaseRuntime({ quiet = false } = {}) {
  const root = runtimeCacheRoot()
  if (fileExists(runtimeBinaryPath('wzai'))) return root

  const platform = platformName()
  const arch = archName()
  if (!['windows', 'linux', 'darwin'].includes(platform) || !['amd64', 'arm64'].includes(arch)) {
    throw new Error(`当前平台 ${process.platform}/${process.arch} 没有预编译发布包，请从源码仓库构建（需要 Go 1.26+）。`)
  }
  const tag = releaseTag()
  const name = `wzai-${tag}-${platform}-${arch}`
  const format = platform === 'windows' ? 'zip' : 'tar.gz'
  const assetName = `${name}.${format}`
  const url = process.env.WZAI_RUNTIME_URL || `https://github.com/${RELEASE_REPO}/releases/download/${tag}/${assetName}`
  if (!quiet) console.log(`📥 首次运行：下载预编译运行时 ${url}`)
  const tmpBase = fs.mkdtempSync(path.join(os.tmpdir(), 'wzai-runtime-'))
  try {
    const archive = path.join(tmpBase, assetName)
    await downloadArchive(url, archive, tag, assetName)
    const extractDir = path.join(tmpBase, 'extract')
    ensureDir(extractDir)
    const extracted = extractArchive(archive, extractDir, format)
    if (extracted.error || extracted.status !== 0) {
      throw new Error(`解压发布包失败：${extracted.error?.message || extracted.stderr || '未知错误'}`)
    }
    const source = findExtractedRoot(extractDir)
    if (!fileExists(path.join(source, 'bin', exeName('wzai')))) {
      throw new Error('发布包内未找到 bin/wzai 可执行文件。')
    }
    fs.rmSync(root, { recursive: true, force: true })
    ensureDir(path.dirname(root))
    fs.cpSync(source, root, { recursive: true })
    return root
  } finally {
    fs.rmSync(tmpBase, { recursive: true, force: true })
  }
}
