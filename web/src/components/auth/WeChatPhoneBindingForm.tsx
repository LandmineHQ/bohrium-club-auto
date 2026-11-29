import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/primitives"

interface WeChatPhoneBindingFormProps {
  target: string
  countryCode: string
  code: string
  secondsLeft: number
  cooldown: number
  sending: boolean
  submitting: boolean
  busy: boolean
  message: string
  onTargetChange: (value: string) => void
  onCountryCodeChange: (value: string) => void
  onCodeChange: (value: string) => void
  onSendCode: () => void
  onSubmit: () => void
}

export function WeChatPhoneBindingForm({
  target,
  countryCode,
  code,
  secondsLeft,
  cooldown,
  sending,
  submitting,
  busy,
  message,
  onTargetChange,
  onCountryCodeChange,
  onCodeChange,
  onSendCode,
  onSubmit,
}: WeChatPhoneBindingFormProps) {
  const expired = secondsLeft <= 0
  return (
    <form
      className="space-y-3 rounded-lg border bg-muted/20 p-4"
      onSubmit={(event) => {
        event.preventDefault()
        if (!busy && !expired) onSubmit()
      }}
    >
      <div className="space-y-1">
        <h4 className="text-sm font-medium">验证手机号并完成微信绑定</h4>
        <p className="text-xs leading-relaxed text-muted-foreground">
          微信已确认，需要验证手机号才能完成本次登录。点击获取验证码后，请手动完成人机图形验证。
        </p>
        <p className="text-xs tabular-nums text-muted-foreground">
          {expired
            ? "绑定会话已过期，请重新扫码"
            : `本次绑定剩余 ${Math.floor(secondsLeft / 60)} 分 ${secondsLeft % 60} 秒`}
        </p>
      </div>
      <div className="grid grid-cols-[5.5rem_1fr] gap-2">
        <div className="space-y-1.5">
          <Label htmlFor="wechat-binding-country-code">国家区号</Label>
          <Input
            id="wechat-binding-country-code"
            value={countryCode}
            onChange={(event) => onCountryCodeChange(event.target.value)}
            inputMode="numeric"
            autoComplete="tel-country-code"
            placeholder="86"
            disabled={busy || expired}
          />
        </div>
        <div className="space-y-1.5">
          <Label htmlFor="wechat-binding-phone">手机号</Label>
          <Input
            id="wechat-binding-phone"
            value={target}
            onChange={(event) => onTargetChange(event.target.value)}
            type="tel"
            autoComplete="tel-national"
            placeholder="请输入要绑定的手机号"
            disabled={busy || expired}
            required
          />
        </div>
      </div>
      <div className="space-y-1.5">
        <Label htmlFor="wechat-binding-code">短信验证码</Label>
        <div className="flex gap-2">
          <Input
            id="wechat-binding-code"
            value={code}
            onChange={(event) => onCodeChange(event.target.value)}
            inputMode="numeric"
            autoComplete="one-time-code"
            placeholder="输入短信验证码"
            disabled={busy || expired}
            required
          />
          <Button
            type="button"
            variant="outline"
            onClick={onSendCode}
            disabled={busy || expired || cooldown > 0 || !target.trim()}
            className="shrink-0 tabular-nums"
          >
            {sending ? "验证中..." : cooldown > 0 ? `${cooldown}s 后重发` : "获取验证码"}
          </Button>
        </div>
      </div>
      {message && <p className="text-xs text-muted-foreground" role="status">{message}</p>}
      <p className="text-xs leading-relaxed text-muted-foreground">
        若提示手机号已绑定其他账号，请使用对应手机号登录，或先在玻尔官方页面处理绑定关系。
      </p>
      <div className="flex justify-end">
        <Button type="submit" disabled={busy || expired || !target.trim() || !code.trim()}>
          {submitting ? "正在完成绑定..." : "验证并完成微信登录"}
        </Button>
      </div>
    </form>
  )
}
