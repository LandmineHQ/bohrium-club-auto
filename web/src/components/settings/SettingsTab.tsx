import { useEffect, useState, type FormEvent } from "react"
import { toast } from "sonner"
import { apiRequest } from "@/lib/api"
import { formatTime } from "@/lib/utils"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { Input, NativeSelect } from "@/components/ui/input"
import { Label, Switch } from "@/components/ui/primitives"
import { AlertBox } from "@/components/ui/table"
import type { DesktopSettingsView, SettingsPayload } from "@/types/console"

interface SettingsTabProps {
  settings: SettingsPayload | null
  onSaved: () => Promise<void>
}

export function SettingsTab({ settings, onSaved }: SettingsTabProps) {
  const [schedEnabled, setSchedEnabled] = useState(true)
  const [autoClaim, setAutoClaim] = useState(true)
  const [autoRefresh, setAutoRefresh] = useState(true)
  const [timeHHMM, setTimeHHMM] = useState("08:15")
  const [timezone, setTimezone] = useState("Asia/Shanghai")
  const [jitterMinutes, setJitterMinutes] = useState(15)
  const [taskDelaySec, setTaskDelaySec] = useState(3)
  const [cancelAfterMs, setCancelAfterMs] = useState(450)
  const [userAgent, setUserAgent] = useState("")
  const [proxyUrl, setProxyUrl] = useState("")
  const [newAdminPassword, setNewAdminPassword] = useState("")
  const [saving, setSaving] = useState(false)
  const [desktopVersion, setDesktopVersion] = useState("")
  const [savingDesktop, setSavingDesktop] = useState(false)
  const [checkingDesktop, setCheckingDesktop] = useState(false)

  useEffect(() => {
    if (!settings) return
    setSchedEnabled(!!settings.schedule?.enabled)
    setAutoClaim(!!settings.schedule?.autoClaim)
    setAutoRefresh(!!settings.schedule?.autoRefresh)
    setTimeHHMM(settings.schedule?.timeHHMM || "08:15")
    setTimezone(settings.schedule?.timezone || "Asia/Shanghai")
    setJitterMinutes(settings.schedule?.jitterMinutes ?? 15)
    setTaskDelaySec(settings.taskDelaySec ?? 3)
    setCancelAfterMs(settings.cancelAfterMs ?? 450)
    setUserAgent(settings.userAgent || "")
    setProxyUrl(settings.proxyUrl || "")
    setNewAdminPassword("")
    setDesktopVersion(settings.desktop?.effectiveVersion || "")
  }, [settings])

  async function handleSubmit(e: FormEvent) {
    e.preventDefault()
    setSaving(true)
    try {
      const res = await apiRequest<{ message?: string }>("/api/settings", {
        method: "PUT",
        body: JSON.stringify({
          userAgent: userAgent.trim(),
          proxyUrl: proxyUrl.trim(),
          taskDelaySec: Number(taskDelaySec),
          cancelAfterMs: Number(cancelAfterMs),
          newAdminPassword,
          schedule: {
            enabled: schedEnabled,
            timeHHMM: timeHHMM.trim(),
            timezone: timezone.trim(),
            jitterMinutes: Number(jitterMinutes),
            autoClaim,
            autoRefresh,
          },
        }),
      })
      toast.success(res.message || "配置已保存")
      setNewAdminPassword("")
      await onSaved()
    } catch (err) {
      toast.error("保存配置失败: " + (err instanceof Error ? err.message : ""))
    } finally {
      setSaving(false)
    }
  }

  async function handleSaveDesktop() {
    if (!desktopVersion) return
    setSavingDesktop(true)
    try {
      await apiRequest("/api/settings", {
        method: "PUT",
        body: JSON.stringify({ desktopVersion }),
      })
      toast.success(`桌面客户端兼容版本已切换为 ${desktopVersion}`)
      await onSaved()
    } catch (err) {
      toast.error("切换桌面版本失败: " + (err instanceof Error ? err.message : ""))
    } finally {
      setSavingDesktop(false)
    }
  }

  async function handleCheckDesktop() {
    setCheckingDesktop(true)
    try {
      const res = await apiRequest<{ result?: { latestVersion?: string; updateAvailable?: boolean } }>(
        "/api/desktop/check-update",
        { method: "POST" }
      )
      const latest = res.result?.latestVersion
      if (res.result?.updateAvailable && latest) {
        toast.warning(`上游已发布 ${latest}，尚未核验，暂不可选`)
      } else {
        toast.success(latest ? `上游最新版本 ${latest}` : "版本检测完成")
      }
      await onSaved()
    } catch (err) {
      toast.error("版本检测失败: " + (err instanceof Error ? err.message : ""))
      // CheckDesktopUpdate persists the failure, so refresh even on error: the card
      // must show the recorded error and its checkedAt instead of looking unchecked.
      await onSaved()
    } finally {
      setCheckingDesktop(false)
    }
  }

  const desktop = settings?.desktop
  const upstream = desktop?.upstream
  const selectableProfiles = (desktop?.profiles ?? []).filter((p) => p.selectable)
  const desktopDirty = !!desktop && !!desktopVersion && desktopVersion !== desktop.effectiveVersion

  return (
    <div className="space-y-5">
      <DesktopVersionCard
        desktop={desktop}
        upstream={upstream}
        selectableProfiles={selectableProfiles}
        desktopVersion={desktopVersion}
        onDesktopVersionChange={setDesktopVersion}
        desktopDirty={desktopDirty}
        savingDesktop={savingDesktop}
        checkingDesktop={checkingDesktop}
        onSaveDesktop={handleSaveDesktop}
        onCheckDesktop={handleCheckDesktop}
      />

      <Card>
        <CardHeader>
          <div>
            <CardTitle>多账号定时调度与系统配置</CardTitle>
            <CardDescription>
              修改立即原子写入 <code>data/config.json</code>；多账号自动按账号 ID 在基准时间 + 随机波动窗口内错峰签到。
            </CardDescription>
          </div>
        </CardHeader>

        <CardContent>
          <form onSubmit={handleSubmit} className="space-y-5 max-w-3xl">
            <div className="space-y-3 rounded-lg border p-4">
              <div className="flex items-start justify-between gap-3">
                <div className="text-xs">
                  <div className="font-medium">启用每日多账号随机波动签到</div>
                  <div className="text-[11px] text-muted-foreground">
                    所有已开启签到的账号将在设定窗口内各自随机错峰执行每日任务
                  </div>
                </div>
                <Switch checked={schedEnabled} onCheckedChange={setSchedEnabled} />
              </div>
              <div className="flex items-start justify-between gap-3">
                <div className="text-xs">
                  <div className="font-medium">自动一键领取任务</div>
                  <div className="text-[11px] text-muted-foreground">
                    执行前自动领取未领取的每日任务
                  </div>
                </div>
                <Switch checked={autoClaim} onCheckedChange={setAutoClaim} />
              </div>
              <div className="flex items-start justify-between gap-3">
                <div className="text-xs">
                  <div className="font-medium">后台自动续期全部账号 Token</div>
                  <div className="text-[11px] text-muted-foreground">
                    到期前 48h 自动调用 refresh_token 保持账号长期在线
                  </div>
                </div>
                <Switch checked={autoRefresh} onCheckedChange={setAutoRefresh} />
              </div>
            </div>

            <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
              <div className="space-y-1.5">
                <Label htmlFor="set-time">每日起始基准时间 (HH:MM)</Label>
                <Input
                  id="set-time"
                  value={timeHHMM}
                  onChange={(e) => setTimeHHMM(e.target.value)}
                  placeholder="08:15"
                />
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="set-tz">时区</Label>
                <Input
                  id="set-tz"
                  value={timezone}
                  onChange={(e) => setTimezone(e.target.value)}
                  placeholder="Asia/Shanghai"
                />
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="set-jitter">随机波动窗口（分钟，0-720）</Label>
                <Input
                  id="set-jitter"
                  type="number"
                  min={0}
                  max={720}
                  value={jitterMinutes}
                  onChange={(e) => setJitterMinutes(Number(e.target.value))}
                />
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="set-delay">单账号任务间隔（秒）</Label>
                <Input
                  id="set-delay"
                  type="number"
                  min={0}
                  max={60}
                  value={taskDelaySec}
                  onChange={(e) => setTaskDelaySec(Number(e.target.value))}
                />
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="set-cancel">取消延迟（毫秒）</Label>
                <Input
                  id="set-cancel"
                  type="number"
                  min={100}
                  max={10000}
                  value={cancelAfterMs}
                  onChange={(e) => setCancelAfterMs(Number(e.target.value))}
                />
              </div>
              <div className="space-y-1.5 sm:col-span-2">
                <Label htmlFor="set-ua">出口 Chrome User-Agent（仅用于 Web 签到与登录）</Label>
                <Input id="set-ua" value={userAgent} onChange={(e) => setUserAgent(e.target.value)} />
              </div>
              <div className="space-y-1.5 sm:col-span-2">
                <Label htmlFor="set-proxy">出站代理 URL（留空直连）</Label>
                <Input
                  id="set-proxy"
                  value={proxyUrl}
                  onChange={(e) => setProxyUrl(e.target.value)}
                  placeholder="http://127.0.0.1:7890"
                />
              </div>
              <div className="space-y-1.5 sm:col-span-2">
                <Label htmlFor="set-new-pw">修改控制台管理员密码（留空不变）</Label>
                <Input
                  id="set-new-pw"
                  type="password"
                  value={newAdminPassword}
                  onChange={(e) => setNewAdminPassword(e.target.value)}
                  placeholder="至少 6 位字符"
                  autoComplete="new-password"
                />
              </div>
            </div>

            <Button type="submit" disabled={saving}>
              {saving ? "保存中..." : "保存配置"}
            </Button>
          </form>
        </CardContent>
      </Card>
    </div>
  )
}

/**
 * DesktopVersionCard selects which verified desktop client build the service
 * reproduces. Only locally verified profiles are listed; a newer upstream build
 * is reported but cannot be chosen until its contract is verified and registered.
 */
function DesktopVersionCard({
  desktop,
  upstream,
  selectableProfiles,
  desktopVersion,
  onDesktopVersionChange,
  desktopDirty,
  savingDesktop,
  checkingDesktop,
  onSaveDesktop,
  onCheckDesktop,
}: {
  desktop?: DesktopSettingsView
  upstream?: DesktopSettingsView["upstream"]
  selectableProfiles: DesktopSettingsView["profiles"]
  desktopVersion: string
  onDesktopVersionChange: (value: string) => void
  desktopDirty: boolean
  savingDesktop: boolean
  checkingDesktop: boolean
  onSaveDesktop: () => Promise<void>
  onCheckDesktop: () => Promise<void>
}) {
  const active = desktop?.activeProfile

  return (
    <Card>
      <CardHeader>
        <div className="flex flex-wrap items-start justify-between gap-3">
          <div>
            <CardTitle>桌面客户端兼容版本</CardTitle>
            <CardDescription>
              上游接口按桌面客户端的版本标识区分。此处选择本服务复现的已核验版本，切换后对下一次请求立即生效。
            </CardDescription>
          </div>
          <div className="flex items-center gap-2">
            {active ? <Badge variant="mono">{active.label || active.version}</Badge> : null}
            <Button
              type="button"
              variant="outline"
              size="sm"
              onClick={onCheckDesktop}
              disabled={checkingDesktop}
            >
              {checkingDesktop ? "检测中..." : "检查上游更新"}
            </Button>
          </div>
        </div>
      </CardHeader>

      <CardContent className="space-y-4">
        <div className="flex flex-wrap items-end gap-3">
          <div className="space-y-1.5">
            <Label htmlFor="set-desktop-version">兼容版本</Label>
            <NativeSelect
              id="set-desktop-version"
              value={desktopVersion}
              onChange={(e) => onDesktopVersionChange(e.target.value)}
              disabled={!desktop || selectableProfiles.length === 0}
            >
              {selectableProfiles.length === 0 ? <option value="">加载中...</option> : null}
              {selectableProfiles.map((p) => (
                <option key={p.version} value={p.version}>
                  {p.label || p.version}
                  {p.isDefault ? "（默认）" : ""}
                </option>
              ))}
            </NativeSelect>
          </div>
          <Button
            type="button"
            size="sm"
            onClick={onSaveDesktop}
            disabled={!desktopDirty || savingDesktop}
          >
            {savingDesktop ? "应用..." : "保存并热生效"}
          </Button>
        </div>

        {desktop?.envOverridden ? (
          <AlertBox variant="warn">
            检测到 <code>BOHRIUM_DESKTOP_VERSION</code> 环境变量：服务重启后将以该变量为准，覆盖此处保存的选择。
          </AlertBox>
        ) : null}

        {active ? (
          <div className="flex flex-wrap gap-1.5">
            <Badge variant="mono">tag: {active.modelCatalogTag}</Badge>
            <Badge variant="mono">
              {active.runtimeHeader}: {active.runtimeValue}
            </Badge>
            <Badge variant="mono">
              x-scix-execution v{active.executionVersion} ({active.executionScenario})
            </Badge>
            <Badge variant="mono">channel: {active.loginChannel}</Badge>
            <Badge variant="mono">OTLP: {active.serviceVersion}</Badge>
          </div>
        ) : null}

        <div className="space-y-2 rounded-lg border p-3">
          <div className="flex flex-wrap items-center gap-2 text-xs">
            <span className="font-medium">上游版本检测</span>
            {upstream?.status === "up_to_date" ? <Badge variant="ok">已是最新</Badge> : null}
            {upstream?.status === "update_available" ? <Badge variant="warn">有未核验新版本</Badge> : null}
            {upstream?.status === "verified_newer_available" ? (
              <Badge variant="info">可切换的已核验新版本</Badge>
            ) : null}
            {upstream?.status === "error" ? <Badge variant="err">检测失败</Badge> : null}
            <span className="text-[11px] text-muted-foreground">
              {upstream?.checkedAt ? `上次检测 ${formatTime(upstream.checkedAt)}` : "尚未检测"}
              {upstream?.source ? ` · 来源 ${upstream.source}` : ""}
            </span>
          </div>

          {upstream?.updateAvailable ? (
            <AlertBox variant="warn">
              上游已发布 <code>v{upstream.latestVersion}</code>，但本地尚未核验其接口契约，因此不可选择。核验通过后需在{" "}
              <code>internal/desktopcompat/data/profiles.json</code> 中登记该版本才会出现在上方列表。
            </AlertBox>
          ) : null}

          {upstream?.activeDeprecated ? (
            <AlertBox variant="err">
              当前版本 <code>v{upstream.activeVersion}</code> 已被上游弃用
              {upstream.minimumSupportedVersion ? `（最低支持 v${upstream.minimumSupportedVersion}）` : ""}
              ，请尽快核验并切换。
            </AlertBox>
          ) : null}

          {upstream?.status === "verified_newer_available" ? (
            <AlertBox variant="info">
              上游最新版本 <code>v{upstream.latestVersion}</code> 已通过本地核验，可直接在上方切换。
            </AlertBox>
          ) : null}

          {upstream?.error ? (
            <div className="text-[11px] text-red-600 dark:text-red-400">{upstream.error}</div>
          ) : null}

          {!upstream ? (
            <div className="text-[11px] text-muted-foreground">
              后台每 6 小时自动检测一次；也可点击“检查上游更新”立即检测。检测只读取上游版本清单，不会下载或安装任何文件。
            </div>
          ) : null}
        </div>
      </CardContent>
    </Card>
  )
}
