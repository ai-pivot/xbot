/**
 * /structured — legacy standalone inbox route retired in v6.
 * Redirects cleanly back to the main workspace where Ask cards live in
 * InlineAskDock / GlobalAsksBadge and deliverables live in Artifacts.
 */
import { Navigate } from 'react-router-dom'

export function StructuredPage() {
  return <Navigate to="/" replace />
}
