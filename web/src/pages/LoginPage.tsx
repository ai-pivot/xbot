/**
 * LoginPage — VSCode-style centered login card (dark background).
 *
 * Username + password (with show/hide toggle). On success, redirects back to
 * the original page (location.state.from) or root. If `!inviteOnly`, shows a
 * register link. Error messages shown inline below the form.
 */
import { useState, type FormEvent } from 'react'
import { Link, useLocation, useNavigate } from 'react-router-dom'
import { Eye, EyeOff, Loader2, Sparkles } from 'lucide-react'

import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { useAuth } from '@/hooks/useAuth'
import { useI18n } from '@/providers/i18n'

export function LoginPage() {
  const { t } = useI18n()
  const { login, inviteOnly, bootstrap } = useAuth()
  const navigate = useNavigate()
  const location = useLocation()

  const from = (location.state as { from?: { pathname: string } } | null)?.from?.pathname ?? '/'

  const [username, setUsername] = useState('')
  const [password, setPassword] = useState('')
  const [showPassword, setShowPassword] = useState(false)
  const [submitting, setSubmitting] = useState(false)
  const [error, setError] = useState('')

  const handleSubmit = async (e: FormEvent) => {
    e.preventDefault()
    setError('')

    if (!username.trim()) {
      setError(t('auth.usernameRequired'))
      return
    }
    if (!password) {
      setError(t('auth.passwordRequired'))
      return
    }

    setSubmitting(true)
    const ok = await login(username.trim(), password)
    setSubmitting(false)

    if (ok) {
      navigate(from, { replace: true })
    } else {
      setError(t('auth.loginFailed'))
    }
  }

  return (
    <div className="relative flex h-dvh w-full items-center justify-center overflow-hidden bg-bg-primary px-4">
      <div
        aria-hidden
        className="welcome-ambient-glow pointer-events-none absolute -top-28 left-1/2 h-[380px] w-[680px] max-w-[95vw] -translate-x-1/2 rounded-full blur-3xl"
      />
      <div className="relative z-10 w-full max-w-sm rounded-2xl border border-border bg-bg-elevated/92 p-8 shadow-[var(--shadow-elevated)] backdrop-blur-xl">
        {/* Header */}
        <div className="mb-6 text-center">
          <div
            className="mx-auto mb-3.5 flex size-11 items-center justify-center rounded-2xl border border-accent/25 shadow-[var(--shadow-sm)]"
            style={{
              background:
                'linear-gradient(145deg, color-mix(in srgb, var(--accent) 18%, var(--bg-elevated)) 0%, color-mix(in srgb, var(--accent) 6%, var(--bg-secondary)) 100%)',
            }}
          >
            <Sparkles className="size-5 text-accent" />
          </div>
          <h1 className="text-2xl font-semibold tracking-tight text-text-primary">{t('auth.loginTitle')}</h1>
          <p className="mt-1 text-sm text-muted-foreground">{t('auth.loginSubtitle')}</p>
        </div>

        <form onSubmit={handleSubmit} className="flex flex-col gap-4">
          {/* Username */}
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="login-username">{t('auth.username')}</Label>
            <Input
              id="login-username"
              type="text"
              autoComplete="username"
              autoFocus
              value={username}
              onChange={(e) => setUsername(e.target.value)}
              placeholder={t('auth.usernamePlaceholder')}
              disabled={submitting}
            />
          </div>

          {/* Password */}
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="login-password">{t('auth.password')}</Label>
            <div className="relative">
              <Input
                id="login-password"
                type={showPassword ? 'text' : 'password'}
                autoComplete="current-password"
                value={password}
                onChange={(e) => setPassword(e.target.value)}
                placeholder={t('auth.passwordPlaceholder')}
                disabled={submitting}
                className="pr-9"
              />
              <button
                type="button"
                aria-label={showPassword ? 'Hide password' : 'Show password'}
                onClick={() => setShowPassword((s) => !s)}
                className="absolute right-2 top-1/2 -translate-y-1/2 text-muted-foreground transition-colors hover:text-text-primary"
                tabIndex={-1}
              >
                {showPassword ? <EyeOff className="size-4" /> : <Eye className="size-4" />}
              </button>
            </div>
          </div>

          {/* Error */}
          {error ? (
            <p className="text-sm text-destructive">{error}</p>
          ) : null}

          {/* Submit */}
          <Button type="submit" disabled={submitting} className="w-full">
            {submitting ? (
              <>
                <Loader2 className="size-4 animate-spin" />
                {t('common.loading')}
              </>
            ) : (
              t('auth.loginButton')
            )}
          </Button>
        </form>

        {/* Register link — visible when registration is open, or when the
            first-user bootstrap is active (invite-only + empty account table:
            the "register" entry is the operator-account wizard). */}
        {!inviteOnly || bootstrap ? (
          <div className="mt-6 text-center text-sm text-muted-foreground">
            <p>
              {t('auth.noAccount')}{' '}
              <Link
                to="/register"
                className="font-medium text-accent underline-offset-4 hover:underline"
              >
                {bootstrap ? t('auth.createAdmin') : t('auth.register')}
              </Link>
            </p>
            {/* Bootstrap: make it obvious this is a one-time setup, not an
                open registration endpoint. */}
            {bootstrap ? (
              <p data-testid="login-bootstrap-hint" className="mt-1.5 text-xs">
                {t('auth.bootstrapBadge')}
              </p>
            ) : null}
          </div>
        ) : null}
      </div>
    </div>
  )
}
