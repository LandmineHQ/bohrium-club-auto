import { apiRequest } from "@/lib/api"
import type {
  AccountSummaryView,
  ClientLoginBenefitStatus,
  DailyTasksResponse,
  PointsAndCapacity,
} from "@/types/console"

/**
 * GET /api/accounts/{id}/detail payload. The overview endpoint answers from SQLite
 * snapshots only, so this is the single place where the console asks upstream for one
 * account's session, daily tasks, live assets and client-login benefit status.
 */
export interface AccountDetailResponse {
  ok: boolean
  account?: AccountSummaryView
  tasks?: DailyTasksResponse | null
  tasksError?: string
  assets?: PointsAndCapacity | null
  assetsError?: string
  clientBenefit?: ClientLoginBenefitStatus | null
  clientBenefitError?: string
}

/** loadAccountDetail queries one account on demand; an empty id issues no request. */
export async function loadAccountDetail(accountId: string): Promise<AccountDetailResponse> {
  const id = (accountId || "").trim()
  if (!id) return { ok: false }
  return apiRequest<AccountDetailResponse>(`/api/accounts/${encodeURIComponent(id)}/detail`)
}

/**
 * refreshAccountBalance asks the backend to query live photons for exactly one account.
 * The handler returns the whole account list, so the caller picks out the row it asked
 * for and merges it in place instead of replacing the page.
 */
export async function refreshAccountBalance(accountId: string): Promise<AccountSummaryView | undefined> {
  const id = (accountId || "").trim()
  if (!id) return undefined
  const res = await apiRequest<{ ok?: boolean; accounts?: AccountSummaryView[] }>(
    `/api/accounts/${encodeURIComponent(id)}/refresh-balance`,
    { method: "POST" }
  )
  return (res.accounts || []).find((a) => a.id === id)
}
