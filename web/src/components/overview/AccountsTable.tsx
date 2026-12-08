import { useEffect, useMemo, useState } from "react"
import { toast } from "sonner"
import { CheckSquare, FileDown, FileUp, Play, Plus, RefreshCw, Trash2 } from "lucide-react"
import { apiRequest } from "@/lib/api"
import { pollTaskJob, type TaskJobStartResponse } from "@/lib/taskJobs"
import { hasBalanceSnapshot } from "@/lib/balanceState"
import { accountQueueLabel } from "@/lib/accountLoadState"
import { cn, formatNum, formatTime } from "@/lib/utils"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Card, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { Switch } from "@/components/ui/primitives"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table"
import { AccountExportDialog, AccountImportDialog } from "./AccountTransferDialogs"
import { AccountDeviceProfileDialog } from "./AccountDeviceProfileDialog"
import type {
  AccountBatchResultResponse,
  AccountSummaryView,
  TaskJob,
} from "@/types/console"

interface AccountsTableProps {
  accounts: AccountSummaryView[]
  /** False until the local snapshot arrives; unresolved is not the same as empty. */
  accountsLoaded: boolean
  selectedAccountId: string
  poolCount: number
  activeJobs?: TaskJob[] | null
  onSelectAccount: (id: string) => void
  onOpenLogin: () => void
  onRefreshAll: () => Promise<void>
  /** Queries live photons for a single account; resolves after the row has been merged. */
  onRefreshBalance: (id: string) => Promise<void>
}

export function AccountsTable({
  accounts,
  accountsLoaded,
  selectedAccountId,
  poolCount,
  activeJobs = [],
  onSelectAccount,
  onOpenLogin,
  onRefreshAll,
  onRefreshBalance,
}: AccountsTableProps) {
  const [busyAction, setBusyAction] = useState<string>("")
  const [selectedIds, setSelectedIds] = useState<Set<string>>(() => new Set())
  const [importOpen, setImportOpen] = useState(false)
  const [exportOpen, setExportOpen] = useState(false)
  const [deviceAccount, setDeviceAccount] = useState<AccountSummaryView | null>(null)
  const safeActiveJobs = Array.isArray(activeJobs) ? activeJobs : []
  const serverBatchRunning = safeActiveJobs.some(
    (j) =>
      j.status === "running" && (j.kind === "all_accounts" || j.kind === "selected_accounts")
  )
  const batchRunning = serverBatchRunning || busyAction === "run-all" || busyAction === "selected:checkin"
  const selectedBusy = serverBatchRunning || busyAction.startsWith("selected:")

  // Drop selections whose accounts disappeared after a delete or a full refresh.
  useEffect(() => {
    const valid = new Set(accounts.map((a) => a.id))
    setSelectedIds((prev) => {
      let changed = false
      const next = new Set<string>()
      prev.forEach((id) => {
        if (valid.has(id)) next.add(id)
        else changed = true
      })
      return changed ? next : prev
    })
  }, [accounts])

  const selectedAccounts = useMemo(
    () => accounts.filter((a) => selectedIds.has(a.id)),
    [accounts, selectedIds]
  )
  const selectedCount = selectedAccounts.length
  const allSelected = accounts.length > 0 && selectedCount === accounts.length
  const busyWithSelection = selectedBusy || busyAction.startsWith("run:") || batchRunning

  function toggleSelected(id: string, checked: boolean) {
    setSelectedIds((prev) => {
      const next = new Set(prev)
      if (checked) next.add(id)
      else next.delete(id)
      return next
    })
  }

  function toggleSelectAll() {
    setSelectedIds(allSelected ? new Set() : new Set(accounts.map((a) => a.id)))
  }

  async function toggleCheckin(acc: AccountSummaryView, enabled: boolean) {
    try {
      await apiRequest(`/api/accounts/${encodeURIComponent(acc.id)}`, {
        method: "PATCH",
        body: JSON.stringify({ checkinEnabled: enabled }),
      })
      toast.success(enabled ? "已开启该账号每日随机签到" : "已暂停该账号每日自动签到")
      await onRefreshAll()
    } catch (err) {
      toast.error("更新失败: " + (err instanceof Error ? err.message : ""))
    }
  }

  async function renameAccount(acc: AccountSummaryView) {
    const next = window.prompt("输入新的账号备注名（留空恢复使用玻尔昵称）：", acc.label || "")
    if (next === null) return
    try {
      await apiRequest(`/api/accounts/${encodeURIComponent(acc.id)}`, {
        method: "PATCH",
        body: JSON.stringify({ label: next.trim() }),
      })
      toast.success("备注已更新")
      await onRefreshAll()
    } catch (err) {
      toast.error("更新备注失败: " + (err instanceof Error ? err.message : ""))
    }
  }

  async function runSingleCheckin(acc: AccountSummaryView) {
    setBusyAction(`run:${acc.id}`)
    try {
      const res = await apiRequest<TaskJobStartResponse>(
        `/api/accounts/${encodeURIComponent(acc.id)}/tasks/run-all`,
        { method: "POST" }
      )
      if (res.async && res.job?.id) {
        const finalJob = await pollTaskJob(res.job.id)
        if (finalJob.status === "failed") {
          toast.error("执行失败: " + (finalJob.error || finalJob.message || "未知错误"))
        } else if (finalJob.accountResult && !finalJob.accountResult.allWebDone) {
          toast.warning(finalJob.message || finalJob.accountResult.summary || "部分任务未完成")
        } else {
          toast.success(finalJob.message || finalJob.accountResult?.summary || "签到执行完成")
        }
      } else {
        toast.success(res.data?.summary || "签到执行完成")
      }
      await onRefreshAll()
    } catch (err) {
      toast.error("执行失败: " + (err instanceof Error ? err.message : ""))
      await onRefreshAll()
    } finally {
      setBusyAction("")
    }
  }

  async function refreshToken(acc: AccountSummaryView) {
    setBusyAction(`tok:${acc.id}`)
    try {
      await apiRequest(`/api/accounts/${encodeURIComponent(acc.id)}/refresh-token`, {
        method: "POST",
      })
      toast.success("Token 续期成功")
      await onRefreshAll()
    } catch (err) {
      toast.error("续期失败: " + (err instanceof Error ? err.message : ""))
    } finally {
      setBusyAction("")
    }
  }

  async function deleteAccount(acc: AccountSummaryView) {
    if (!window.confirm(`确定删除账号「${acc.displayName}」吗？其 OpenAI 会话绑定也将一并清理。`)) {
      return
    }
    try {
      await apiRequest(`/api/accounts/${encodeURIComponent(acc.id)}`, { method: "DELETE" })
      toast.warning(`已删除账号 ${acc.displayName}`)
      await onRefreshAll()
    } catch (err) {
      toast.error("删除失败: " + (err instanceof Error ? err.message : ""))
    }
  }

  async function runSelectedCheckins() {
    if (selectedCount === 0 || batchRunning) return
    const submittedIds = selectedAccounts.map((a) => a.id)
    const submittedCount = submittedIds.length
    setBusyAction("selected:checkin")
    try {
      const res = await apiRequest<TaskJobStartResponse>("/api/accounts/batch/checkin", {
        method: "POST",
        body: JSON.stringify({ accountIds: submittedIds }),
      })
      let list: Array<{ success: boolean; skipped?: boolean }> = res.results || []
      let errMsg = ""
      if (res.async && res.job?.id) {
        const finalJob = await pollTaskJob(res.job.id)
        if (finalJob.status === "failed") {
          errMsg = finalJob.error || finalJob.message || "批量签到失败"
        }
        if (finalJob.allResults) list = finalJob.allResults
      }
      if (errMsg) {
        toast.error("批量签到失败: " + errMsg)
      } else {
        const okCnt = list.filter((x) => x.success).length
        const skippedCnt = list.filter((x) => x.skipped).length
        const notRunCnt = Math.max(0, submittedCount - list.length)
        const msg =
          `选中账号批量签到完成：${okCnt}/${submittedCount} 成功` +
          (skippedCnt > 0 ? `，${skippedCnt} 个已跳过（未启用签到或缺少凭据）` : "") +
          (notRunCnt > 0 ? `，${notRunCnt} 个未执行` : "")
        if (okCnt === submittedCount) toast.success(msg)
        else toast.warning(msg)
      }
      await onRefreshAll()
    } catch (err) {
      toast.error("批量签到失败: " + (err instanceof Error ? err.message : ""))
      await onRefreshAll()
    } finally {
      setBusyAction("")
    }
  }

  async function refreshSelectedTokens() {
    if (selectedCount === 0) return
    setBusyAction("selected:refresh-token")
    try {
      const res = await apiRequest<AccountBatchResultResponse>("/api/accounts/batch/refresh-token", {
        method: "POST",
        body: JSON.stringify({ accountIds: selectedAccounts.map((a) => a.id) }),
      })
      const rows = res.results || []
      const failed = rows.filter((r) => !r.success)
      if (failed.length === 0) {
        toast.success(`已为 ${res.refreshed || rows.length} 个账号续期 Token`)
      } else {
        toast.warning(`续期完成：${res.refreshed || rows.length - failed.length} 成功，${failed.length} 个失败`)
      }
      await onRefreshAll()
    } catch (err) {
      toast.error("批量续期失败: " + (err instanceof Error ? err.message : ""))
      await onRefreshAll()
    } finally {
      setBusyAction("")
    }
  }

  async function deleteSelected() {
    if (selectedCount === 0) return
    if (
      !window.confirm(
        `确定删除已选中的 ${selectedCount} 个账号吗？其 OpenAI 会话绑定将一并清理，此操作不可恢复。`
      )
    ) {
      return
    }
    setBusyAction("selected:delete")
    try {
      const res = await apiRequest<AccountBatchResultResponse>("/api/accounts/batch/delete", {
        method: "POST",
        body: JSON.stringify({ accountIds: selectedAccounts.map((a) => a.id) }),
      })
      const rows = res.results || []
      const failed = rows.filter((r) => !r.success)
      if (failed.length === 0) {
        toast.warning(`已删除 ${res.deleted || rows.length} 个账号`)
        setSelectedIds(new Set())
      } else {
        toast.error(`删除完成：${res.deleted || 0} 个已删除，${failed.length} 个失败`)
        setSelectedIds(new Set(failed.map((r) => r.accountId)))
      }
      await onRefreshAll()
    } catch (err) {
      toast.error("批量删除失败: " + (err instanceof Error ? err.message : ""))
      await onRefreshAll()
    } finally {
      setBusyAction("")
    }
  }

  async function refreshOneBalance(acc: AccountSummaryView) {
    setBusyAction(`bal:${acc.id}`)
    try {
      await onRefreshBalance(acc.id)
      toast.success(`已刷新 ${acc.displayName} 的光子余额`)
    } catch (err) {
      toast.error("刷新余额失败: " + (err instanceof Error ? err.message : ""))
    } finally {
      setBusyAction("")
    }
  }

  async function runAllAccounts() {
    setBusyAction("run-all")
    try {
      const res = await apiRequest<TaskJobStartResponse>("/api/accounts/run-all", {
        method: "POST",
      })
      let list: Array<{ success: boolean }> = res.results || []
      let errMsg = ""
      if (res.async && res.job?.id) {
        const finalJob = await pollTaskJob(res.job.id)
        if (finalJob.status === "failed") {
          errMsg = finalJob.error || finalJob.message || "批量签到失败"
        }
        if (finalJob.allResults) {
          list = finalJob.allResults
        }
      }
      if (errMsg) {
        toast.error("批量签到失败: " + errMsg)
      } else {
        const okCnt = list.filter((x) => x.success).length
        if (okCnt === list.length) {
          toast.success(`多账号批量签到完成：${okCnt}/${list.length} 成功`)
        } else {
          toast.warning(`多账号批量签到完成：${okCnt}/${list.length} 成功`)
        }
      }
      await onRefreshAll()
    } catch (err) {
      toast.error("批量签到失败: " + (err instanceof Error ? err.message : ""))
      await onRefreshAll()
    } finally {
      setBusyAction("")
    }
  }

  return (
    <Card>
      <CardHeader>
        <div>
          <div className="flex flex-wrap items-center gap-2">
            <CardTitle>多账号管理与随机波动签到</CardTitle>
            <Badge variant="mono">
              {accountQueueLabel(accounts.length, accountsLoaded)}
              {accountsLoaded && ` · ${poolCount} 入池`}
            </Badge>
          </div>
          <CardDescription>
            每个账号独立分配唯一 <code>storeId</code> 与每日随机签到时间点（同天稳定、跨天洗牌、账号间错峰执行）；新登录账号默认不进入 OpenAI 路由池。光子余额仅在点击余额列的刷新图标时向上游查询，列表其余时间展示最近一次快照。
          </CardDescription>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          <Button variant="outline" size="sm" onClick={onOpenLogin}>
            <Plus className="h-3.5 w-3.5" />
            添加账号
          </Button>
          <Button variant="outline" size="sm" onClick={() => setImportOpen(true)}>
            <FileUp className="h-3.5 w-3.5" />
            导入账号
          </Button>
          <Button variant="outline" size="sm" onClick={() => setExportOpen(true)} disabled={!accountsLoaded || accounts.length === 0}>
            <FileDown className="h-3.5 w-3.5" />
            {selectedCount > 0 ? `导出选中 (${selectedCount})` : "导出全部"}
          </Button>
          <Button size="sm" disabled={!accountsLoaded || batchRunning} onClick={runAllAccounts}>
            <Play className="h-3.5 w-3.5" />
            {batchRunning ? "后台签到中..." : "全部账号立即签到"}
          </Button>
        </div>
      </CardHeader>

      {selectedCount > 0 && (
        <div className="flex flex-wrap items-center gap-2 border-b bg-muted/40 px-5 py-2.5">
          <span className="inline-flex items-center gap-1 text-xs font-medium">
            <CheckSquare className="h-3.5 w-3.5" />
            已选择 {selectedCount} 个账号
          </span>
          <div className="ml-auto flex flex-wrap items-center gap-1.5">
            <Button
              variant="outline"
              size="xs"
              disabled={busyWithSelection}
              onClick={runSelectedCheckins}
            >
              <Play className="h-3 w-3" />
              {busyAction === "selected:checkin" ? "签到中..." : "批量签到"}
            </Button>
            <Button
              variant="outline"
              size="xs"
              disabled={busyWithSelection}
              onClick={refreshSelectedTokens}
            >
              <RefreshCw className="h-3 w-3" />
              {busyAction === "selected:refresh-token" ? "续期中..." : "批量续期"}
            </Button>
            <Button variant="outline" size="xs" disabled={busyWithSelection} onClick={() => setExportOpen(true)}>
              <FileDown className="h-3 w-3" />
              导出选中
            </Button>
            <Button
              variant="destructiveOutline"
              size="xs"
              disabled={busyWithSelection}
              onClick={deleteSelected}
            >
              <Trash2 className="h-3 w-3" />
              {busyAction === "selected:delete" ? "删除中..." : "批量删除"}
            </Button>
            <Button variant="ghost" size="xs" disabled={busyWithSelection} onClick={() => setSelectedIds(new Set())}>
              取消选择
            </Button>
          </div>
        </div>
      )}

      <Table>
        <TableHeader>
          <TableRow>
            <TableHead className="w-10 pr-0">
              <input
                type="checkbox"
                className="h-4 w-4 cursor-pointer accent-foreground"
                checked={allSelected}
                aria-label={allSelected ? "取消全选账号" : "全选账号"}
                disabled={!accountsLoaded || selectedBusy}
                onChange={toggleSelectAll}
              />
            </TableHead>
            <TableHead>账号 / 备注 / UID</TableHead>
            <TableHead>光子余额（个人 / 组织）</TableHead>
            <TableHead>登录状态 / 有效期</TableHead>
            <TableHead>今日随机签到计划</TableHead>
            <TableHead>OpenAI 路由池</TableHead>
            <TableHead className="text-right">操作</TableHead>
          </TableRow>
        </TableHeader>
        <TableBody>
          {!accountsLoaded ? (
            <TableRow>
              <TableCell colSpan={7} className="py-8 text-center text-muted-foreground">
                正在读取本地账号快照…
              </TableCell>
            </TableRow>
          ) : accounts.length === 0 ? (
            <TableRow>
              <TableCell colSpan={7} className="py-8 text-center text-muted-foreground">
                暂无账号，请点击「+ 添加账号」登录玻尔账号，或通过「导入账号」粘贴 CSV
              </TableCell>
            </TableRow>
          ) : (
            accounts.map((a) => {
              const isSelected = a.id === selectedAccountId
              const isChecked = selectedIds.has(a.id)
              const daysLeft =
                a.expiresInSec > 0 ? `剩余 ${Math.floor(a.expiresInSec / 86400)} 天` : "已过期"
              const sc = a.schedule || {}
              const slotText = a.checkinEnabled
                ? sc.running
                  ? "执行中..."
                  : sc.doneToday
                    ? `今日已完成 (${sc.plannedTodayAt || "--"})`
                    : `计划 ${sc.plannedTodayAt || "--"}`
                : "自动签到关闭"
              const labelSub =
                a.label && a.nickname && a.label !== a.nickname ? `昵称 ${a.nickname} · ` : ""
              const balanceKnown = hasBalanceSnapshot(a)

              return (
                <TableRow
                  key={a.id}
                  className={cn(isSelected && "bg-accent/50", isChecked && !isSelected && "bg-muted/40")}
                >
                  <TableCell className="w-10 pr-0">
                    <input
                      type="checkbox"
                      className="h-4 w-4 cursor-pointer accent-foreground"
                      checked={isChecked}
                      aria-label={`选择账号 ${a.displayName}`}
                      disabled={!accountsLoaded || selectedBusy}
                      onChange={(e) => toggleSelected(a.id, e.target.checked)}
                    />
                  </TableCell>
                  <TableCell>
                    <div className="flex items-center gap-1.5">
                      <span className="font-semibold text-foreground">{a.displayName}</span>
                      {isSelected && <Badge variant="mono">聚焦</Badge>}
                    </div>
                    <div className="mt-0.5 text-[11px] text-muted-foreground">
                      {labelSub}UID {a.userId} · {a.loginMethod || "token"}
                    </div>
                  </TableCell>
                  <TableCell className="tabular-nums">
                    <div className="flex items-center gap-1.5">
                      {balanceKnown ? (
                        <strong className="font-semibold">{formatNum(a.photonBalance)}</strong>
                      ) : (
                        <span className="font-medium text-muted-foreground">未查询</span>
                      )}
                      {balanceKnown && <span>光子</span>}
                      <Button
                        variant="ghost"
                        size="xs"
                        className="h-5 w-5 shrink-0 p-0 text-muted-foreground hover:text-foreground"
                        aria-label={`查询 ${a.displayName} 光子余额`}
                        title="查询该账号光子余额"
                        disabled={busyAction === `bal:${a.id}`}
                        onClick={() => refreshOneBalance(a)}
                      >
                        <RefreshCw
                          className={cn(
                            "h-3.5 w-3.5",
                            busyAction === `bal:${a.id}` && "animate-spin"
                          )}
                        />
                      </Button>
                    </div>
                    <div className="mt-0.5 text-[11px] text-muted-foreground">
                      {balanceKnown ? (
                        <>
                          组织 {formatNum(a.orgBalance)} · 有效 {formatNum(a.effectiveBalance)}
                          {a.balanceEstimated && <span className="text-foreground">（估算）</span>}
                          <br />
                          更新于 {formatTime(a.balanceUpdatedAt)}
                          {a.balanceEstimated && a.balanceEstimatedAt && (
                            <>
                              <br />
                              估算于 {formatTime(a.balanceEstimatedAt)}
                            </>
                          )}
                        </>
                      ) : (
                        "点击刷新图标查询"
                      )}
                    </div>
                  </TableCell>
                  <TableCell>
                    <div>
                      {a.healthStatus === "expired" || a.expiresInSec <= 0 ? (
                        <Badge variant="err">已过期</Badge>
                      ) : a.healthStatus === "insufficient" || a.healthStatus === "cooldown" ? (
                        <Badge variant="warn">冷却/余额不足</Badge>
                      ) : (
                        <Badge variant="ok">在线</Badge>
                      )}
                    </div>
                    <div className="mt-1 text-[11px] text-muted-foreground tabular-nums">
                      {daysLeft}
                    </div>
                  </TableCell>
                  <TableCell>
                    <div className="flex items-center gap-2">
                      <Switch
                        checked={a.checkinEnabled}
                        onCheckedChange={(checked) => toggleCheckin(a, checked)}
                        aria-label="启用每日随机签到"
                      />
                      {sc.doneToday ? (
                        <Badge variant="ok">已签到</Badge>
                      ) : a.checkinEnabled ? (
                        <Badge variant="info">待执行</Badge>
                      ) : (
                        <Badge variant="muted">已暂停</Badge>
                      )}
                    </div>
                    <div className="mt-1 text-[11px] text-muted-foreground tabular-nums">
                      {slotText}
                    </div>
                  </TableCell>
                  <TableCell>
                    <div>
                      {a.poolEnabled ? (
                        <Badge variant="ok">已入池 · {a.weightPercent}%</Badge>
                      ) : (
                        <Badge variant="muted">未入池</Badge>
                      )}
                    </div>
                    <div className="mt-1 text-[11px] text-muted-foreground tabular-nums">
                      {a.activeBindings || 0} 条活跃绑定
                    </div>
                  </TableCell>
                  <TableCell className="text-right">
                    <div className="flex flex-wrap justify-end gap-1">
                      <Button variant="ghost" size="xs" onClick={() => onSelectAccount(a.id)}>
                        任务/资产
                      </Button>
                      <Button
                        variant="outline"
                        size="xs"
                        disabled={
                          busyAction === `run:${a.id}` ||
                          sc.running ||
                          batchRunning ||
                          safeActiveJobs.some(
                            (j) =>
                              j.status === "running" &&
                              j.kind !== "all_accounts" &&
                              j.kind !== "selected_accounts" &&
                              j.accountId === a.id
                          )
                        }
                        onClick={() => runSingleCheckin(a)}
                      >
                        {busyAction === `run:${a.id}` || sc.running ? "签到中..." : "签到"}
                      </Button>
                      <Button variant="ghost" size="xs" onClick={() => renameAccount(a)}>
                        备注
                      </Button>
                      <Button variant="ghost" size="xs" onClick={() => setDeviceAccount(a)}>
                        设备
                      </Button>
                      <Button
                        variant="ghost"
                        size="xs"
                        disabled={busyAction === `tok:${a.id}`}
                        onClick={() => refreshToken(a)}
                      >
                        续期
                      </Button>
                      <Button
                        variant="ghost"
                        size="xs"
                        className="text-destructive hover:text-destructive"
                        onClick={() => deleteAccount(a)}
                      >
                        删除
                      </Button>
                    </div>
                  </TableCell>
                </TableRow>
              )
            })
          )}
        </TableBody>
      </Table>

      <AccountImportDialog
        open={importOpen}
        onOpenChange={setImportOpen}
        onImported={onRefreshAll}
      />
      <AccountExportDialog
        open={exportOpen}
        onOpenChange={setExportOpen}
        selectedIds={selectedAccounts.map((a) => a.id)}
        accountCount={accounts.length}
      />
      <AccountDeviceProfileDialog
        account={deviceAccount}
        open={deviceAccount !== null}
        onOpenChange={(open) => {
          if (!open) setDeviceAccount(null)
        }}
        onSaved={onRefreshAll}
      />
    </Card>
  )
}
