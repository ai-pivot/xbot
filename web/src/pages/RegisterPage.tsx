/**
 * RegisterPage — VSCode-style centered registration card.
 *
 * Username + password + confirm password. Frontend validation: password ≥ 6
 * chars, both passwords match. On success, auto-login + redirect to root.
 * Bottom shows a "login" link.
 *
 * Invite-only semantics:
 *   - invite_only && !bootstrap → the form is REPLACED by an invite-only
 *     notice (direct /register navigation is guarded client-side too; the
 *     server rejects with 403 anyway).
 *   - bootstrap (invite-only + empty account table) → the page is the
 *     FIRST-USER WIZARD ("create the operator account") — the only
 *     registration an invite-only deployment ever accepts.
 */
import { useState, type FormEvent } from 'react'
import { Link, useNavigate } from 'react-router-dom'
import { Eye, EyeOff, Loader2, Lock, ShieldAlert } from 'lucide-react'
import { AntigravityGlyph } from '@/components/brand/AntigravityGlyph'

import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { useAuth } from '@/hooks/useAuth'
import { useI18n } from '@/providers/i18n'

export function RegisterPage() {
  const { t } = useI18n()
  const { register, inviteOnly, bootstrap } = useAuth()
  const navigate = useNavigate()

  const [username, setUsername] = useState('')
  const [password, setPassword] = useState('')
  const [confirmPassword, setConfirmPassword] = useState('')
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
    if (password.length < 6) {
      setError(t('auth.passwordTooShort'))
      return
    }
    if (password !== confirmPassword) {
      setError(t('auth.passwordMismatch'))
      return
    }

    setSubmitting(true)
    const ok = await register(username.trim(), password)
    setSubmitting(false)

    if (ok) {
      navigate('/', { replace: true })
    } else {
      setError(t('auth.registerFailed'))
    }
  }

  // Invite-only and NOT in first-user bootstrap: the form is replaced by a
  // notice (the server 403s anyway — this is the client-side guard).
  if (inviteOnly && !bootstrap) {
    return (
      <div className="relative flex h-dvh w-full items-center justify-center overflow-hidden bg-bg-primary px-4">
        <div
          aria-hidden
          className="welcome-ambient-glow pointer-events-none absolute -top-28 left-1/2 h-[380px] w-[680px] max-w-[95vw] -translate-x-1/2 rounded-full blur-3xl"
        />
        <div className="relative z-10 w-full max-w-sm rounded-2xl border border-border bg-bg-elevated/92 p-8 text-center shadow-[var(--shadow-elevated)] backdrop-blur-xl">
          <ShieldAlert className="mx-auto mb-4 size-10 text-muted-foreground" />
          <h1 className="text-lg font-semibold tracking-tight text-text-primary">{t('auth.inviteOnlyTitle')}</h1>
          <p className="mt-2 text-sm text-muted-foreground">{t('auth.inviteOnlyNotice')}</p>
          <p className="mt-6 text-sm">
            <Link to="/login" className="font-medium text-accent underline-offset-4 hover:underline">
              {t('auth.backToLogin')}
            </Link>
          </p>
        </div>
      </div>
    )
  }

  return (
    <div className="relative flex h-dvh w-full items-center justify-center overflow-hidden bg-bg-primary px-4">
      <div aria-hidden="true" className="xbot-dot-grid pointer-events-none absolute inset-0" />
      <div
        aria-hidden
        className="welcome-ambient-glow pointer-events-none absolute -top-28 left-1/2 h-[380px] w-[680px] max-w-[95vw] -translate-x-1/2 rounded-full blur-3xl"
      />
      <div className="relative z-10 w-full max-w-sm rounded-2xl border border-border-strong/75 bg-bg-elevated/92 p-8 shadow-[var(--shadow-elevated)] backdrop-blur-2xl">
        <div
          aria-hidden="true"
          className="pointer-events-none absolute inset-x-10 top-0 h-px"
          style={{
            background:
              'linear-gradient(90deg, transparent 0%, color-mix(in srgb, var(--accent) 55%, transparent) 50%, transparent 100%)',
          }}
        />
        {/* Header — bootstrap mode shows the first-user wizard wording */}
        <div className="mb-6 text-center">
          <div
            className="mx-auto mb-3.5 flex size-13 items-center justify-center rounded-2xl border border-border-strong/70 bg-bg-secondary/90 shadow-[var(--shadow-md)]"
            style={{
              boxShadow: 'inset 0 1px 0 rgba(255, 255, 255, 0.08), var(--shadow-md)',
            }}
          >
            <AntigravityGlyph size="md" animated />
          </div>
          <h1 className="text-2xl font-semibold tracking-[-0.025em] text-text-primary">{t('auth.registerTitle')}</h1>
          <p className="mt-1 text-sm text-muted-foreground">
            {bootstrap ? t('auth.bootstrapSubtitle') : t('auth.registerSubtitle')}
          </p>
        </div>

        {/* First-user bootstrap: make the one-time-only nature unmistakable.
            Without this the operator (or a curious visitor) has no way to tell
            whether the registration endpoint is open to everyone. */}
        {bootstrap ? (
          <div
            data-testid="bootstrap-notice"
            className="mb-5 flex gap-2.5 rounded-md border px-3 py-2.5 text-xs leading-relaxed"
            style={{
              borderColor: 'color-mix(in srgb, var(--accent) 35%, transparent)',
              background: 'color-mix(in srgb, var(--accent) 10%, transparent)',
              color: 'var(--text-secondary)',
            }}
          >
            <Lock className="mt-0.5 size-3.5 shrink-0" style={{ color: 'var(--accent)' }} />
            <div>
              <div className="font-medium" style={{ color: 'var(--accent)' }}>
                {t('auth.bootstrapBadge')}
              </div>
              <div className="mt-0.5">{t('auth.bootstrapNotice')}</div>
            </div>
          </div>
        ) : null}

        <form onSubmit={handleSubmit} className="flex flex-col gap-4">
          {/* Username */}
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="reg-username">{t('auth.username')}</Label>
            <Input
              id="reg-username"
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
            <Label htmlFor="reg-password">{t('auth.password')}</Label>
            <div className="relative">
              <Input
                id="reg-password"
                type={showPassword ? 'text' : 'password'}
                autoComplete="new-password"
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

          {/* Confirm Password */}
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="reg-confirm">{t('auth.confirmPassword')}</Label>
            <Input
              id="reg-confirm"
              type={showPassword ? 'text' : 'password'}
              autoComplete="new-password"
              value={confirmPassword}
              onChange={(e) => setConfirmPassword(e.target.value)}
              placeholder={t('auth.confirmPasswordPlaceholder')}
              disabled={submitting}
            />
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
              t('auth.registerButton')
            )}
          </Button>
        </form>

        {/* Login link */}
        <p className="mt-6 text-center text-sm text-muted-foreground">
          {t('auth.hasAccount')}{' '}
          <Link
            to="/login"
            className="font-medium text-accent underline-offset-4 hover:underline"
          >
            {t('auth.login')}
          </Link>
        </p>
      </div>
    </div>
  )
}
