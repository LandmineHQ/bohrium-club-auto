import assert from "node:assert/strict"
import test from "node:test"
import { OFFICIAL_LOGIN_URL } from "./officialLoginUrl.ts"

test("official login entry carries only the language parameter", () => {
  const url = new URL(OFFICIAL_LOGIN_URL)
  assert.equal(url.origin, "https://platform.bohrium.com")
  assert.equal(url.pathname, "/login")
  assert.equal(url.hash, "")
  assert.deepEqual([...url.searchParams], [["lang", "en-us"]])
})

test("official login entry drops tracking parameters", () => {
  const url = new URL(OFFICIAL_LOGIN_URL)
  for (const name of ["business", "channel", "client_capabilities"]) {
    assert.equal(url.searchParams.has(name), false, `${name} must not be appended`)
  }
})
