import { useEffect, useMemo, useRef, useState } from "react"
import { toast } from "sonner"
import { Dices, Save } from "lucide-react"
import { apiRequest } from "@/lib/api"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input, NativeSelect } from "@/components/ui/input"
import type { AccountSummaryView, ChromeCatalogOption, ChromeCatalogResponse, DeviceProfile } from "@/types/console"

interface AccountDeviceProfileDialogProps {
  account: AccountSummaryView | null
  open: boolean
  onOpenChange: (open: boolean) => void
  onSaved: () => Promise<void>
}

/** 弹窗内的可编辑副本；数值以字符串保存，避免受控输入无法清空。 */
interface Draft {
  presetId: string
  screenWidth: string
  screenHeight: string
  memoryGB: string
  userAgent: string
}

type CatalogState =
  | { status: "loading" }
  | { status: "ready"; response: ChromeCatalogResponse }
  | { status: "error"; message: string }

function draftFrom(profile?: DeviceProfile | null): Draft {
  return {
    presetId: profile?.presetId ?? "",
    screenWidth: profile ? String(profile.screenWidth) : "",
    screenHeight: profile ? String(profile.screenHeight) : "",
    memoryGB: profile ? String(profile.memoryGB) : "",
    userAgent: profile?.userAgent ?? "",
  }
}

function sameDraft(a: Draft, b: Draft): boolean {
  return (
    a.presetId === b.presetId &&
    a.screenWidth === b.screenWidth &&
    a.screenHeight === b.screenHeight &&
    a.memoryGB === b.memoryGB &&
    a.userAgent === b.userAgent
  )
}

function chromeMajorOf(ua: string): string {
  const marker = "Chrome/"
  const idx = ua.indexOf(marker)
  if (idx < 0) return ""
  const rest = ua.slice(idx + marker.length)
  const match = /^\d+/.exec(rest)
  return match ? match[0] : ""
}

/** Mirrors the server-side reviewed range in internal/deviceprofile. */
const SUPPORTED_MAJOR_MIN = 133
const SUPPORTED_MAJOR_MAX = 136

function supportedMajor(major: string): boolean {
  if (!/^\d+$/.test(major)) return false
  const value = Number(major)
  return value >= SUPPORTED_MAJOR_MIN && value <= SUPPORTED_MAJOR_MAX
}

function platformOf(ua: string): string {
  if (ua.includes("Windows NT")) return "Windows"
  if (ua.includes("Macintosh")) return "macOS"
  return ""
}

function catalogLabel(option: ChromeCatalogOption): string {
  // The full Chrome for Testing version names the build; the UA downstream still
  // reports the reduced major version, which the read-only block explains.
  return `Chrome ${option.major} · ${option.platform}（CfT ${option.version}）`
}

/**
 * Per-account device profile editor.
 *
 * Every edit here is a draft: choosing a UA, adjusting geometry and pressing the
 * dice all change only local state. The account changes when — and only when — the
 * operator presses save, which is also the only action that rebuilds the account's
 * HTTP client.
 */
export function AccountDeviceProfileDialog({
  account,
  open,
  onOpenChange,
  onSaved,
}: AccountDeviceProfileDialogProps) {
  // baseline is the persisted profile the draft started from; keeping it beside the
  // draft (rather than re-reading account.deviceProfile) means a background account
  // refresh cannot overwrite unsaved edits.
  const [baseline, setBaseline] = useState<Draft>(() => draftFrom(account?.deviceProfile))
  const [draft, setDraft] = useState<Draft>(() => draftFrom(account?.deviceProfile))
  const [busy, setBusy] = useState<"" | "save" | "randomize">("")
  const [catalog, setCatalog] = useState<CatalogState>({ status: "loading" })
  const catalogRequest = useRef(0)

  const accountId = account?.id ?? ""

  // Re-seed only when the dialog opens or a different account is edited. The
  // account object itself is deliberately not a dependency: it changes on every
  // console poll.
  useEffect(() => {
    if (!open) return
    const seeded = draftFrom(account?.deviceProfile)
    setBaseline(seeded)
    setDraft(seeded)
    setBusy("")
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, accountId])

  // Load the selectable identities whenever the dialog opens. A failure is
  // non-fatal: the dialog keeps the stored UA and still allows geometry edits.
  useEffect(() => {
    if (!open) return
    const ticket = catalogRequest.current + 1
    catalogRequest.current = ticket
    setCatalog({ status: "loading" })
    void (async () => {
      try {
        const response = await apiRequest<ChromeCatalogResponse>("/api/device-profile/chrome-versions")
        if (catalogRequest.current !== ticket) return
        setCatalog({ status: "ready", response })
      } catch (err) {
        if (catalogRequest.current !== ticket) return
        setCatalog({
          status: "error",
          message: err instanceof Error ? err.message : "未知错误",
        })
      }
    })()
  }, [open, accountId])

  const options = catalog.status === "ready" ? catalog.response.options : []
  const derived = useMemo(() => {
    const major = chromeMajorOf(draft.userAgent)
    const platform = platformOf(draft.userAgent)
    return {
      major,
      platform,
      secCHUA: major
        ? `"Chromium";v="${major}", "Google Chrome";v="${major}", "Not.A/Brand";v="99"`
        : "",
      supported: supportedMajor(major) && platform !== "",
    }
  }, [draft.userAgent])

  const dirty = !sameDraft(draft, baseline)
  // The stored UA is offered as an explicit option whenever the catalog does not
  // list it, so a save can never silently swap an account's identity.
  const draftUAInCatalog = options.some((option) => option.userAgent === draft.userAgent)

  if (!account) return null

  function update<K extends keyof Draft>(key: K, value: Draft[K]) {
    setDraft((prev) => ({ ...prev, [key]: value }))
  }

  async function save() {
    if (!account) return
    setBusy("save")
    try {
      const body = {
        presetId: draft.presetId.trim(),
        screenWidth: Number(draft.screenWidth),
        screenHeight: Number(draft.screenHeight),
        memoryGB: Number(draft.memoryGB),
        userAgent: draft.userAgent.trim(),
      }
      const res = await apiRequest<{ account: AccountSummaryView }>(
        `/api/accounts/${encodeURIComponent(account.id)}/device-profile`,
        { method: "PUT", body: JSON.stringify(body) }
      )
      const savedDraft = draftFrom(res.account.deviceProfile)
      setBaseline(savedDraft)
      setDraft(savedDraft)
      toast.success("设备档案已保存，后续请求将使用新的设备标识")
      await onSaved()
      onOpenChange(false)
    } catch (err) {
      toast.error("保存设备档案失败: " + (err instanceof Error ? err.message : "未知错误"))
    } finally {
      setBusy("")
    }
  }

  async function randomize() {
    if (!account) return
    setBusy("randomize")
    try {
      const res = await apiRequest<{ profile: DeviceProfile }>(
        `/api/accounts/${encodeURIComponent(account.id)}/device-profile/randomize`,
        { method: "POST" }
      )
      // Candidate only: the account is untouched until save succeeds.
      setDraft(draftFrom(res.profile))
      toast.message("已生成随机候选，尚未保存", {
        description: "点击「保存」后才会应用；关闭或取消会丢弃本次候选。",
      })
    } catch (err) {
      toast.error("生成随机候选失败: " + (err instanceof Error ? err.message : "未知错误"))
    } finally {
      setBusy("")
    }
  }

  const disabled = busy !== ""

  return (
    <Dialog open={open} onOpenChange={(next) => { if (!disabled) onOpenChange(next) }}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>设备档案 · {account.displayName}</DialogTitle>
          <DialogDescription>
            该账号在 Web 通道上稳定呈现的设备标识。档案在账号创建时随机选定并持久化；只有点击「保存」才会改变并作用于后续请求，随机与下拉选择都只是草稿。
          </DialogDescription>
        </DialogHeader>

        <div className="space-y-3">
          <div className="flex flex-wrap items-center gap-2 text-xs">
            <Badge variant="mono">预设 {draft.presetId || "未记录"}</Badge>
            <Badge variant={derived.supported ? "ok" : "err"}>
              {derived.supported
                ? `Chrome ${derived.major} · ${derived.platform}`
                : derived.major
                  ? `不受支持：Chrome ${derived.major}${derived.platform ? ` · ${derived.platform}` : " · 平台未知"}`
                  : "不受支持：缺少 Chrome 版本标记"}
            </Badge>
            {dirty && <Badge variant="warn">有未保存更改</Badge>}
          </div>

          <label className="block space-y-1">
            <span className="text-xs font-medium">User-Agent（来自 Chrome 官方版本目录）</span>
            {catalog.status === "loading" && (
              <div className="text-[11px] text-muted-foreground">正在加载 Chrome 版本目录…</div>
            )}
            {catalog.status === "error" && (
              <div className="rounded-md border border-destructive/40 bg-destructive/5 px-3 py-2 text-[11px] leading-relaxed">
                无法加载 Chrome 版本目录（{catalog.message}）。可以保留当前 User-Agent 继续调整分辨率与内存；更换版本需要目录可用。
              </div>
            )}
            {catalog.status === "ready" && (
              <>
                <NativeSelect
                  className="h-9 w-full font-mono text-[11px]"
                  value={draftUAInCatalog ? draft.userAgent : ""}
                  disabled={disabled}
                  onChange={(e) => {
                    if (e.target.value) update("userAgent", e.target.value)
                  }}
                >
                  <option value="" disabled>
                    {draftUAInCatalog ? "选择 Chrome 版本" : "当前档案（保留）"}
                  </option>
                  {(["Windows", "macOS"] as const).map((platform) => {
                    const group = options.filter((option) => option.platform === platform)
                    if (group.length === 0) return null
                    return (
                      <optgroup key={platform} label={platform}>
                        {group.map((option) => (
                          <option key={option.userAgent} value={option.userAgent}>
                            {catalogLabel(option)}
                          </option>
                        ))}
                      </optgroup>
                    )
                  })}
                  {!draftUAInCatalog && draft.userAgent && (
                    <optgroup label="当前档案">
                      <option value={draft.userAgent}>
                        {derived.major ? `Chrome ${derived.major}` : "未知版本"} ·{" "}
                        {derived.platform || "平台未知"}（保留当前值）
                      </option>
                    </optgroup>
                  )}
                </NativeSelect>
                <span className="block text-[11px] text-muted-foreground">
                  目录来源：
                  {catalog.response.source === "official" ? "Chrome for Testing 官方版本索引" : "内置已核验预设"}
                  {catalog.response.stale ? "（当前不可在线刷新，使用缓存或回退数据）" : ""}
                  {catalog.response.timestamp ? ` · ${catalog.response.timestamp}` : ""}
                </span>
                {catalog.response.warning && (
                  <span className="block text-[11px] text-amber-600 dark:text-amber-400">
                    {catalog.response.warning}
                  </span>
                )}
              </>
            )}
            <span className="block text-[11px] text-muted-foreground">
              只可选择目录中的 Windows/macOS 桌面 Chrome，不能自由输入。Chrome for Testing
              的完整版本号用于标识构建；真实的桌面 UA 自 Chrome 101 起已缩减为{" "}
              <code>Chrome/&lt;主版本&gt;.0.0.0</code>，因此不会把构建号写进 User-Agent。
            </span>
          </label>

          {draft.userAgent && (
            <div className="rounded-md border bg-muted/40 px-3 py-2">
              <div className="text-[11px] font-medium text-muted-foreground">实际发送的请求头（只读）</div>
              <div className="mt-1 space-y-0.5 font-mono text-[11px] break-all">
                <div>
                  <span className="text-muted-foreground">User-Agent: </span>
                  {draft.userAgent}
                </div>
                <div>
                  <span className="text-muted-foreground">Sec-CH-UA: </span>
                  {derived.secCHUA || "—"}
                </div>
                <div>
                  <span className="text-muted-foreground">Sec-CH-UA-Platform: </span>
                  {derived.platform ? `"${derived.platform}"` : "—"}
                </div>
              </div>
            </div>
          )}

          <div className="grid grid-cols-3 gap-3">
            <label className="block space-y-1">
              <span className="text-xs font-medium">屏幕宽度</span>
              <Input
                type="number"
                min={1024}
                max={7680}
                value={draft.screenWidth}
                disabled={disabled}
                onChange={(e) => update("screenWidth", e.target.value)}
              />
            </label>
            <label className="block space-y-1">
              <span className="text-xs font-medium">屏幕高度</span>
              <Input
                type="number"
                min={600}
                max={4320}
                value={draft.screenHeight}
                disabled={disabled}
                onChange={(e) => update("screenHeight", e.target.value)}
              />
            </label>
            <label className="block space-y-1">
              <span className="text-xs font-medium">内存 (GB)</span>
              <Input
                type="number"
                min={4}
                max={8}
                step={4}
                value={draft.memoryGB}
                disabled={disabled}
                onChange={(e) => update("memoryGB", e.target.value)}
              />
            </label>
          </div>

          <p className="text-[11px] leading-relaxed text-muted-foreground">
            允许范围：宽度 1024–7680、高度 600–4320 且宽度必须大于高度；内存只能是 4 或 8 GB，对应浏览器
            <code> navigator.deviceMemory </code>可报告的值。分辨率与内存会写入登录请求的
            <code> device </code>字段，上游字段名保持 <code>screenInfo.with</code> 不变。
          </p>
        </div>

        <div className="mt-5 flex flex-wrap items-center justify-end gap-2">
          <Button variant="outline" size="sm" disabled={disabled} onClick={randomize}>
            <Dices className="h-3.5 w-3.5" />
            {busy === "randomize" ? "生成中..." : "重新随机"}
          </Button>
          <Button size="sm" disabled={disabled || !dirty} onClick={save}>
            <Save className="h-3.5 w-3.5" />
            {busy === "save" ? "保存中..." : dirty ? "保存" : "已保存"}
          </Button>
        </div>
      </DialogContent>
    </Dialog>
  )
}
