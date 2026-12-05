import { useEffect, useRef, useState } from "react"
import { toast } from "sonner"
import { AlertCircle, Check, Copy, FileUp, Loader2, RotateCcw } from "lucide-react"
import { apiRequest } from "@/lib/api"
import { copyClipboard, cn, formatTime } from "@/lib/utils"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog"
import { Textarea } from "@/components/ui/input"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table"
import type { AccountTransferPreviewItem, AccountTransferPreviewResponse } from "@/types/console"

interface AccountImportDialogProps {
  open: boolean
  onOpenChange: (open: boolean) => void
  onImported: () => Promise<void>
}

interface ImportRowResult {
  index: number
  label: string
  success: boolean
  isNew: boolean
  displayName?: string
  error?: string
}

interface ImportResponse {
  importedCount?: number
  failedCount?: number
  results?: ImportRowResult[]
}

const IMPORT_PLACEHOLDER = `备注,Token
主力账号,eyJhbGciOiJIUzI1NiJ9.payload.signature
备用账号,eyJhbGciOiJIUzI1NiJ9.other.signature`

export function AccountImportDialog({ open, onOpenChange, onImported }: AccountImportDialogProps) {
  const [text, setText] = useState("")
  const [frozenText, setFrozenText] = useState("")
  const [preview, setPreview] = useState<AccountTransferPreviewResponse | null>(null)
  const [result, setResult] = useState<ImportResponse | null>(null)
  const [loading, setLoading] = useState(false)
  const [importing, setImporting] = useState(false)
  const requestSeq = useRef(0)
  const importingRef = useRef(false)

  useEffect(() => {
    if (!open) {
      requestSeq.current += 1
      importingRef.current = false
      setText("")
      setFrozenText("")
      setPreview(null)
      setResult(null)
      setLoading(false)
      setImporting(false)
    }
  }, [open])

  function handleOpenChange(next: boolean) {
    if (!next && importingRef.current) return
    if (!next) {
      requestSeq.current += 1
      importingRef.current = false
      setLoading(false)
      setImporting(false)
    }
    onOpenChange(next)
  }

  async function requestPreview() {
    const payload = text
    if (importingRef.current) return
    if (!payload.trim()) {
      toast.warning("请先粘贴 CSV 文本")
      return
    }
    const seq = ++requestSeq.current
    setLoading(true)
    setResult(null)
    setPreview(null)
    try {
      const res = await apiRequest<AccountTransferPreviewResponse>("/api/accounts/import/preview", {
        method: "POST",
        body: JSON.stringify({ text: payload }),
      })
      if (seq !== requestSeq.current) return
      setPreview(res)
      setFrozenText(payload)
      if ((res.validCount || 0) === 0) {
        toast.warning("未解析到可导入的账号，请根据提示修正后重试")
      }
    } catch (err) {
      if (seq !== requestSeq.current) return
      toast.error("解析失败: " + (err instanceof Error ? err.message : ""))
    } finally {
      if (seq === requestSeq.current) setLoading(false)
    }
  }

  function backToEdit() {
    if (importingRef.current) return
    requestSeq.current += 1
    importingRef.current = false
    setPreview(null)
    setFrozenText("")
    setResult(null)
    setLoading(false)
    setImporting(false)
  }

  async function confirmImport() {
    if (importingRef.current || !preview || preview.validCount <= 0) return
    importingRef.current = true
    setImporting(true)
    const seq = ++requestSeq.current
    try {
      const res = await apiRequest<ImportResponse>("/api/accounts/import", {
        method: "POST",
        body: JSON.stringify({ text: frozenText }),
      })
      if (seq !== requestSeq.current) return
      setPreview(null)
      setResult(res)
      const imported = res.importedCount || 0
      const failed = res.failedCount || 0
      if (imported > 0) {
        toast.success(
          failed > 0
            ? `已导入 ${imported} 个账号，${failed} 条失败`
            : `已导入 ${imported} 个账号（默认未入路由池）`
        )
        try {
          await onImported()
        } catch (refreshErr) {
          if (seq === requestSeq.current) {
            toast.warning(
              "账号已写入，但刷新列表失败: " +
                (refreshErr instanceof Error ? refreshErr.message : "")
            )
          }
        }
        if (seq !== requestSeq.current) return
      } else {
        toast.error(failed > 0 ? `导入失败：${failed} 条记录未成功` : "没有账号被导入")
      }
      if (failed === 0) {
        // Release the guard before asking the parent to close, so the close is not ignored.
        importingRef.current = false
        setImporting(false)
        handleOpenChange(false)
      }
    } catch (err) {
      if (seq !== requestSeq.current) return
      toast.error("导入失败: " + (err instanceof Error ? err.message : ""))
    } finally {
      if (seq === requestSeq.current) {
        importingRef.current = false
        setImporting(false)
      }
    }
  }

  const results = result?.results || []
  const failedResults = results.filter((r) => !r.success)

  return (
    <Dialog open={open} onOpenChange={handleOpenChange}>
      <DialogContent className="w-[min(94vw,980px)]">
        <DialogHeader>
          <DialogTitle>批量导入账号（CSV）</DialogTitle>
          <DialogDescription>
            粘贴两列 CSV（<code className="rounded bg-muted px-1">备注,Token</code>），可带表头；空备注将沿用昵称或已有备注。先解析预览账号资料，再次确认后才写入 SQLite；新账号默认不进入路由池。
          </DialogDescription>
        </DialogHeader>

        {!preview && !result && (
          <div className="space-y-3">
            <Textarea
              rows={9}
              value={text}
              spellCheck={false}
              className="font-mono text-[11px] leading-relaxed"
              placeholder={IMPORT_PLACEHOLDER}
              aria-label="批量导入 CSV 文本"
              onChange={(e) => setText(e.target.value)}
            />
            <div className="flex flex-wrap items-center justify-between gap-2">
              <p className="text-[11px] text-muted-foreground">
                支持 UTF-8 BOM、Windows 换行与引号转义；单次最多 200 条，文本上限 1 MiB。完整 Token 不会被回传或写日志。
              </p>
              <div className="flex gap-2">
                <Button variant="outline" onClick={() => handleOpenChange(false)}>
                  取消
                </Button>
                <Button onClick={requestPreview} disabled={loading || !text.trim()}>
                  {loading ? <Loader2 className="h-3.5 w-3.5 animate-spin" /> : <FileUp className="h-3.5 w-3.5" />}
                  {loading ? "解析并获取账号信息..." : "解析并获取账号信息"}
                </Button>
              </div>
            </div>
          </div>
        )}

        {preview && !result && (
          <div className="space-y-3">
            <div className="flex flex-wrap items-center gap-2 text-xs">
              <Badge variant="ok">可导入 {preview.validCount}</Badge>
              <Badge variant={preview.errorCount > 0 ? "err" : "muted"}>
                失败 {preview.errorCount}
              </Badge>
              <span className="text-muted-foreground">
                预览阶段按 Token 解析 UID 并查询昵称/有效期，尚未写入数据库，也未绑定社区。
              </span>
            </div>
            <div className="max-h-[42vh] overflow-y-auto rounded-md border">
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead className="w-12">#</TableHead>
                    <TableHead>备注 / 昵称</TableHead>
                    <TableHead>UID / 组织</TableHead>
                    <TableHead>有效期</TableHead>
                    <TableHead>状态</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {preview.items.map((item) => (
                    <PreviewRow key={`${item.index}-${item.userId || "err"}`} item={item} />
                  ))}
                </TableBody>
              </Table>
            </div>
            <div className="flex flex-wrap items-center justify-between gap-2">
              <Button variant="ghost" size="sm" onClick={backToEdit} disabled={importing}>
                <RotateCcw className="h-3.5 w-3.5" />
                返回修改
              </Button>
              <div className="flex gap-2">
                <Button variant="outline" onClick={() => handleOpenChange(false)} disabled={importing}>
                  取消
                </Button>
                <Button onClick={confirmImport} disabled={importing || preview.validCount <= 0}>
                  {importing ? <Loader2 className="h-3.5 w-3.5 animate-spin" /> : <FileUp className="h-3.5 w-3.5" />}
                  {importing ? "正在导入..." : `确认导入 ${preview.validCount} 个账号`}
                </Button>
              </div>
            </div>
          </div>
        )}

        {result && (
          <div className="space-y-3">
            <div className="flex flex-wrap items-center gap-2 text-xs">
              <Badge variant="ok">成功 {result.importedCount || 0}</Badge>
              <Badge variant={failedResults.length > 0 ? "err" : "muted"}>
                失败 {result.failedCount || 0}
              </Badge>
              <span className="text-muted-foreground">
                已写入的账号可在面板中继续操作；失败行不会写入数据库，可修正 CSV 后重新解析。
              </span>
            </div>
            <div className="max-h-[42vh] overflow-y-auto rounded-md border">
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead className="w-12">#</TableHead>
                    <TableHead>备注</TableHead>
                    <TableHead>结果</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {results.map((item) => (
                    <TableRow key={`${item.index}-${item.label}`}>
                      <TableCell className="tabular-nums">{item.index}</TableCell>
                      <TableCell>{item.displayName || item.label || "--"}</TableCell>
                      <TableCell>
                        {item.success ? (
                          <Badge variant={item.isNew ? "ok" : "info"}>
                            {item.isNew ? "新增成功" : "已更新凭据"}
                          </Badge>
                        ) : (
                          <span className="text-destructive">{item.error || "导入失败"}</span>
                        )}
                      </TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            </div>
            <div className="flex flex-wrap justify-end gap-2">
              <Button variant="ghost" onClick={backToEdit}>
                <RotateCcw className="h-3.5 w-3.5" />
                重新导入
              </Button>
              <Button onClick={() => handleOpenChange(false)}>关闭</Button>
            </div>
          </div>
        )}
      </DialogContent>
    </Dialog>
  )
}

function PreviewRow({ item }: { item: AccountTransferPreviewItem }) {
  const isError = !item.valid
  return (
    <TableRow className={cn(isError && "bg-destructive/5")}>
      <TableCell className="tabular-nums text-muted-foreground">{item.index}</TableCell>
      <TableCell>
        <div className="flex flex-wrap items-center gap-1.5">
          <strong className="font-medium">{item.label || "--"}</strong>
          {item.existing && item.valid && <Badge variant="info">将更新</Badge>}
        </div>
        {item.nickname && item.nickname !== item.label && (
          <div className="mt-0.5 text-[11px] text-muted-foreground">昵称 {item.nickname}</div>
        )}
        {item.effectiveLabel && item.effectiveLabel !== item.label && (
          <div className="mt-0.5 text-[11px] text-muted-foreground">
            显示为 {item.effectiveLabel}
          </div>
        )}
      </TableCell>
      <TableCell className="tabular-nums text-[11px] text-muted-foreground">
        {item.userId ? `UID ${item.userId}` : "--"}
        {item.orgId ? ` · 组织 ${item.orgId}` : ""}
      </TableCell>
      <TableCell className="whitespace-nowrap text-[11px] text-muted-foreground">
        {item.expiresAt ? formatTime(item.expiresAt) : "--"}
      </TableCell>
      <TableCell>
        {isError ? (
          <span className="inline-flex items-start gap-1 text-[11px] text-destructive">
            <AlertCircle className="mt-0.5 h-3 w-3 shrink-0" />
            {item.error || "无法导入"}
          </span>
        ) : (
          <Badge variant={item.existing ? "info" : "ok"}>
            {item.existing ? "更新已有账号" : "新增账号"}
          </Badge>
        )}
      </TableCell>
    </TableRow>
  )
}

interface AccountExportDialogProps {
  open: boolean
  onOpenChange: (open: boolean) => void
  selectedIds: string[]
  accountCount: number
}

export function AccountExportDialog({
  open,
  onOpenChange,
  selectedIds,
  accountCount,
}: AccountExportDialogProps) {
  const [csv, setCsv] = useState("")
  const [count, setCount] = useState(0)
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState("")
  const [copied, setCopied] = useState(false)
  const requestSeq = useRef(0)
  const selectedKey = selectedIds.join("\n")

  useEffect(() => {
    if (!open) {
      requestSeq.current += 1
      setCsv("")
      setCount(0)
      setError("")
      setCopied(false)
      setLoading(false)
      return
    }
    const seq = ++requestSeq.current
    setLoading(true)
    setError("")
    setCopied(false)
    setCsv("")
    apiRequest<{ count?: number; csv?: string }>("/api/accounts/export", {
      method: "POST",
      body: JSON.stringify({ accountIds: selectedIds }),
    })
      .then((res) => {
        if (seq !== requestSeq.current) return
        setCsv(res.csv || "")
        setCount(res.count || 0)
      })
      .catch((err) => {
        if (seq !== requestSeq.current) return
        setError(err instanceof Error ? err.message : "导出失败")
      })
      .finally(() => {
        if (seq === requestSeq.current) setLoading(false)
      })
    // selectedKey captures the selection content; the array identity changes on every render.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, selectedKey])

  async function copyCsv() {
    if (!csv) return
    const ok = await copyClipboard(csv)
    if (ok) {
      setCopied(true)
      window.setTimeout(() => setCopied(false), 2000)
      toast.success(`已复制 ${count} 个账号的 CSV`)
    } else {
      toast.error("复制失败，请手动选择文本后复制")
    }
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="w-[min(94vw,860px)]">
        <DialogHeader>
          <DialogTitle>导出账号（CSV）</DialogTitle>
          <DialogDescription>
            {selectedIds.length > 0
              ? `仅导出已勾选的 ${selectedIds.length} 个账号，包含完整 Token，请妥善保管。`
              : `未勾选账号，将导出全部 ${accountCount} 个账号，包含完整 Token，请妥善保管。`}
          </DialogDescription>
        </DialogHeader>

        {loading ? (
          <div className="flex items-center justify-center gap-2 rounded-md border border-dashed py-16 text-xs text-muted-foreground">
            <Loader2 className="h-4 w-4 animate-spin" />
            正在生成 CSV...
          </div>
        ) : error ? (
          <div className="space-y-3">
            <div className="flex items-start gap-2 rounded-md border border-destructive/30 bg-destructive/5 px-3 py-2.5 text-xs text-destructive">
              <AlertCircle className="mt-0.5 h-3.5 w-3.5 shrink-0" />
              导出失败：{error}
            </div>
            <div className="flex justify-end gap-2">
              <Button variant="outline" onClick={() => onOpenChange(false)}>
                关闭
              </Button>
            </div>
          </div>
        ) : (
          <div className="space-y-3">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div className="flex flex-wrap items-center gap-2">
                <Badge variant="mono">{count} 个账号</Badge>
                <Badge variant="warn">含完整凭据</Badge>
                <span className="text-[11px] text-muted-foreground">
                  首行为固定表头 <code className="rounded bg-muted px-1">备注,Token</code>，可直接用于批量导入。
                </span>
              </div>
              <Button size="sm" onClick={copyCsv} disabled={!csv} aria-label="复制 CSV">
                {copied ? <Check className="h-3.5 w-3.5" /> : <Copy className="h-3.5 w-3.5" />}
                {copied ? "已复制" : "复制 CSV"}
              </Button>
            </div>
            <textarea
              readOnly
              value={csv}
              rows={16}
              spellCheck={false}
              aria-label="导出的账号 CSV"
              className="w-full resize-y rounded-md border border-input bg-muted/30 px-3 py-2 font-mono text-[11px] leading-relaxed text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
              onFocus={(e) => e.currentTarget.select()}
            />
            <p className="text-[11px] text-muted-foreground">
              导出的 Token 等同于账号登录凭据；关闭弹窗后内容会被清除，请勿粘贴到不受信任的位置。
            </p>
            <div className="flex justify-end">
              <Button variant="outline" onClick={() => onOpenChange(false)}>
                关闭
              </Button>
            </div>
          </div>
        )}
      </DialogContent>
    </Dialog>
  )
}
