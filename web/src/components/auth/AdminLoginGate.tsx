import { useState, type FormEvent } from "react"
import { apiRequest } from "@/lib/api"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { AlertBox } from "@/components/ui/table"

export function AdminLoginGate({ onAuthenticated }: { onAuthenticated: () => Promise<void> }) {
  const [password, setPassword] = useState("")
  const [error, setError] = useState("")
  const [submitting, setSubmitting] = useState(false)

  async function handleSubmit(e: FormEvent) {
    e.preventDefault()
    if (!password) return
    setError("")
    setSubmitting(true)
    try {
      await apiRequest("/api/auth/login", {
        method: "POST",
        body: JSON.stringify({ password }),
      })
      setPassword("")
      await onAuthenticated()
    } catch (err) {
      setError(err instanceof Error ? err.message : "验证失败")
    } finally {
      setSubmitting(false)
    }
  }

  return (
    <div className="flex min-h-screen items-center justify-center bg-background p-4">
      <form
        onSubmit={handleSubmit}
        className="w-full max-w-xs rounded-xl border bg-card p-4 shadow-sm"
      >
        <h1 className="sr-only">控制台</h1>
        <Input
          type="password"
          name="password"
          value={password}
          onChange={(e) => setPassword(e.target.value)}
          placeholder="密码"
          aria-label="密码"
          autoComplete="current-password"
          autoFocus
          required
          className="h-10"
        />

        {error && (
          <div role="alert" className="mt-3">
            <AlertBox variant="err">{error}</AlertBox>
          </div>
        )}

        <Button type="submit" className="mt-3 h-10 w-full" disabled={submitting}>
          {submitting ? "验证中..." : "进入控制台"}
        </Button>
      </form>
    </div>
  )
}
