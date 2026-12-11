import { Moon, Plus, LogOut, Sun } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Badge } from "@/components/ui/badge"
import { cn } from "@/lib/utils"
import {
  sidebarAccountDetail,
  sidebarAccountHeadline,
} from "@/lib/accountLoadState"
import { formatSidebarVersion, rawSidebarVersion } from "@/lib/versionDisplay"
import type { AccountOverviewSummary, ConsoleTab } from "@/types/console"

interface ConsoleSidebarProps {
  version: string
  activeTab: ConsoleTab
  onSelectTab: (tab: ConsoleTab) => void
  summary?: AccountOverviewSummary
  accountCount: number
  /** False until the first /api/overview response arrives; a null snapshot is not an empty one. */
  accountsLoaded: boolean
  theme: "light" | "dark"
  onToggleTheme: () => void
  onOpenLogin: () => void
  onAdminLogout: () => void
}

const NAV_GROUPS: Array<{
  label: string
  items: Array<{ id: ConsoleTab; index: string; title: string }>
}> = [
  {
    label: "工作台",
    items: [
      { id: "overview", index: "01", title: "多账号与签到" },
      { id: "assets", index: "02", title: "积分与容量" },
      { id: "gateway", index: "03", title: "OpenAI 路由池" },
      { id: "apiKeys", index: "04", title: "API Key 管理" },
      { id: "analytics", index: "05", title: "OpenAI 数据看板" },
    ],
  },
  {
    label: "可观测性",
    items: [
      { id: "logs", index: "06", title: "执行日志" },
      { id: "recon", index: "07", title: "前端 Recon" },
    ],
  },
  {
    label: "系统",
    items: [{ id: "settings", index: "08", title: "定时与设置" }],
  },
]

export function ConsoleSidebar({
  version,
  activeTab,
  onSelectTab,
  summary,
  accountCount,
  accountsLoaded,
  theme,
  onToggleTheme,
  onOpenLogin,
  onAdminLogout,
}: ConsoleSidebarProps) {
  const totalAcc = summary?.totalAccounts ?? accountCount
  const onlineAcc = summary?.onlineAccounts ?? 0
  const poolAcc = summary?.poolAccounts ?? 0
  // Until the local snapshot resolves, the sidebar must not announce a count it has
  // not read yet: "0 账号" reads as a fact about the account store, not as loading.
  const effectiveTotal = accountsLoaded ? totalAcc : 0
  const isOnline = accountsLoaded && effectiveTotal > 0 && onlineAcc > 0
  const headline = sidebarAccountHeadline(effectiveTotal, onlineAcc, accountsLoaded)
  const detail = sidebarAccountDetail(effectiveTotal, onlineAcc, poolAcc, accountsLoaded)

  return (
    <aside className="flex w-full flex-col border-b bg-card md:w-60 md:shrink-0 md:border-b-0 md:border-r md:sticky md:top-0 md:h-screen">
      <div className="flex items-center justify-between gap-2 border-b px-4 py-3.5">
        <div className="flex shrink-0 items-center gap-2.5">
          <span className="h-2.5 w-2.5 shrink-0 rounded-xs bg-foreground" aria-hidden="true" />
          <span className="text-sm font-semibold tracking-tight">Bohrium Auto</span>
        </div>
        {/* A release tag fits the rail; a bare ci build label is shortened and keeps
            its full value in the tooltip, so the badge never widens the sidebar. */}
        <Badge variant="mono" className="min-w-0 max-w-[120px]" title={rawSidebarVersion(version)}>
          <span className="truncate">{formatSidebarVersion(version)}</span>
        </Badge>
      </div>

      <nav className="flex-1 space-y-5 overflow-y-auto px-3 py-4" aria-label="主导航">
        {NAV_GROUPS.map((group) => (
          <div key={group.label}>
            <div className="mb-1.5 px-2.5 text-[11px] font-medium text-muted-foreground">
              {group.label}
            </div>
            <div className="space-y-0.5">
              {group.items.map((item) => {
                const active = activeTab === item.id
                return (
                  <button
                    key={item.id}
                    type="button"
                    onClick={() => onSelectTab(item.id)}
                    className={cn(
                      "flex w-full items-center gap-2.5 rounded-md px-2.5 py-2 text-left text-xs font-medium transition-colors cursor-pointer",
                      active
                        ? "bg-primary text-primary-foreground"
                        : "text-muted-foreground hover:bg-accent hover:text-foreground"
                    )}
                  >
                    <span
                      className={cn(
                        "font-mono text-[10px]",
                        active ? "opacity-80" : "opacity-60"
                      )}
                    >
                      {item.index}
                    </span>
                    <span>{item.title}</span>
                  </button>
                )
              })}
            </div>
          </div>
        ))}
      </nav>

      <div className="border-t p-3 space-y-2.5">
        <div
          className={cn(
            "rounded-md border px-3 py-2.5 text-xs",
            isOnline
              ? "border-emerald-500/30 bg-emerald-500/8"
              : "border-border bg-muted/40"
          )}
        >
          <div className="flex items-center gap-2 font-medium">
            <span
              className={cn(
                "h-2 w-2 rounded-full",
                isOnline ? "bg-emerald-500" : "bg-muted-foreground/50"
              )}
            />
            <span>
              {headline}
            </span>
          </div>
          <div className="mt-1 text-[11px] text-muted-foreground">
            {detail}
          </div>
        </div>

        <Button size="xs" className="w-full" onClick={onOpenLogin}>
          <Plus className="h-3.5 w-3.5" />
          添加 / 登录账号
        </Button>

        <div className="grid grid-cols-2 gap-1.5">
          <Button variant="ghost" size="xs" onClick={onToggleTheme} title="切换明暗主题">
            {theme === "dark" ? (
              <>
                <Sun className="h-3.5 w-3.5" />
                浅色
              </>
            ) : (
              <>
                <Moon className="h-3.5 w-3.5" />
                暗色
              </>
            )}
          </Button>
          <Button variant="ghost" size="xs" onClick={onAdminLogout}>
            <LogOut className="h-3.5 w-3.5" />
            退出
          </Button>
        </div>
      </div>
    </aside>
  )
}
