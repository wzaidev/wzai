import fs from 'node:fs'
import path from 'node:path'
import { fileURLToPath } from 'node:url'

const cliRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..')
const repoRoot = path.resolve(cliRoot, '..')

function copyDir(src, dst) {
  if (!fs.existsSync(src)) throw new Error(`prepack: missing source directory ${src}`)
  fs.rmSync(dst, { recursive: true, force: true })
  fs.cpSync(src, dst, { recursive: true })
}

function copyFile(src, dst) {
  if (!fs.existsSync(src)) throw new Error(`prepack: missing source file ${src}`)
  fs.copyFileSync(src, dst)
}

// npm 包必须自带模板与运行资源，安装后即可在任意目录执行 wzai init。
copyDir(path.join(repoRoot, 'templates'), path.join(cliRoot, 'templates'))

const resources = path.join(cliRoot, 'resources')
fs.rmSync(resources, { recursive: true, force: true })
copyDir(path.join(repoRoot, 'wzai', 'prompts'), path.join(resources, 'prompts'))
copyDir(path.join(repoRoot, 'wzai', 'locales'), path.join(resources, 'locales'))

copyFile(path.join(repoRoot, 'LICENSE'), path.join(cliRoot, 'LICENSE'))

console.log('prepack: staged templates, resources and LICENSE into cli/')
