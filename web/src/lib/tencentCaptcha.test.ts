import assert from "node:assert/strict"
import test from "node:test"

type CaptchaModule = typeof import("./tencentCaptcha.ts")

class ScriptFixture extends EventTarget {
  src = ""
  async = false
  onload: (() => void) | null = null
  onerror: (() => void) | null = null
  removed = false
  emit(kind: "load" | "error") {
    this.dispatchEvent(new Event(kind))
    if (kind === "load") this.onload?.()
    else this.onerror?.()
  }
  remove() { this.removed = true }
}

async function tick() {
  for (let i = 0; i < 12; i += 1) await Promise.resolve()
}

function browserFixture() {
  const previousWindow = Object.getOwnPropertyDescriptor(globalThis, "window")
  const previousDocument = Object.getOwnPropertyDescriptor(globalThis, "document")
  const scripts: ScriptFixture[] = []
  const timers = new Map<number, () => void>()
  let nextTimer = 1
  const browser: Record<string, unknown> = {
    setTimeout: (callback: () => void) => { const id = nextTimer++; timers.set(id, callback); return id },
    clearTimeout: (id: number) => { timers.delete(id) },
  }
  const documentFixture = {
    querySelector: () => scripts.find((script) => !script.removed) || null,
    createElement: () => new ScriptFixture(),
    head: { appendChild: (script: ScriptFixture) => { scripts.push(script); return script } },
  }
  Object.defineProperty(globalThis, "window", { configurable: true, value: browser })
  Object.defineProperty(globalThis, "document", { configurable: true, value: documentFixture })
  return {
    scripts,
    timers,
    success() {
      browser.TencentCaptcha = class {
        callback: (value: unknown) => void
        constructor(_appID: string, callback: (value: unknown) => void) { this.callback = callback }
        show() { this.callback({ ret: 0, ticket: "test-only-ticket", randstr: "test-only-rand", appid: "194611140" }) }
      }
      scripts.filter((script) => !script.removed).at(-1)?.emit("load")
    },
    restore() {
      if (previousWindow) Object.defineProperty(globalThis, "window", previousWindow)
      else Reflect.deleteProperty(globalThis, "window")
      if (previousDocument) Object.defineProperty(globalThis, "document", previousDocument)
      else Reflect.deleteProperty(globalThis, "document")
    },
  }
}

let moduleID = 0
async function isolatedCaptcha() {
  return await import(new URL(`./tencentCaptcha.ts?test=${moduleID++}`, import.meta.url).href) as CaptchaModule
}

for (const failure of ["error", "timeout", "missing-constructor"] as const) {
  test(`captcha SDK can retry after ${failure} without refreshing the page`, async () => {
    const browser = browserFixture()
    try {
      const captcha = await isolatedCaptcha()
      const first = captcha.runTencentCaptcha({ captchaAppId: "194611140", aidEncrypted: "test-only-aid" })
      const rejected = assert.rejects(first)
      if (failure === "error") browser.scripts[0].emit("error")
      else if (failure === "timeout") [...browser.timers.values()][0]()
      else browser.scripts[0].emit("load")
      await rejected
      const retry = captcha.runTencentCaptcha({ captchaAppId: "194611140", aidEncrypted: "test-only-aid" })
      // Attach a handler before assertions so a deliberate red test has no
      // unhandled rejection if the old loader never requests a second script.
      const retryResult = retry.catch(() => null)
      assert.equal(browser.scripts.length, 2, "retry must reload the SDK instead of waiting on a dead script")
      assert.equal(browser.scripts[0].removed, true, "failed SDK script must be removed")
      browser.success()
      assert.deepEqual(await retryResult, { ticket: "test-only-ticket", randStr: "test-only-rand", captchaAppId: 194611140 })
      assert.equal(browser.timers.size, 0)
    } finally {
      browser.restore()
    }
  })
}

test("simultaneous captcha SDK requests share a single pending download", async () => {
  const browser = browserFixture()
  try {
    const captcha = await isolatedCaptcha()
    const args = { captchaAppId: "194611140", aidEncrypted: "test-only-aid" }
    const first = captcha.runTencentCaptcha(args)
    const second = captcha.runTencentCaptcha(args)
    await tick()
    assert.equal(browser.scripts.length, 1)
    browser.success()
    assert.equal((await first).captchaAppId, 194611140)
    assert.equal((await second).captchaAppId, 194611140)
    assert.equal(browser.timers.size, 0)
  } finally {
    browser.restore()
  }
})
