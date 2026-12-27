#!/usr/bin/env node
import { runCli } from '../src/cli.mjs'

try {
  const code = await runCli(process.argv.slice(2))
  process.exitCode = code ?? 0
} catch (error) {
  console.error(`\n❌ ${error?.message || error}`)
  if (process.env.WZAI_DEBUG && error?.stack) console.error(error.stack)
  process.exitCode = 1
}
