/**
 * AuthGuard — route guard that redirects unauthenticated users to /login.
 *
 * Wraps protected routes. While AuthProvider is initializing (loading=true),
 * shows a centered spinner. Once loaded, if no user → redirect to /login with
 * `state.from` so the login page can redirect back after success.
 */
import { Navigate, useLocation } from 'react-router-dom'
import type { ReactNode } from 'react'
import { AntigravityGlyph } from '@/components/brand/AntigravityGlyph'
import { useAuth } from '@/hooks/useAuth'

export function AuthGuard({ children }: { children: ReactNode }) {
  const { user, loading } = useAuth()
  const location = useLocation()

  if (loading) {
    return (
      <div className="xbot-dot-grid flex h-dvh w-full flex-col items-center justify-center gap-3 bg-bg-primary">
        <AntigravityGlyph size="md" animated />
      </div>
    )
  }

  if (!user) {
    return <Navigate to="/login" state={{ from: location }} replace />
  }

  return <>{children}</>
}
