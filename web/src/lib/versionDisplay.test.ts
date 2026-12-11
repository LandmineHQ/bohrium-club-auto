import assert from "node:assert/strict"
import test from "node:test"
import { formatSidebarVersion, rawSidebarVersion } from "./versionDisplay.ts"

test("a release tag renders unchanged", () => {
  assert.equal(formatSidebarVersion("v0.0.1-beta32"), "v0.0.1-beta32")
  assert.equal(rawSidebarVersion("v0.0.1-beta32"), "v0.0.1-beta32")
})

test("a full ci build hash is shortened but stays identifiable", () => {
  const full = "ci-0123456789abcdef0123456789abcdef01234567"
  assert.equal(formatSidebarVersion(full), "ci-0123456")
  assert.equal(rawSidebarVersion(full), full, "the tooltip keeps the full build label")
})

test("an already short ci hash is left as it is", () => {
  assert.equal(formatSidebarVersion("ci-abc1234"), "ci-abc1234")
})

test("a hash-looking build label in upper case is still shortened", () => {
  assert.equal(formatSidebarVersion("ci-ABCDEF1234567890"), "ci-ABCDEF1")
})

test("blank, missing and unstamped versions fall back to dev", () => {
  assert.equal(formatSidebarVersion(undefined), "dev")
  assert.equal(formatSidebarVersion(""), "dev")
  assert.equal(formatSidebarVersion("   "), "dev")
  assert.equal(rawSidebarVersion(undefined), "dev")
})

test("surrounding whitespace never reaches the badge", () => {
  assert.equal(formatSidebarVersion("  v0.0.1-beta32  "), "v0.0.1-beta32")
  assert.equal(rawSidebarVersion("  v0.0.1-beta32  "), "v0.0.1-beta32")
})

test("a value that only resembles a build label renders verbatim", () => {
  for (const value of ["ci-", "ci-abc", "ci-0123456", "release-ci-0123456789abcdef"]) {
    assert.equal(formatSidebarVersion(value), value)
  }
})
