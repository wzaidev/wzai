import { parseArgs, hasFlag } from './util.mjs'
import {
  printHelp, printVersion, runBuild, runConfig, runDocs, runDoctor, runInit, runStart,
} from './commands.mjs'

export async function runCli(argv = process.argv.slice(2)) {
  const parsed = parseArgs(argv)
  const { flags, positionals } = parsed
  if (hasFlag(flags, 'version', 'v') && positionals.length === 0) {
    printVersion()
    return 0
  }
  if (hasFlag(flags, 'help', 'h') && positionals.length === 0) {
    printHelp()
    return 0
  }
  const command = positionals[0] || ''
  const rest = positionals.slice(1)
  const subParsed = { flags, positionals: rest }
  switch (command) {
    case '':
      printHelp()
      return 0
    case 'init':
    case 'onboard':
      return await runInit(subParsed)
    case 'start':
    case 'run':
      return await runStart(subParsed)
    case 'doctor':
    case 'check':
      return await runDoctor(subParsed)
    case 'config':
      return await runConfig(subParsed)
    case 'build':
      return await runBuild(subParsed)
    case 'docs':
      return await runDocs(subParsed)
    case 'version':
      printVersion()
      return 0
    case 'help':
      printHelp()
      return 0
    default:
      console.error(`未知命令：${command}\n`)
      printHelp()
      return 2
  }
}
