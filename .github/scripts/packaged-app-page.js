// Runs in the page of the packaged application (see start-packaged-app.mjs) and
// reports what the page shows. REPORT_URL is replaced before the start.
const SETTLE_DELAY_MS = 12_000
const CANVAS_WAIT_TIMEOUT_MS = 20_000
const CANVAS_POLL_INTERVAL_MS = 250

;(() => {
  if (window.top !== window || window.startCheck) return
  window.startCheck = true
  const errors = []
  window.addEventListener(
    'error',
    (event) => errors.push(event.message || String(event.target?.src)),
    true
  )
  window.addEventListener('unhandledrejection', (event) => errors.push(String(event.reason)))
  const print = console.error.bind(console)
  console.error = (...args) => {
    errors.push(args.map(String).join(' '))
    print(...args)
  }
  const call = async (command) => {
    try {
      return { ok: true, value: await window.__GOURI_INTERNALS__.invoke(command, {}) }
    } catch (error) {
      return { ok: false, error: String(error?.message ?? error) }
    }
  }
  const visible = (element) => element.getClientRects().length > 0
  const visibleCanvases = () => [...document.querySelectorAll('canvas')].filter(visible)
  const waitForCanvas = () =>
    new Promise((resolve) => {
      if (visibleCanvases().some(({ width, height }) => width > 0 && height > 0)) {
        resolve()
        return
      }
      const newDesignButton = document.querySelector('[data-test-id="home-new-design"]')
      if (newDesignButton instanceof HTMLElement) newDesignButton.click()
      const deadline = Date.now() + CANVAS_WAIT_TIMEOUT_MS
      const timer = setInterval(() => {
        if (
          visibleCanvases().some(({ width, height }) => width > 0 && height > 0) ||
          Date.now() >= deadline
        ) {
          clearInterval(timer)
          resolve()
        }
      }, CANVAS_POLL_INTERVAL_MS)
    })
  window.addEventListener('load', () => {
    setTimeout(async () => {
      const version = await call('plugin:app|version')
      const fonts = await call('font_files')
      const opened = await call('take_pending_open')
      await waitForCanvas()
      const pictures = [...document.querySelectorAll('img')].filter(visible)
      const canvas = visibleCanvases()
      const report = {
        title: document.title,
        children: document.getElementById('app')?.children.length ?? 0,
        text: document.body.innerText.trim().slice(0, 600),
        buttons: [...document.querySelectorAll('button')].filter(visible).length,
        canvas: canvas.map(({ width, height }) => ({ width, height })),
        brokenPictures: pictures.filter(
          (picture) => !(picture.complete && picture.naturalWidth > 0)
        ).length,
        errors,
        version,
        fonts: { ...fonts, value: fonts.value?.length ?? 0 },
        opened
      }
      await fetch('REPORT_URL', { method: 'POST', mode: 'no-cors', body: JSON.stringify(report) })
    }, SETTLE_DELAY_MS)
  })
})()
