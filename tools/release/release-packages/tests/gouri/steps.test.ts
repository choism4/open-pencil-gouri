import { describe, expect, test } from 'bun:test'

import {
  formatChecksums,
  linuxDepsCommands,
  linuxStartCommand,
  packCommand,
  releaseCommand,
  sha256Hex
} from '#release/gouri/steps'

describe('gouri packaged app workflow steps', () => {
  test('installs Linux display and WebKit packages', () => {
    const steps = linuxDepsCommands()
    expect(steps).toHaveLength(2)
    expect(steps[0]).toEqual({ command: 'sudo', args: ['apt-get', 'update', '-qq'] })
    expect(steps[1]?.args).toContain('libwebkit2gtk-4.1-0')
  })

  test('starts the Linux packaged app inside dbus-run-session and xvfb-run', () => {
    const spec = linuxStartCommand('build-report.json')
    expect(spec.command).toBe('dbus-run-session')
    expect(spec.args.at(-1)).toBe('build-report.json')
  })

  test('packs each platform archive', () => {
    expect(packCommand('macOS', ['OpenPencil.app'])).toEqual({
      command: 'ditto',
      args: [
        '-c',
        '-k',
        '--keepParent',
        'dist-packaged/OpenPencil.app',
        'packed/OpenPencil-macos-arm64.zip'
      ]
    })
    expect(packCommand('Linux', ['OpenPencil'])).toEqual({
      command: 'tar',
      args: ['-C', 'dist-packaged', '-czf', 'packed/OpenPencil-linux-x64.tar.gz', '.']
    })
    expect(packCommand('Windows', ['OpenPencil.exe', 'dist'])).toEqual({
      command: '7z',
      args: [
        'a',
        './packed/OpenPencil-windows-x64.zip',
        './dist-packaged/OpenPencil.exe',
        './dist-packaged/dist'
      ]
    })
    expect(() => packCommand('macOS', [])).toThrow('No .app bundle')
    expect(() => packCommand('Windows', [])).toThrow('No packaged files')
    expect(() => packCommand('FreeBSD', ['OpenPencil'])).toThrow('Unsupported RUNNER_OS')
  })

  test('formats SHA-256 checksums and release command', () => {
    const digest = sha256Hex(new TextEncoder().encode('open-pencil'))
    expect(formatChecksums([{ name: 'app.zip', sha256: digest }])).toBe(`${digest}  app.zip\n`)
    expect(
      releaseCommand({
        tag: 'v0.5.0',
        repository: 'choism4/open-pencil-gouri',
        sha: 'abc123',
        notesFile: '../.github/packaged-app-release.md',
        files: ['app.zip', 'SHA256SUMS.txt']
      })
    ).toEqual({
      command: 'gh',
      cwd: 'packed',
      args: [
        'release',
        'create',
        'v0.5.0',
        '--repo',
        'choism4/open-pencil-gouri',
        '--target',
        'abc123',
        '--title',
        'v0.5.0',
        '--notes-file',
        '../.github/packaged-app-release.md',
        './app.zip',
        './SHA256SUMS.txt'
      ]
    })
  })
})
