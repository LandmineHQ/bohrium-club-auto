import assert from "node:assert/strict"
import test from "node:test"
import {
  startWeChatPolling,
  WeChatLoginSession,
  WeChatRequestTimeoutError,
  type WeChatTimerScheduler,
} from "./wechatLoginSession.ts"

async function flushPromises() {
  for (let index = 0; index < 12; index += 1) await Promise.resolve()
}

function deferred<T>() {
  let resolve!: (value: T) => void
  const promise = new Promise<T>((done) => { resolve = done })
  return { promise, resolve }
}

class ManualScheduler implements WeChatTimerScheduler {
  now = 0
  private nextHandle = 0
  readonly timers = new Map<number, { due: number; callback: () => void }>()

  setTimeout = (callback: () => void, delayMs: number) => {
    const handle = this.nextHandle++
    this.timers.set(handle, { due: this.now + delayMs, callback })
    return handle
  }

  clearTimeout = (handle: unknown) => { this.timers.delete(handle as number) }

  async advance(ms: number) {
    const target = this.now + ms
    while (true) {
      const next = [...this.timers.entries()]
        .filter(([, timer]) => timer.due <= target)
        .sort((left, right) => left[1].due - right[1].due)[0]
      if (!next) break
      this.now = next[1].due
      this.timers.delete(next[0])
      next[1].callback()
      await flushPromises()
    }
    this.now = target
    await flushPromises()
  }
}

test("slow status requests finish before the next poll is scheduled", async () => {
  const clock = new ManualScheduler()
  const session = new WeChatLoginSession(clock)
  const pending = [deferred<string>(), deferred<string>()]
  let requests = 0
  startWeChatPolling({
    run: session.begin(),
    request: () => pending[requests++].promise,
    onResult: () => "continue",
    onError: (error) => { throw error },
    onWaitTimeout: () => assert.fail("unexpected wait timeout"),
    now: () => clock.now,
  })
  await clock.advance(2200)
  assert.equal(requests, 1)
  await clock.advance(8800)
  assert.equal(requests, 1, "a pending request must not overlap another poll")
  pending[0].resolve("waiting")
  await flushPromises()
  await clock.advance(2199)
  assert.equal(requests, 1)
  await clock.advance(1)
  assert.equal(requests, 2)
  session.stop()
  pending[1].resolve("waiting")
  await flushPromises()
})

test("refresh aborts the old scene and ignores its late result", async () => {
  const clock = new ManualScheduler()
  const session = new WeChatLoginSession(clock)
  const oldResponse = deferred<string>()
  const visible: string[] = []
  let oldSignal: AbortSignal | undefined
  const oldRun = session.begin()
  startWeChatPolling({
    run: oldRun,
    request: (signal) => { oldSignal = signal; return oldResponse.promise },
    onResult: (value) => { visible.push(value); return "stop" },
    onError: () => assert.fail("an obsolete request must not show errors"),
    onWaitTimeout: () => assert.fail("unexpected wait timeout"),
    now: () => clock.now,
  })
  await clock.advance(2200)
  const newRun = session.begin()
  assert.equal(oldSignal?.aborted, true)
  assert.equal(oldRun.isCurrent(), false)
  startWeChatPolling({
    run: newRun,
    request: async () => "new-binding",
    onResult: (value) => { visible.push(value); return "stop" },
    onError: (error) => { throw error },
    onWaitTimeout: () => assert.fail("unexpected wait timeout"),
    now: () => clock.now,
  })
  oldResponse.resolve("old-expired")
  await flushPromises()
  await clock.advance(2200)
  assert.deepEqual(visible, ["new-binding"])
  session.stop()
})

test("closing cancels the active request and any scheduled follow-up", async () => {
  const clock = new ManualScheduler()
  const session = new WeChatLoginSession(clock)
  const response = deferred<string>()
  let signal: AbortSignal | undefined
  startWeChatPolling({
    run: session.begin(),
    request: (value) => { signal = value; return response.promise },
    onResult: () => assert.fail("closed scene must not update the dialog"),
    onError: () => assert.fail("closing must not show an error"),
    onWaitTimeout: () => assert.fail("unexpected wait timeout"),
    now: () => clock.now,
  })
  await clock.advance(2200)
  session.stop()
  assert.equal(signal?.aborted, true)
  response.resolve("logged-in")
  await flushPromises()
  await clock.advance(30000)
  assert.equal(clock.timers.size, 0)
})

test("transient failures are visible and stop after three consecutive attempts", async () => {
  const clock = new ManualScheduler()
  const session = new WeChatLoginSession(clock)
  const failures: [number, boolean][] = []
  let requests = 0
  startWeChatPolling({
    run: session.begin(),
    request: async () => { requests += 1; throw new Error("upstream unavailable") },
    onResult: () => "continue",
    onError: (_, count, retry) => { failures.push([count, retry]) },
    onWaitTimeout: () => assert.fail("unexpected wait timeout"),
    now: () => clock.now,
  })
  await clock.advance(50000)
  assert.equal(requests, 3)
  assert.deepEqual(failures, [[1, true], [2, true], [3, false]])
  assert.equal(clock.timers.size, 0)
  session.stop()
})

test("terminal errors are not retried", async () => {
  const clock = new ManualScheduler()
  const session = new WeChatLoginSession(clock)
  const retries: boolean[] = []
  startWeChatPolling({
    run: session.begin(),
    request: async () => { throw new Error("invalid scene") },
    onResult: () => "continue",
    shouldRetry: () => false,
    onError: (_, __, retry) => { retries.push(retry) },
    onWaitTimeout: () => assert.fail("unexpected wait timeout"),
    now: () => clock.now,
  })
  await clock.advance(50000)
  assert.deepEqual(retries, [false])
  session.stop()
})

test("request timeout aborts a stalled fetch and reports a visible timeout", async () => {
  const clock = new ManualScheduler()
  const session = new WeChatLoginSession(clock)
  const response = deferred<string>()
  let signal: AbortSignal | undefined
  const request = session.begin().request((value) => { signal = value; return response.promise })
  const rejection = assert.rejects(request, WeChatRequestTimeoutError)
  await clock.advance(20000)
  await rejection
  assert.equal(signal?.aborted, true)
  assert.equal(clock.timers.size, 0)
  session.stop()
})

test("binding status stops QR polling without expiring the binding scene", async () => {
  const clock = new ManualScheduler()
  const session = new WeChatLoginSession(clock)
  const run = session.begin()
  let requests = 0
  startWeChatPolling({
    run,
    request: async () => { requests += 1; return "binding" },
    onResult: (status) => status === "binding" ? "stop" : "continue",
    onError: (error) => { throw error },
    onWaitTimeout: () => assert.fail("unexpected wait timeout"),
    now: () => clock.now,
  })
  await clock.advance(30000)
  assert.equal(requests, 1)
  assert.equal(run.isCurrent(), true, "binding requests still belong to this scene")
  session.stop()
})

test("the wait limit pauses polling without issuing another request", async () => {
  const clock = new ManualScheduler()
  const session = new WeChatLoginSession(clock)
  let requests = 0
  let paused = 0
  startWeChatPolling({
    run: session.begin(),
    request: async () => { requests += 1; return "waiting" },
    onResult: () => "continue",
    onError: (error) => { throw error },
    onWaitTimeout: () => { paused += 1 },
    maxWaitMs: 5000,
    now: () => clock.now,
  })
  await clock.advance(10000)
  assert.equal(requests, 2)
  assert.equal(paused, 1)
  assert.equal(clock.timers.size, 0)
  session.stop()
})
