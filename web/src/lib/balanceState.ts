import type { AccountSummaryView } from "@/types/console"

/**
 * hasBalanceSnapshot reports whether an account has ever been queried for a photon
 * balance. Balances are only fetched on explicit request now, so an account that has
 * never been queried carries a zero-value timestamp that must read as "not queried"
 * rather than "0 photons".
 *
 * Go's zero time.Time serialises as 0001-01-01T00:00:00Z, which Date.parse maps to a
 * large negative number, so a strictly positive parse result means a real snapshot.
 */
export function hasBalanceSnapshot(account: Pick<AccountSummaryView, "balanceUpdatedAt">): boolean {
  const raw = account.balanceUpdatedAt
  if (!raw) return false
  const parsed = Date.parse(raw)
  return Number.isFinite(parsed) && parsed > 0
}
