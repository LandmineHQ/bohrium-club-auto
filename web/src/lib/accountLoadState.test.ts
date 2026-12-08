import assert from "node:assert/strict"
import test from "node:test"
import {
  ACCOUNTS_LOADING_LABEL,
  accountQueueLabel,
  accountSelectPlaceholder,
  accountsCountLabel,
  sidebarAccountDetail,
  sidebarAccountHeadline,
} from "./accountLoadState.ts"

test("an unresolved snapshot never renders as zero accounts", () => {
  assert.equal(accountQueueLabel(0, false), ACCOUNTS_LOADING_LABEL)
  assert.equal(accountsCountLabel(0, false), "—")
  assert.equal(accountSelectPlaceholder(0, false), ACCOUNTS_LOADING_LABEL)
  assert.equal(sidebarAccountHeadline(0, 0, false), ACCOUNTS_LOADING_LABEL)
  assert.equal(sidebarAccountDetail(0, 0, 0, false), "正在读取本地账号快照")
})

test("an unresolved snapshot keeps loading even when a stale count is present", () => {
  assert.equal(accountQueueLabel(2, false), ACCOUNTS_LOADING_LABEL)
  assert.equal(sidebarAccountHeadline(2, 2, false), ACCOUNTS_LOADING_LABEL)
})

test("a resolved empty snapshot is the only state that says no accounts are bound", () => {
  assert.equal(accountQueueLabel(0, true), "0 账号")
  assert.equal(accountSelectPlaceholder(0, true), "暂无账号")
  assert.equal(sidebarAccountHeadline(0, 0, true), "尚未绑定账号")
  assert.equal(sidebarAccountDetail(0, 0, 0, true), "支持多账号管理与混合路由")
})

test("a resolved snapshot counts accounts and reports pool state", () => {
  assert.equal(accountQueueLabel(2, true), "2 账号")
  assert.equal(accountSelectPlaceholder(2, true), "未选择账号")
  assert.equal(accountsCountLabel(2, true), "2")
  assert.equal(sidebarAccountHeadline(2, 2, true), "已托管 2 个账号")
  assert.equal(sidebarAccountDetail(2, 2, 1, true), "在线 2 · OpenAI 池 1 个")
  assert.equal(sidebarAccountHeadline(2, 0, true), "2 个账号需续登")
  assert.equal(sidebarAccountDetail(2, 0, 2, true), "请刷新 Token 或重新登录")
})
