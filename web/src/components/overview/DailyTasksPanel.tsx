import { useState } from "react"
import { toast } from "sonner"
import { RefreshCw } from "lucide-react"
import { apiRequest } from "@/lib/api"
import { pollTaskJob, type TaskJobStartResponse } from "@/lib/taskJobs"
import { formatNum } from "@/lib/utils"
import { cn } from "@/lib/utils"
import { accountSelectPlaceholder } from "@/lib/accountLoadState"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Card, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { NativeSelect } from "@/components/ui/input"
import { AlertBox } from "@/components/ui/table"
import type { AccountDetailResponse } from "@/lib/accountDetails"
import type { AccountSummaryView, TaskJob } from "@/types/console"

interface DailyTasksPanelProps {
  accounts: AccountSummaryView[]
  /** False until the local snapshot arrives; unresolved is not the same as empty. */
  accountsLoaded: boolean
  selectedAccountId: string
  onSelectAccount: (id: string) => void
  /** On-demand detail for the focused account; the overview endpoint no longer carries it. */
  detail?: AccountDetailResponse | null
  detailLoading?: boolean
  activeJobs?: TaskJob[] | null
  onRefresh: () => Promise<void>
  onRefreshDetail: () => Promise<void>
}

export function DailyTasksPanel({
  accounts,
  accountsLoaded,
  selectedAccountId,
  onSelectAccount,
  detail,
  detailLoading = false,
  activeJobs = [],
  onRefresh,
  onRefreshDetail,
}: DailyTasksPanelProps) {
  const [busyKey, setBusyKey] = useState("")
  const tasks = detail?.tasks
  const tasksError = detail?.tasksError
  const clientBenefit = detail?.clientBenefit
  const clientBenefitError = detail?.clientBenefitError

  const summaryText = tasks
    ? `${tasks.completedCount}/${Math.max(0, tasks.totalCount - tasks.skippedCount)} 已完成 · +${formatNum(tasks.earnedPhotons)} 光子`
    : !accountsLoaded
      ? "加载账号中"
      : accounts.length > 0
        ? detailLoading
          ? "加载中"
          : "未加载"
        : "暂无账号"

  const safeActiveJobs = Array.isArray(activeJobs) ? activeJobs : []
  const accountJobs = safeActiveJobs.filter(
    (j) =>
      j.status === "running" &&
      (j.kind === "all_accounts" ||
        j.kind === "selected_accounts" ||
        !j.accountId ||
        j.accountId === selectedAccountId)
  )
  const accountAllRunning =
    busyKey === "run-all" ||
    accountJobs.some(
      (j) =>
        j.kind === "account_all" || j.kind === "all_accounts" || j.kind === "selected_accounts"
    )

  // A task action changes both the account list (photons, schedule) and this account's
  // task list, so both the snapshot view and the on-demand detail are re-read.
  async function refreshAfterAction() {
    await Promise.all([onRefresh(), onRefreshDetail()])
  }

  async function claimAll() {
    if (!selectedAccountId) return toast.warning("请先添加账号")
    setBusyKey("claim-all")
    try {
      const res = await apiRequest<{ data?: { message?: string } }>(
        `/api/accounts/${encodeURIComponent(selectedAccountId)}/tasks/claim-all`,
        { method: "POST" }
      )
      toast.success(res.data?.message || "已一键领取全部每日任务")
      await refreshAfterAction()
    } catch (err) {
      toast.error("一键领取失败: " + (err instanceof Error ? err.message : ""))
    } finally {
      setBusyKey("")
    }
  }

  async function runAll() {
    if (!selectedAccountId) return toast.warning("请先添加账号")
    setBusyKey("run-all")
    try {
      const res = await apiRequest<TaskJobStartResponse>(
        `/api/accounts/${encodeURIComponent(selectedAccountId)}/tasks/run-all`,
        { method: "POST" }
      )
      if (res.async && res.job?.id) {
        const finalJob = await pollTaskJob(res.job.id)
        if (finalJob.status === "failed") {
          toast.error("执行失败: " + (finalJob.error || finalJob.message || "任务失败"))
        } else if (finalJob.accountResult && !finalJob.accountResult.allWebDone) {
          toast.warning(finalJob.message || finalJob.accountResult.summary || "部分任务未完成")
        } else {
          toast.success(finalJob.message || finalJob.accountResult?.summary || "全部任务已执行")
        }
      } else {
        toast.success(res.data?.summary || "全部任务已执行")
      }
      await refreshAfterAction()
    } catch (err) {
      toast.error("执行失败: " + (err instanceof Error ? err.message : ""))
      await refreshAfterAction()
    } finally {
      setBusyKey("")
    }
  }

  async function claimOne(taskKey: string) {
    if (!selectedAccountId) return toast.warning("请先添加账号")
    setBusyKey(`claim:${taskKey}`)
    try {
      const res = await apiRequest<{ data?: { message?: string } }>(
        `/api/accounts/${encodeURIComponent(selectedAccountId)}/tasks/claim`,
        { method: "POST", body: JSON.stringify({ taskKey }) }
      )
      toast.success(res.data?.message || "领取成功")
      await refreshAfterAction()
    } catch (err) {
      toast.error("领取失败: " + (err instanceof Error ? err.message : ""))
    } finally {
      setBusyKey("")
    }
  }

  async function runOne(taskKey: string) {
    if (!selectedAccountId) return toast.warning("请先添加账号")
    setBusyKey(`run:${taskKey}`)
    try {
      const res = await apiRequest<TaskJobStartResponse>(
        `/api/accounts/${encodeURIComponent(selectedAccountId)}/tasks/run`,
        { method: "POST", body: JSON.stringify({ taskKey }) }
      )
      if (res.async && res.job?.id) {
        const finalJob = await pollTaskJob(res.job.id)
        const sr = finalJob.singleResult
        if (finalJob.status === "completed" && sr?.success) {
          toast.success(sr.message || finalJob.message || "任务已执行")
        } else if (finalJob.status === "completed") {
          toast.warning(sr?.message || finalJob.message || "任务已执行")
        } else {
          toast.error("执行失败: " + (finalJob.error || sr?.message || finalJob.message || "未知错误"))
        }
      } else if (res.data?.success) {
        toast.success(res.data?.message || "任务已执行")
      } else {
        toast.warning(res.data?.message || "任务已执行")
      }
      await refreshAfterAction()
    } catch (err) {
      toast.error("执行失败: " + (err instanceof Error ? err.message : ""))
      await refreshAfterAction()
    } finally {
      setBusyKey("")
    }
  }

  return (
    <Card>
      <CardHeader>
        <div>
          <div className="flex flex-wrap items-center gap-2">
            <CardTitle>单账号每日任务详情</CardTitle>
            <NativeSelect
              aria-label="选择聚焦账号"
              value={selectedAccountId}
              onChange={(e) => onSelectAccount(e.target.value)}
            >
              {accounts.length === 0 ? (
                <option value="">{accountSelectPlaceholder(0, accountsLoaded)}</option>
              ) : (
                accounts.map((a) => (
                  <option key={a.id} value={a.id}>
                    {a.displayName} (UID {a.userId}){a.poolEnabled ? " [入池]" : ""}
                  </option>
                ))
              )}
            </NativeSelect>
            <Badge variant="mono">{summaryText}</Badge>
          </div>
          <CardDescription>
            支持全部 4 项每日任务：Web 端 / 文献阅读 / 学术写作走真实产品 API，客户端任务按 Bohrium 桌面端原生协议构造完整 tools 请求并在发起后立即取消。
          </CardDescription>
        </div>

        <div className="flex flex-wrap items-center gap-2">
          <Button
            variant="ghost"
            size="sm"
            disabled={!accountsLoaded || detailLoading}
            onClick={async () => {
              await onRefreshDetail()
              toast.success(detail?.tasksError ? "已重新查询该账号任务" : "已刷新该账号任务")
            }}
          >
            <RefreshCw className={cn("h-3.5 w-3.5", detailLoading && "animate-spin")} />
            {detailLoading ? "加载中..." : "刷新"}
          </Button>
          <Button variant="outline" size="sm" disabled={busyKey === "claim-all"} onClick={claimAll}>
            {busyKey === "claim-all" ? "领取中..." : "一键领取任务"}
          </Button>
          <Button size="sm" disabled={accountAllRunning} onClick={runAll}>
            {accountAllRunning ? "后台执行中..." : "执行该账号任务"}
          </Button>
        </div>
      </CardHeader>

      {tasksError && (
        <div className="px-5 pt-4">
          <AlertBox variant="err">{tasksError}</AlertBox>
        </div>
      )}

      {selectedAccountId && (clientBenefit || clientBenefitError) && (
        <div className="border-b border-border bg-muted/20 px-5 py-3">
          {clientBenefitError ? (
            <AlertBox variant="warn">客户端首登礼包状态查询失败: {clientBenefitError}</AlertBox>
          ) : clientBenefit ? (
            <div className="flex flex-wrap items-start justify-between gap-3">
              <div className="flex items-start gap-3">
                <span className="mt-0.5 rounded bg-amber-500/15 px-1.5 py-0.5 font-mono text-[10px] font-semibold text-amber-700 dark:text-amber-300">
                  一次性
                </span>
                <div>
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="text-xs font-semibold text-foreground">
                      首次登录 Bohrium 客户端礼包
                      {clientBenefit.membership?.level ? `（${clientBenefit.membership.level}）` : ""}
                    </span>
                    {clientBenefit.membership?.expireDate && (
                      <span className="text-[11px] text-muted-foreground tabular-nums">
                        会员到期 {clientBenefit.membership.expireDate}
                      </span>
                    )}
                    {clientBenefit.membership?.photonNumber ? (
                      <span className="text-[11px] text-muted-foreground tabular-nums">
                        光子额度 {formatNum(clientBenefit.membership.photonNumber)}
                      </span>
                    ) : null}
                  </div>
                  <p className="mt-0.5 text-[11px] text-muted-foreground">
                    {clientBenefit.reason ||
                      "该账号仍在首登礼包活动期内，礼包由桌面客户端首次激活时自动发放，本程序仅展示状态"}
                  </p>
                  {clientBenefit.warnings && clientBenefit.warnings.length > 0 && (
                    <p className="mt-0.5 text-[11px] text-amber-700 dark:text-amber-300">
                      {clientBenefit.warnings.join("；")}
                    </p>
                  )}
                </div>
              </div>

              <div>
                {clientBenefit.received ? (
                  <Badge variant="ok">已发放</Badge>
                ) : !clientBenefit.personalAccount ? (
                  <Badge variant="muted">仅个人版</Badge>
                ) : !clientBenefit.grantStateKnown ? (
                  <Badge variant="muted">状态未知</Badge>
                ) : clientBenefit.eligible ? (
                  <Badge variant="warn">活动期内待客户端激活</Badge>
                ) : (
                  <Badge variant="muted">不满足条件</Badge>
                )}
              </div>
            </div>
          ) : null}
        </div>
      )}

      <div className="divide-y divide-border">
        {!tasks || !tasks.tasks || tasks.tasks.length === 0 ? (
          <div className="px-5 py-8 text-center text-xs text-muted-foreground">
            {detailLoading
              ? "正在加载该账号任务…"
              : "选择账号后点击「任务/资产」或「刷新」，加载该账号的每日任务与首登礼包状态。"}
          </div>
        ) : (
          tasks.tasks.map((t, idx) => {
            const num = String(idx + 1).padStart(2, "0")
            const running =
              busyKey === `run:${t.taskKey}` ||
              accountJobs.some(
                (j) =>
                  j.kind === "account_all" ||
                  j.kind === "all_accounts" ||
                  j.kind === "selected_accounts" ||
                  (j.kind === "single_task" &&
                    (j.taskKey === t.taskKey || j.taskKey === t.actionKey))
              )
            const claiming = busyKey === `claim:${t.taskKey}`
            return (
              <div
                key={t.taskKey}
                className="grid grid-cols-1 gap-3 px-5 py-3.5 sm:grid-cols-[1fr_110px_90px_160px] sm:items-center"
              >
                <div className="flex items-start gap-3">
                  <span className="mt-0.5 font-mono text-xs text-muted-foreground">{num}</span>
                  <div>
                    <div className="flex flex-wrap items-center gap-2">
                      <span className="text-xs font-semibold text-foreground">
                        {t.titleZh || t.taskKey}
                      </span>
                      <code className="rounded bg-muted px-1.5 py-0.5 text-[10px] text-muted-foreground">
                        {t.actionKey || t.taskKey}
                      </code>
                    </div>
                    <p className="mt-0.5 text-[11px] text-muted-foreground">
                      {t.descriptionZh || (t.skipped ? t.skipReason : "")}
                    </p>
                  </div>
                </div>

                <div className="text-xs font-semibold tabular-nums text-emerald-700 dark:text-emerald-400">
                  +{formatNum(t.rewardAmount)} 光子
                </div>

                <div>
                  {t.skipped ? (
                    <Badge variant="muted">已跳过</Badge>
                  ) : t.status === 1 ? (
                    <Badge variant="ok">已完成</Badge>
                  ) : t.status === 0 ? (
                    <Badge variant="info">待完成</Badge>
                  ) : t.status === -1 ? (
                    <Badge variant="warn">未领取</Badge>
                  ) : (
                    <Badge variant="muted">{t.statusLabel}</Badge>
                  )}
                </div>

                <div className="flex flex-wrap justify-start gap-1.5 sm:justify-end">
                  {t.skipped ? (
                    <span className="text-[11px] text-muted-foreground">
                      {t.skipReason || "已跳过"}
                    </span>
                  ) : (
                    <>
                      {t.status === -1 && (
                        <Button
                          variant="outline"
                          size="xs"
                          disabled={claiming}
                          onClick={() => claimOne(t.taskKey)}
                        >
                          领取
                        </Button>
                      )}
                      <Button
                        variant={t.status === 1 ? "outline" : "default"}
                        size="xs"
                        disabled={running || t.status === 1}
                        onClick={() => runOne(t.taskKey)}
                      >
                        {running ? "后台执行中..." : t.status === 1 ? "今日已完成" : "手动执行"}
                      </Button>
                    </>
                  )}
                </div>
              </div>
            )
          })
        )}
      </div>
    </Card>
  )
}
