import { useCallback, useEffect, useState } from "react"
import { Toaster, toast } from "sonner"
import { apiRequest, setUnauthorizedHandler } from "@/lib/api"
import { loadAccountDetail, refreshAccountBalance, type AccountDetailResponse } from "@/lib/accountDetails"
import { ConsoleSidebar } from "@/components/layout/ConsoleSidebar"
import { WorkspaceHeader } from "@/components/layout/WorkspaceHeader"
import { AdminLoginGate } from "@/components/auth/AdminLoginGate"
import { AccountLoginDialog } from "@/components/auth/AccountLoginDialog"
import { OverviewTab } from "@/components/overview/OverviewTab"
import { AssetsTab } from "@/components/assets/AssetsTab"
import { GatewayTab } from "@/components/gateway/GatewayTab"
import { KeyManagementTab } from "@/components/gateway/KeyManagementTab"
import { AnalyticsTab } from "@/components/analytics/AnalyticsTab"
import { LogsTab } from "@/components/logs/LogsTab"
import { ReconTab } from "@/components/recon/ReconTab"
import { SettingsTab } from "@/components/settings/SettingsTab"
import type {
  AccountOverviewSummary,
  AccountSummaryView,
  ConsoleTab,
  GatewayStatusResponse,
  OverviewResponse,
  ReconStatusResponse,
  SettingsPayload,
} from "@/types/console"

export function App() {
  const [authState, setAuthState] = useState<"loading" | "authed" | "unauthed">("loading")
  const [version, setVersion] = useState("dev")
  const [theme, setTheme] = useState<"light" | "dark">(() => {
    try {
      return localStorage.getItem("brm_console_theme") === "dark" ? "dark" : "light"
    } catch {
      return "light"
    }
  })

  const [activeTab, setActiveTab] = useState<ConsoleTab>("overview")
  const [selectedAccountId, setSelectedAccountId] = useState("")
  const [loginDialogOpen, setLoginDialogOpen] = useState(false)

  const [overview, setOverview] = useState<OverviewResponse | null>(null)
  const [accountDetail, setAccountDetail] = useState<AccountDetailResponse | null>(null)
  const [accountDetailLoading, setAccountDetailLoading] = useState(false)
  const [gateway, setGateway] = useState<GatewayStatusResponse | null>(null)
  const [settings, setSettings] = useState<SettingsPayload | null>(null)
  const [reconStatus, setReconStatus] = useState<ReconStatusResponse | null>(null)

  useEffect(() => {
    const root = document.documentElement
    root.classList.toggle("dark", theme === "dark")
    try {
      localStorage.setItem("brm_console_theme", theme)
    } catch {
      // ignore
    }
  }, [theme])

  useEffect(() => {
    setUnauthorizedHandler(() => setAuthState("unauthed"))
    return () => setUnauthorizedHandler(null)
  }, [])

  const loadOverview = useCallback(
    async (accountIdOverride?: string) => {
      try {
        const target = accountIdOverride !== undefined ? accountIdOverride : selectedAccountId
        const qs = target ? `?accountId=${encodeURIComponent(target)}` : ""
        const data = await apiRequest<OverviewResponse>(`/api/overview${qs}`)
        setOverview(data)
        if (data.version) setVersion(data.version)
        if (data.selectedAccountId) setSelectedAccountId(data.selectedAccountId)
      } catch (err) {
        toast.error("加载总览失败: " + (err instanceof Error ? err.message : ""))
      }
    },
    [selectedAccountId]
  )

  const loadGateway = useCallback(async () => {
    try {
      const data = await apiRequest<GatewayStatusResponse>("/api/gateway/status")
      setGateway(data)
    } catch (err) {
      toast.error("加载 OpenAI 网关状态失败: " + (err instanceof Error ? err.message : ""))
    }
  }, [])

  /**
   * loadDetail queries one account's session, daily tasks, live assets and client-login
   * benefit. The overview endpoint answers from SQLite snapshots only, so this is the
   * single path that reaches upstream for account-scoped data, and it runs only when the
   * operator asks for that account.
   */
  const loadDetail = useCallback(async (accountId: string) => {
    if (!accountId) {
      setAccountDetail(null)
      return
    }
    setAccountDetailLoading(true)
    try {
      const data = await loadAccountDetail(accountId)
      setAccountDetail(data)
    } catch (err) {
      setAccountDetail(null)
      toast.error("加载账号详情失败: " + (err instanceof Error ? err.message : ""))
    } finally {
      setAccountDetailLoading(false)
    }
  }, [])

  /**
   * mergeAccountSummary replaces a single refreshed account row in place, in both the
   * overview list and the gateway pool list, so a per-account balance query updates just
   * that row instead of rebuilding the page or re-reading every account.
   */
  const mergeAccountSummary = useCallback(
    (account?: AccountSummaryView, summary?: AccountOverviewSummary) => {
      if (!account) return
      setOverview((prev) => {
        if (!prev) return prev
        return {
          ...prev,
          accounts: (prev.accounts || []).map((row) => (row.id === account.id ? account : row)),
          accountSummary: summary || prev.accountSummary,
        }
      })
      setGateway((prev) => {
        if (!prev) return prev
        const mergedAccounts = (prev.accounts || []).map((row) =>
          row.id === account.id ? account : row
        )
        // Pool weights are computed server-side, so a refreshed row also changes the
        // pooled share. Recompute the same max(0, photon+org) proportions locally so the
        // drag-and-drop board reflects the new snapshot without a second round trip.
        const pooled = (prev.pool?.pooled || []).map((member) => {
          if (member.accountId !== account.id) return member
          return {
            ...member,
            photonBalance: account.photonBalance,
            orgBalance: account.orgBalance,
            effectiveBalance: account.effectiveBalance,
            balanceUpdatedAt: account.balanceUpdatedAt,
            balanceEstimated: account.balanceEstimated,
            balanceEstimatedAt: account.balanceEstimatedAt,
          }
        })
        const total = pooled.reduce(
          (sum, member) => sum + Math.max(0, Number(member.effectiveBalance || 0)),
          0
        )
        const reweighted = pooled.map((member) => ({
          ...member,
          weightPercent:
            total > 0
              ? (Math.max(0, Number(member.effectiveBalance || 0)) / total) * 100
              : 0,
        }))
        const rebuildPool = prev.pool
          ? { ...prev.pool, pooled: reweighted, totalEffectiveBalance: total }
          : prev.pool
        return {
          ...prev,
          accounts: mergedAccounts,
          accountSummary: summary || prev.accountSummary,
          pool: rebuildPool,
        }
      })
    },
    []
  )

  const handleRefreshAccountBalance = useCallback(
    async (accountId: string) => {
      const updated = await refreshAccountBalance(accountId)
      mergeAccountSummary(updated)
    },
    [mergeAccountSummary]
  )

  const loadSettings = useCallback(async () => {
    try {
      const res = await apiRequest<{ data: SettingsPayload }>("/api/settings")
      setSettings(res.data)
    } catch (err) {
      toast.error("读取配置失败: " + (err instanceof Error ? err.message : ""))
    }
  }, [])

  const loadRecon = useCallback(async () => {
    try {
      const data = await apiRequest<ReconStatusResponse>("/api/recon/status")
      setReconStatus(data)
    } catch {
      // ignore
    }
  }, [])

  const bootstrapAll = useCallback(
    async (focusId?: string) => {
      await Promise.all([loadOverview(focusId), loadGateway(), loadSettings(), loadRecon()])
    },
    [loadOverview, loadGateway, loadSettings, loadRecon]
  )

  useEffect(() => {
    const hasRunningJob =
      Boolean(overview?.scheduler?.running) ||
      (overview?.activeJobs?.some((j) => j.status === "running") ?? false)
    if (authState !== "authed" || activeTab !== "overview" || !hasRunningJob) {
      return
    }
    const timer = window.setInterval(() => {
      void loadOverview()
      // The focused account's task list also changes while a job runs; this stays scoped
      // to the one account the operator opened.
      void loadDetail(selectedAccountId)
    }, 3000)
    return () => window.clearInterval(timer)
  }, [
    authState,
    activeTab,
    overview?.scheduler?.running,
    overview?.activeJobs,
    loadOverview,
    loadDetail,
    selectedAccountId,
  ])

  useEffect(() => {
    ;(async () => {
      try {
        const st = await apiRequest<{ authenticated?: boolean; version?: string }>(
          "/api/auth/status"
        )
        if (st.version) setVersion(st.version)
        if (st.authenticated) {
          setAuthState("authed")
          await bootstrapAll("")
        } else {
          setAuthState("unauthed")
        }
      } catch {
        setAuthState("unauthed")
      }
    })()
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])

  async function handleSelectAccount(id: string) {
    setSelectedAccountId(id)
    // Selecting an account reads its snapshot and, on demand, queries that one account's
    // tasks/assets upstream. No other account is touched.
    await Promise.all([loadOverview(id), loadDetail(id)])
  }

  async function handleAdminLogout() {
    await apiRequest("/api/auth/logout", { method: "POST" }).catch(() => {})
    setAuthState("unauthed")
  }

  return (
    <>
      <Toaster position="top-right" richColors theme={theme} />

      {authState === "loading" ? (
        <div className="flex min-h-screen items-center justify-center bg-background text-xs text-muted-foreground">
          正在加载控制台...
        </div>
      ) : authState === "unauthed" ? (
        <AdminLoginGate
          onAuthenticated={async () => {
            setAuthState("authed")
            await bootstrapAll("")
          }}
        />
      ) : (
        <div className="flex min-h-screen flex-col md:flex-row bg-background text-foreground">
          <ConsoleSidebar
            version={version}
            activeTab={activeTab}
            onSelectTab={(tab) => {
              setActiveTab(tab)
              if (tab === "gateway" || tab === "apiKeys") void loadGateway()
            }}
            summary={overview?.accountSummary}
            accountCount={overview?.accounts?.length || 0}
            accountsLoaded={overview !== null}
            theme={theme}
            onToggleTheme={() => setTheme((t) => (t === "dark" ? "light" : "dark"))}
            onOpenLogin={() => setLoginDialogOpen(true)}
            onAdminLogout={handleAdminLogout}
          />

          <div className="flex min-w-0 flex-1 flex-col">
            <WorkspaceHeader
              activeTab={activeTab}
              taskDate={accountDetail?.tasks?.taskDate}
              scheduler={overview?.scheduler}
              desktop={settings?.desktop ?? overview?.desktop}
              onOpenSettings={() => setActiveTab("settings")}
            />

            <main className="mx-auto w-full max-w-7xl flex-1 p-5">
              {activeTab === "overview" && (
                <OverviewTab
                  data={overview}
                  accountsLoaded={overview !== null}
                  selectedAccountId={selectedAccountId}
                  onSelectAccount={handleSelectAccount}
                  onOpenLogin={() => setLoginDialogOpen(true)}
                  onRefreshAll={async () => {
                    await Promise.all([loadOverview(), loadGateway()])
                  }}
                  detail={accountDetail}
                  detailLoading={accountDetailLoading}
                  onRefreshDetail={async () => {
                    await loadDetail(selectedAccountId)
                  }}
                  onRefreshBalance={handleRefreshAccountBalance}
                />
              )}

              {activeTab === "assets" && (
                <AssetsTab
                  accounts={overview?.accounts || []}
                  accountsLoaded={overview !== null}
                  selectedAccountId={selectedAccountId}
                  onSelectAccount={handleSelectAccount}
                  detail={accountDetail}
                  detailLoading={accountDetailLoading}
                  onRefresh={async () => {
                    await loadDetail(selectedAccountId)
                  }}
                />
              )}

              {activeTab === "gateway" && (
                <GatewayTab
                  data={gateway}
                  accountsLoaded={gateway !== null}
                  onRefresh={loadGateway}
                  onRefreshAll={async () => {
                    await Promise.all([loadOverview(), loadGateway()])
                  }}
                  onRefreshBalance={handleRefreshAccountBalance}
                />
              )}

              {activeTab === "apiKeys" && (
                <KeyManagementTab data={gateway} onRefresh={loadGateway} />
              )}

              {activeTab === "analytics" && (
                <AnalyticsTab active={activeTab === "analytics"} onRetentionUpdated={loadGateway} />
              )}

              {activeTab === "logs" && (
                <LogsTab
                  accounts={overview?.accounts || []}
                  initialLogs={overview?.logs || []}
                  active={activeTab === "logs"}
                />
              )}

              {activeTab === "recon" && (
                <ReconTab
                  status={reconStatus}
                  onRefresh={loadRecon}
                  desktop={settings?.desktop ?? overview?.desktop}
                  onDesktopChecked={async () => {
                    await Promise.all([loadSettings(), loadOverview()])
                  }}
                />
              )}

              {activeTab === "settings" && (
                <SettingsTab
                  settings={settings}
                  onSaved={async () => {
                    await Promise.all([loadSettings(), loadOverview(), loadGateway()])
                  }}
                />
              )}
            </main>
          </div>

          <AccountLoginDialog
            open={loginDialogOpen}
            onOpenChange={setLoginDialogOpen}
            onSuccess={async (accId) => {
              if (accId) setSelectedAccountId(accId)
              await Promise.all([loadOverview(accId), loadGateway()])
              if (accId) await loadDetail(accId)
            }}
          />
        </div>
      )}
    </>
  )
}
