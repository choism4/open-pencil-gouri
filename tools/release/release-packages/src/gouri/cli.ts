#!/usr/bin/env bun
import { spawnSync } from 'node:child_process'
import { mkdir, readdir, readFile, stat, writeFile } from 'node:fs/promises'
import { join } from 'node:path'

import {
  formatChecksums,
  linuxDepsCommands,
  linuxStartCommand,
  packCommand,
  releaseCommand,
  sha256Hex,
  type CommandSpec
} from './steps.ts'

function run(spec: CommandSpec): void {
  const result = spawnSync(spec.command, spec.args, {
    cwd: spec.cwd,
    stdio: 'inherit'
  })
  if (result.error) throw result.error
  if (result.status !== 0) {
    throw new Error(`${spec.command} exited with status ${String(result.status)}`)
  }
}

function capture(spec: CommandSpec): string {
  const result = spawnSync(spec.command, spec.args, {
    cwd: spec.cwd,
    encoding: 'utf8',
    stdio: ['ignore', 'pipe', 'inherit']
  })
  if (result.error) throw result.error
  if (result.status !== 0) {
    throw new Error(`${spec.command} exited with status ${String(result.status)}`)
  }
  return result.stdout
}

function requireEnv(name: string): string {
  const value = process.env[name]?.trim()
  if (!value) throw new Error(`Missing required environment variable: ${name}`)
  return value
}

async function packageApp(): Promise<void> {
  const version = capture({
    command: 'go',
    cwd: 'gouri-backend',
    args: ['list', '-m', '-f', '{{.Version}}', 'github.com/choism4/gouri']
  }).trim()
  if (!version) throw new Error('Could not resolve github.com/choism4/gouri version')

  run({
    command: 'go',
    args: ['install', `github.com/choism4/gouri/cmd/gouri@${version}`]
  })
  const gopath = capture({ command: 'go', args: ['env', 'GOPATH'] }).trim()
  const binary = join(gopath, 'bin', 'gouri')
  const report = capture({
    command: binary,
    args: ['build', '--dir', 'gouri-backend', '--out', 'dist-packaged', '--no-bundle', '--json']
  })
  await writeFile('build-report.json', report)
  process.stdout.write(report)
}

async function installLinuxDeps(): Promise<void> {
  for (const spec of linuxDepsCommands()) run(spec)
}

async function startLinux(): Promise<void> {
  run(linuxStartCommand('build-report.json'))
}

async function packApp(): Promise<void> {
  const runnerOS = requireEnv('RUNNER_OS')
  const entries = (await readdir('dist-packaged')).toSorted()
  await mkdir('packed', { recursive: true })
  run(packCommand(runnerOS, entries))
}

async function createRelease(): Promise<void> {
  const tag = requireEnv('TAG')
  const repository = requireEnv('GITHUB_REPOSITORY')
  const sha = requireEnv('GITHUB_SHA')
  const names = (await readdir('packed')).filter((name) => name !== 'SHA256SUMS.txt').toSorted()
  const files: string[] = []
  const digests = []
  for (const name of names) {
    const info = await stat(join('packed', name))
    if (!info.isFile()) continue
    files.push(name)
    const content = await readFile(join('packed', name))
    digests.push({ name, sha256: sha256Hex(content) })
  }
  await writeFile(join('packed', 'SHA256SUMS.txt'), formatChecksums(digests))
  run(
    releaseCommand({
      tag,
      repository,
      sha,
      notesFile: '../.github/packaged-app-release.md',
      files: [...files, 'SHA256SUMS.txt']
    })
  )
}

const commands: Record<string, () => Promise<void>> = {
  package: packageApp,
  'install-linux-deps': installLinuxDeps,
  'start-linux': startLinux,
  pack: packApp,
  release: createRelease
}

const action = process.argv[2]
const handler = action ? commands[action] : undefined
if (!handler) {
  console.error(
    `Usage: bun tools/release/release-packages/src/gouri/cli.ts <${Object.keys(commands).join('|')}>`
  )
  process.exit(1)
}
await handler()
