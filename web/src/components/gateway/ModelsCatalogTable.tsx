import { useState } from "react"
import { toast } from "sonner"
import { Info, Pencil, RefreshCw } from "lucide-react"
import { apiRequest } from "@/lib/api"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Card, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import {
  AlertBox,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table"
import type { SciXModelItem } from "@/types/console"

/** Token budgets keep exact values below 1000 so small auxiliary models stay readable. */
function formatTokenBudget(v?: number): string {
  if (!v) return "--"
  return v >= 1000 ? `${Math.round(v / 1000)}K` : String(v)
}

interface ModelsCatalogTableProps {
  models: SciXModelItem[]
  catalogError?: string
  loggedIn: boolean
  selectedAccountId: string
  modelEnabled?: Record<string, boolean>
  modelAliases?: Record<string, string> | null
  modelCatalogTag?: string
  desktopLabel?: string
  onRefreshCatalog: () => Promise<void>
  onToggleModel: (modelId: string, enabled: boolean) => Promise<void>
  onSetModelAlias: (modelId: string, alias: string) => Promise<void>
  onPickModel: (modelId: string) => void
}

export function isClientHiddenModel(m: SciXModelItem): boolean {
  return !m.hidden && m.presentation?.visible === false
}

export function isGatewayModelEnabled(
  m: SciXModelItem,
  modelEnabled?: Record<string, boolean>
): boolean {
  const key = m.id.toLowerCase()
  if (modelEnabled && Object.prototype.hasOwnProperty.call(modelEnabled, key)) {
    return !!modelEnabled[key]
  }
  return !isClientHiddenModel(m)
}

export function ModelsCatalogTable({
  models,
  catalogError,
  loggedIn,
  selectedAccountId,
  modelEnabled,
  modelAliases,
  modelCatalogTag,
  desktopLabel,
  onRefreshCatalog,
  onToggleModel,
  onSetModelAlias,
  onPickModel,
}: ModelsCatalogTableProps) {
  const [refreshing, setRefreshing] = useState(false)
  const [preflightId, setPreflightId] = useState("")
  const [togglingId, setTogglingId] = useState("")
  const [aliasModel, setAliasModel] = useState<SciXModelItem | null>(null)
  const [aliasDraft, setAliasDraft] = useState("")
  const [savingAlias, setSavingAlias] = useState(false)

  function aliasOf(modelId: string): string {
    const key = modelId.trim().toLowerCase().replace(/^scix\//, "")
    return modelAliases?.[key]?.trim() || ""
  }

  function openAliasDialog(m: SciXModelItem) {
    if (savingAlias) return
    setAliasModel(m)
    setAliasDraft(aliasOf(m.id))
  }

  async function saveAlias(modelId: string, alias: string) {
    // Go counts runes, so count code points here instead of relying on maxLength (UTF-16).
    if (Array.from(alias).length > 64) {
      toast.error("映射名不能超过 64 个字符")
      return
    }
    setSavingAlias(true)
    try {
      // The parent reports failures itself; swallow here so a rejected save never turns
      // into an unhandled promise rejection and the dialog stays open for a retry.
      await onSetModelAlias(modelId, alias)
      setAliasModel(null)
    } catch {
      /* handled by the parent toast */
    } finally {
      setSavingAlias(false)
    }
  }

  async function handleToggle(modelId: string, enabled: boolean) {
    setTogglingId(modelId)
    try {
      await onToggleModel(modelId, enabled)
    } finally {
      setTogglingId("")
    }
  }

  async function refreshModels() {
    setRefreshing(true)
    try {
      await apiRequest("/api/gateway/models/refresh", { method: "POST" })
      toast.success("已刷新 Bohrium SciX 模型目录")
      await onRefreshCatalog()
    } catch (err) {
      toast.error("刷新失败: " + (err instanceof Error ? err.message : ""))
    } finally {
      setRefreshing(false)
    }
  }

  async function runPreflight(modelId: string) {
    setPreflightId(modelId)
    try {
      const res = await apiRequest<{
        allowed?: boolean
        reason?: string
        accountName?: string
      }>("/api/gateway/preflight", {
        method: "POST",
        body: JSON.stringify({ model: modelId, accountId: selectedAccountId }),
      })
      const who = res.accountName ? `[${res.accountName}] ` : ""
      if (res.allowed) {
        toast.success(`${who}模型 ${modelId} 额度预检通过 (allowed=true)`)
      } else {
        toast.warning(`${who}模型 ${modelId} 预检拒绝: ${res.reason || "额度不足"}`)
      }
    } catch (err) {
      toast.error("预检失败: " + (err instanceof Error ? err.message : ""))
    } finally {
      setPreflightId("")
    }
  }

  return (
    <Card>
      <CardHeader>
        <div>
          <div className="flex flex-wrap items-center gap-2">
            <CardTitle>Bohrium SciX 模型目录</CardTitle>
            {/* The catalog tag comes from the active desktop profile: a version
                switch changes the model set upstream resolves. */}
            <Badge variant="mono">{modelCatalogTag || "shrimp-brain-v2"}</Badge>
            {desktopLabel ? <Badge variant="muted">{desktopLabel}</Badge> : null}
          </div>
          <CardDescription>
            实时同步 Bohrium 客户端模型列表；勾选的模型将通过标准 OpenAI <code>/v1/models</code>{" "}
            暴露并允许调用（<code>standard</code>/<code>advanced</code> 与客户端一致默认{" "}
            <code>hidden</code> 禁用，<code>vision</code>/<code>title</code>/<code>summary</code>{" "}
            默认启用）。点击模型 ID 右侧的铅笔图标可为该模型设置对外映射名：映射名会成为{" "}
            <code>/v1/models</code> 里的 model id 并可直接调用，向 upstream 仍请求原 ID。
          </CardDescription>
        </div>
        <Button variant="outline" size="sm" disabled={refreshing} onClick={refreshModels}>
          <RefreshCw className={`h-3.5 w-3.5 ${refreshing ? "animate-spin" : ""}`} />
          刷新模型目录
        </Button>
      </CardHeader>

      {catalogError && (
        <div className="px-5 pt-4">
          <AlertBox variant="err">{catalogError}</AlertBox>
        </div>
      )}

      <Table>
        <TableHeader>
          <TableRow>
            <TableHead className="w-16">启用</TableHead>
            <TableHead>模型 ID / 名称</TableHead>
            <TableHead>原生上游协议</TableHead>
            <TableHead>上下文 / 最大输出</TableHead>
            <TableHead>模态与推理</TableHead>
            <TableHead>倍率</TableHead>
            <TableHead className="text-right">操作</TableHead>
          </TableRow>
        </TableHeader>
        <TableBody>
          {models.length === 0 ? (
            <TableRow>
              <TableCell colSpan={7} className="py-6 text-center text-muted-foreground">
                {loggedIn
                  ? "暂无模型数据，请点击「刷新模型目录」"
                  : "请先添加玻尔账号，即可拉取 SciX 模型目录"}
              </TableCell>
            </TableRow>
          ) : (
            models.map((m) => {
              const nativeApi = m.api === "chat_completions" ? "chat_completions" : "responses"
              const displayName = m.presentation?.name || m.name || m.id
              const desc = m.presentation?.description || ""
              const ctxK = formatTokenBudget(m.context_window)
              const outK = formatTokenBudget(m.max_output_tokens)
              const mods = (m.input || ["text"]).join(", ")
              const effs = (m.reasoning_efforts || []).join("/")
              const defEff = m.reasoning_effort || ""
              const mult = m.presentation?.usageMultiplier
                ? `${m.presentation.usageMultiplier}x`
                : "--"
              const clientHidden = isClientHiddenModel(m)
              const enabled = isGatewayModelEnabled(m, modelEnabled)
              const modelAlias = aliasOf(m.id)

              return (
                <TableRow key={m.id} className={!enabled ? "opacity-60" : undefined}>
                  <TableCell>
                    <input
                      type="checkbox"
                      className="h-4 w-4 cursor-pointer accent-foreground"
                      checked={enabled}
                      disabled={togglingId === m.id}
                      onChange={(e) => void handleToggle(m.id, e.target.checked)}
                      aria-label={`启用模型 ${m.id}`}
                    />
                  </TableCell>
                  <TableCell>
                    <div className="flex flex-wrap items-center gap-1.5">
                      {modelAlias ? (
                        <span className="inline-flex items-center gap-0.5">
                          <code className="rounded bg-amber-500/10 px-1.5 py-0.5 text-[11px] font-medium text-amber-700 dark:text-amber-400">
                            {modelAlias}
                          </code>
                          <span
                            title={`原模型 ID：${m.id}（向 upstream 始终请求该 ID）`}
                            aria-label={`原模型 ID ${m.id}，向 upstream 始终请求该 ID`}
                            tabIndex={0}
                            className="inline-flex cursor-help rounded text-muted-foreground focus-visible:outline focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring"
                          >
                            <Info className="h-3 w-3" />
                          </span>
                        </span>
                      ) : (
                        <code className="rounded bg-muted px-1.5 py-0.5 text-[11px]">{m.id}</code>
                      )}
                      <Button
                        variant="ghost"
                        size="icon"
                        className="h-5 w-5"
                        title={modelAlias ? "修改模型 ID 映射" : "设置模型 ID 映射"}
                        aria-label={`设置模型 ${m.id} 的 ID 映射`}
                        disabled={savingAlias}
                        onClick={() => openAliasDialog(m)}
                      >
                        <Pencil className="h-3 w-3" />
                      </Button>
                      <strong className="font-semibold">{displayName}</strong>
                      {m.presentation?.default && <Badge variant="mono">default</Badge>}
                      {m.hidden && <Badge variant="mono">internal</Badge>}
                      {clientHidden && <Badge variant="mono">hidden</Badge>}
                      {!enabled && <Badge variant="muted">已禁用</Badge>}
                    </div>
                    {desc && <div className="mt-0.5 text-[11px] text-muted-foreground">{desc}</div>}
                  </TableCell>
                  <TableCell>
                    <Badge variant="mono">{nativeApi}</Badge>
                  </TableCell>
                  <TableCell className="tabular-nums">
                    {ctxK} / {outK}
                  </TableCell>
                  <TableCell>
                    <div>{mods}</div>
                    {effs && (
                      <div className="mt-0.5 text-[11px] text-muted-foreground">
                        effort: {effs}
                        {defEff ? ` (默认 ${defEff})` : ""}
                      </div>
                    )}
                  </TableCell>
                  <TableCell className="tabular-nums">{mult}</TableCell>
                  <TableCell className="text-right">
                    <div className="flex justify-end gap-1.5">
                      <Button
                        variant="ghost"
                        size="xs"
                        disabled={preflightId === m.id}
                        onClick={() => runPreflight(m.id)}
                      >
                        预检
                      </Button>
                      <Button
                        variant="outline"
                        size="xs"
                        disabled={!enabled}
                        title={!enabled ? "启用该模型后可调试" : undefined}
                        onClick={() => onPickModel(m.id)}
                      >
                        调试
                      </Button>
                    </div>
                  </TableCell>
                </TableRow>
              )
            })
          )}
        </TableBody>
      </Table>

      <Dialog
        open={aliasModel !== null}
        onOpenChange={(open) => {
          if (!open && !savingAlias) setAliasModel(null)
        }}
      >
        <DialogContent>
          <DialogHeader>
            <DialogTitle>设置模型 ID 映射</DialogTitle>
            <DialogDescription>
              映射名会成为 <code>/v1/models</code> 对外暴露的 model id，并可直接用于{" "}
              <code>/v1/*</code> 请求；向 upstream 始终请求原模型 ID。留空即不启用映射。
            </DialogDescription>
          </DialogHeader>
          <div className="space-y-3">
            <div className="rounded-lg border bg-muted/40 px-3 py-2 text-xs">
              原模型 ID：<code className="font-medium">{aliasModel?.id}</code>
            </div>
            <div className="space-y-1.5">
              <label className="text-xs font-medium" htmlFor="model-alias-input">
                映射后的模型 ID
              </label>
              <Input
                id="model-alias-input"
                value={aliasDraft}
                placeholder={aliasModel?.id}
                autoFocus
                disabled={savingAlias}
                onChange={(e) => setAliasDraft(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === "Enter" && aliasModel && !savingAlias) {
                    void saveAlias(aliasModel.id, aliasDraft.trim())
                  }
                }}
              />
              <p className="text-[11px] text-muted-foreground">
                最长 64 个字符，不能包含空白字符或 <code>/ \ ? # %</code>；不能与已有模型 ID、模型名称或其它映射名重复。
              </p>
            </div>
            <div className="flex justify-end gap-2">
              {aliasOf(aliasModel?.id || "") !== "" && (
                <Button
                  variant="ghost"
                  size="sm"
                  disabled={savingAlias}
                  onClick={() => aliasModel && void saveAlias(aliasModel.id, "")}
                >
                  清除映射
                </Button>
              )}
              <Button
                variant="outline"
                size="sm"
                disabled={savingAlias}
                onClick={() => setAliasModel(null)}
              >
                取消
              </Button>
              <Button
                size="sm"
                disabled={savingAlias}
                onClick={() => aliasModel && void saveAlias(aliasModel.id, aliasDraft.trim())}
              >
                {savingAlias ? "保存中…" : "保存映射"}
              </Button>
            </div>
          </div>
        </DialogContent>
      </Dialog>
    </Card>
  )
}
