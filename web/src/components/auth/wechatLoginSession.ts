type TimerHandle = unknown

export interface WeChatTimerScheduler {
  setTimeout: (callback: () => void, delayMs: number) => TimerHandle
  clearTimeout: (handle: TimerHandle) => void
}

const browserScheduler: WeChatTimerScheduler = {
  setTimeout: (callback, delayMs) => globalThis.setTimeout(callback, delayMs),
  clearTimeout: (handle) => globalThis.clearTimeout(handle as ReturnType<typeof setTimeout>),
}

export class WeChatRequestTimeoutError extends Error {
  constructor() {
    super("请求超时，请检查网络后重试")
    this.name = "WeChatRequestTimeoutError"
  }
}

export interface WeChatLoginRun {
  readonly signal: AbortSignal
  isCurrent: () => boolean
  request: <T>(operation: (signal: AbortSignal) => Promise<T>, timeoutMs?: number) => Promise<T>
  schedule: (callback: () => void, delayMs: number) => void
}

/** Owns the QR request, polls, and binding requests for one visible login scene. */
export class WeChatLoginSession {
  private generation = 0
  private controller: AbortController | null = null
  private timer: TimerHandle | null = null
  private readonly scheduler: WeChatTimerScheduler

  constructor(scheduler: WeChatTimerScheduler = browserScheduler) {
    this.scheduler = scheduler
  }

  stop() {
    this.generation += 1
    this.controller?.abort()
    this.controller = null
    if (this.timer !== null) {
      this.scheduler.clearTimeout(this.timer)
      this.timer = null
    }
  }

  begin(): WeChatLoginRun {
    this.stop()
    const generation = this.generation
    const controller = new AbortController()
    this.controller = controller
    const isCurrent = () =>
      this.generation === generation && this.controller === controller && !controller.signal.aborted

    return {
      signal: controller.signal,
      isCurrent,
      request: async <T>(operation: (signal: AbortSignal) => Promise<T>, timeoutMs = 20000) => {
        if (!isCurrent()) throw new DOMException("登录场景已关闭", "AbortError")
        const requestController = new AbortController()
        let timedOut = false
        const onAbort = () => requestController.abort()
        controller.signal.addEventListener("abort", onAbort, { once: true })
        const interrupted = new Promise<never>((_, reject) => {
          requestController.signal.addEventListener(
            "abort",
            () => reject(timedOut ? new WeChatRequestTimeoutError() : new DOMException("登录场景已关闭", "AbortError")),
            { once: true }
          )
        })
        const timeout = this.scheduler.setTimeout(() => {
          timedOut = true
          requestController.abort()
        }, timeoutMs)
        try {
          return await Promise.race([operation(requestController.signal), interrupted])
        } finally {
          this.scheduler.clearTimeout(timeout)
          controller.signal.removeEventListener("abort", onAbort)
        }
      },
      schedule: (callback, delayMs) => {
        if (!isCurrent()) return
        if (this.timer !== null) this.scheduler.clearTimeout(this.timer)
        this.timer = this.scheduler.setTimeout(() => {
          if (!isCurrent()) return
          this.timer = null
          callback()
        }, delayMs)
      },
    }
  }
}

interface WeChatPollingOptions<T> {
  run: WeChatLoginRun
  request: (signal: AbortSignal) => Promise<T>
  onResult: (result: T) => "continue" | "stop"
  onError: (error: unknown, failures: number, willRetry: boolean) => void
  onWaitTimeout: () => void
  shouldRetry?: (error: unknown) => boolean
  intervalMs?: number
  maxFailures?: number
  maxWaitMs?: number
  now?: () => number
}

/** Schedule the next poll only after the previous request and result handling finish. */
export function startWeChatPolling<T>({
  run,
  request,
  onResult,
  onError,
  onWaitTimeout,
  shouldRetry = () => true,
  intervalMs = 2200,
  maxFailures = 3,
  maxWaitMs = 5 * 60 * 1000,
  now = Date.now,
}: WeChatPollingOptions<T>) {
  const startedAt = now()
  let failures = 0

  async function poll() {
    if (!run.isCurrent()) return
    if (now() - startedAt >= maxWaitMs) {
      onWaitTimeout()
      return
    }
    let nextDelay = intervalMs
    try {
      const result = await run.request(request)
      if (!run.isCurrent()) return
      if (onResult(result) === "stop") return
      failures = 0
    } catch (error) {
      if (!run.isCurrent()) return
      failures += 1
      const willRetry = failures < maxFailures && shouldRetry(error)
      onError(error, failures, willRetry)
      if (!willRetry) return
      nextDelay = Math.min(intervalMs * 2 ** (failures - 1), 10000)
    }
    if (run.isCurrent()) run.schedule(() => void poll(), nextDelay)
  }

  run.schedule(() => void poll(), intervalMs)
}
