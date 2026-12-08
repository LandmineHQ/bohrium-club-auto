/** The single loading label every account-dependent surface shares. */
export const ACCOUNTS_LOADING_LABEL = "加载账号…"

/**
 * accountQueueLabel describes the account count badge in the account table header.
 * An unresolved overview (accountsLoaded === false) is not the same fact as a
 * resolved overview that really contains zero accounts, so the loading state must
 * never render as "0 账号".
 */
export function accountQueueLabel(count: number, accountsLoaded: boolean): string {
  if (!accountsLoaded) return ACCOUNTS_LOADING_LABEL
  return `${count} 账号`
}

/**
 * accountSelectPlaceholder is the option shown in an empty account <select>.
 * Until the snapshot resolves it must read as loading, not as "no accounts".
 */
export function accountSelectPlaceholder(count: number, accountsLoaded: boolean): string {
  if (!accountsLoaded) return ACCOUNTS_LOADING_LABEL
  return count > 0 ? "未选择账号" : "暂无账号"
}

/**
 * sidebarAccountHeadline is the account status line in the console sidebar.
 * It returns a neutral loading state until the local snapshot has been read.
 */
export function sidebarAccountHeadline(
  total: number,
  online: number,
  accountsLoaded: boolean
): string {
  if (!accountsLoaded) return ACCOUNTS_LOADING_LABEL
  if (total <= 0) return "尚未绑定账号"
  return online > 0 ? `已托管 ${total} 个账号` : `${total} 个账号需续登`
}

/** sidebarAccountDetail is the secondary line under the sidebar headline. */
export function sidebarAccountDetail(
  total: number,
  online: number,
  pool: number,
  accountsLoaded: boolean
): string {
  if (!accountsLoaded) return "正在读取本地账号快照"
  if (total <= 0) return "支持多账号管理与混合路由"
  return online > 0 ? `在线 ${online} · OpenAI 池 ${pool} 个` : "请刷新 Token 或重新登录"
}

/**
 * accountsCountLabel renders a bare account count for cards and headers.
 * A null snapshot yields an em dash instead of a fabricated zero.
 */
export function accountsCountLabel(count: number, accountsLoaded: boolean): string {
  return accountsLoaded ? String(count) : "—"
}
