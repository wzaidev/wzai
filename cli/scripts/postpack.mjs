import fs from 'node:fs'
import path from 'node:path'
import { fileURLToPath } from 'node:url'

const cliRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..')

for (const target of ['templates', 'resources', 'LICENSE']) {
  fs.rmSync(path.join(cliRoot, target), { recursive: true, force: true })
}

console.log('postpack: cleaned generated npm staging files')
