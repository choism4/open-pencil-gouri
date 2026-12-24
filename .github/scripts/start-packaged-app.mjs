// Starts the packaged application, waits for the report of its page and fails
// when something in that report is wrong.
//
//   node .github/scripts/start-packaged-app.mjs <build report of "gouri build --json">
import { spawn } from 'node:child_process'
import { readFileSync } from 'node:fs'
import { createServer } from 'node:http'
import { dirname } from 'node:path'

const REPORT_TIMEOUT_MS = 120_000
const { binaryPath } = JSON.parse(readFileSync(process.argv[2], 'utf8'))

let report
let resolveReport
const reportReady = new Promise((resolve) => {
  resolveReport = resolve
})

const server = createServer((req, res) => {
  let body = ''
  req.on('data', (data) => {
    body += data
  })
  req.on('end', () => {
    if (body) {
      report = JSON.parse(body)
      resolveReport(report)
    }
    res.end()
  })
})
await new Promise((resolve) => {
  server.listen(0, '127.0.0.1', resolve)
})

const page = readFileSync(new URL('packaged-app-page.js', import.meta.url), 'utf8')
const app = spawn(binaryPath, [], {
  cwd: dirname(binaryPath),
  stdio: 'inherit',
  env: {
    ...process.env,
    OPENPENCIL_GOURI_PROBE_SCRIPT: page.replaceAll(
      'REPORT_URL',
      `http://127.0.0.1:${server.address().port}/report`
    )
  }
})

let timeout
const waitForOutcome = Promise.race([
  reportReady,
  new Promise((resolve) => {
    app.once('exit', () => {
      resolve(null)
    })
  }),
  new Promise((resolve) => {
    timeout = setTimeout(() => {
      resolve(null)
    }, REPORT_TIMEOUT_MS)
  })
])
await waitForOutcome
clearTimeout(timeout)
server.close()
app.kill()
if (!report) {
  console.error('the page sent no report')
  process.exit(1)
}

const checks = {
  'the page is shown': report.children > 0 && report.buttons > 0 && report.text.length > 0,
  'the canvas is shown': report.canvas.some(({ width, height }) => width > 0 && height > 0),
  'all pictures are loaded': report.brokenPictures === 0,
  'no error in the page': report.errors.length === 0,
  'the application tells its version': report.version.ok && Boolean(report.version.value),
  'the fonts of the computer are listed': report.fonts.ok && report.fonts.value > 0,
  'the files to open are asked for': report.opened.ok
}

const wrong = Object.entries(checks)
  .filter(([, ok]) => !ok)
  .map(([name]) => name)
process.stdout.write(`${JSON.stringify(report, null, 2)}\n`)
for (const name of Object.keys(checks)) {
  process.stdout.write(`${wrong.includes(name) ? 'WRONG' : 'ok   '} ${name}\n`)
}
process.exit(wrong.length ? 1 : 0)
