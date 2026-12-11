// The sidebar version badge reports what the running service was published as.
// A release archive and the runtime image carry a VERSION file, so the server
// reports a release tag (e.g. v0.0.1-beta32); a build without one falls back to
// the ci-<full SHA> build label, which is too wide for the sidebar rail.
const CI_BUILD_VERSION = /^ci-([0-9a-f]{12,})$/i
const SHORT_COMMIT_LENGTH = 7

/** rawSidebarVersion is the untruncated value, used as the badge tooltip. */
export function rawSidebarVersion(version?: string): string {
  const trimmed = (version ?? "").trim()
  return trimmed || "dev"
}

/**
 * formatSidebarVersion keeps a release tag intact and shortens a bare build hash
 * to seven characters plus its `ci-` prefix, so the badge stays inside the
 * 240px sidebar rail without hiding which build is running.
 */
export function formatSidebarVersion(version?: string): string {
  const raw = rawSidebarVersion(version)
  const match = CI_BUILD_VERSION.exec(raw)
  if (match) return `ci-${match[1].slice(0, SHORT_COMMIT_LENGTH)}`
  return raw
}
