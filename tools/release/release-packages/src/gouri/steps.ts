import { createHash } from 'node:crypto'

export interface CommandSpec {
  readonly command: string
  readonly args: readonly string[]
  readonly cwd?: string
}

export const LINUX_WEBVIEW_PACKAGES = [
  'libgtk-3-0',
  'libwebkit2gtk-4.1-0',
  'xvfb',
  'xauth',
  'dbus-x11',
  'openbox'
] as const

export function linuxDepsCommands(): CommandSpec[] {
  return [
    { command: 'sudo', args: ['apt-get', 'update', '-qq'] },
    { command: 'sudo', args: ['apt-get', 'install', '-y', '-qq', ...LINUX_WEBVIEW_PACKAGES] }
  ]
}

export function linuxStartCommand(reportPath: string): CommandSpec {
  return {
    command: 'dbus-run-session',
    args: [
      '--',
      'xvfb-run',
      '-a',
      '-s',
      '-screen 0 1440x900x24',
      'bash',
      '-c',
      'openbox & exec node .github/scripts/start-packaged-app.mjs "$1"',
      '--',
      reportPath
    ]
  }
}

export function packCommand(
  runnerOS: string,
  distEntries: readonly string[],
  distDir = 'dist-packaged',
  packedDir = 'packed'
): CommandSpec {
  switch (runnerOS) {
    case 'macOS': {
      const appBundle = distEntries.find((entry) => entry.endsWith('.app'))
      if (!appBundle) {
        throw new Error(`No .app bundle found in ${distDir}`)
      }
      return {
        command: 'ditto',
        args: [
          '-c',
          '-k',
          '--keepParent',
          `${distDir}/${appBundle}`,
          `${packedDir}/OpenPencil-macos-arm64.zip`
        ]
      }
    }
    case 'Linux': {
      return {
        command: 'tar',
        args: ['-C', distDir, '-czf', `${packedDir}/OpenPencil-linux-x64.tar.gz`, '.']
      }
    }
    case 'Windows': {
      if (distEntries.length === 0) {
        throw new Error(`No packaged files found in ${distDir}`)
      }
      return {
        command: '7z',
        args: [
          'a',
          `./${packedDir}/OpenPencil-windows-x64.zip`,
          ...distEntries.map((entry) => `./${distDir}/${entry}`)
        ]
      }
    }
    default: {
      throw new Error(`Unsupported RUNNER_OS: ${runnerOS}`)
    }
  }
}

export interface FileDigest {
  readonly name: string
  readonly sha256: string
}

export function sha256Hex(content: Uint8Array): string {
  return createHash('sha256').update(content).digest('hex')
}

export function formatChecksums(digests: readonly FileDigest[]): string {
  return digests.map(({ name, sha256 }) => `${sha256}  ${name}\n`).join('')
}

export function releaseCommand(options: {
  readonly tag: string
  readonly repository: string
  readonly sha: string
  readonly notesFile: string
  readonly files: readonly string[]
  readonly packedDir?: string
}): CommandSpec {
  return {
    command: 'gh',
    cwd: options.packedDir ?? 'packed',
    args: [
      'release',
      'create',
      options.tag,
      '--repo',
      options.repository,
      '--target',
      options.sha,
      '--title',
      options.tag,
      '--notes-file',
      options.notesFile,
      ...options.files.map((name) => `./${name}`)
    ]
  }
}
