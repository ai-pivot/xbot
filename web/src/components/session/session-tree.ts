import type { SessionInfo } from '@/types/shared'
import { sessionKey } from '@/lib/session-grouping'

export function childrenForParent(parent: SessionInfo): SessionInfo[] {
  const seen = new Set<string>()
  const result: SessionInfo[] = []
  for (const child of parent.children || []) {
    const childKey = sessionKey(child)
    if (!seen.has(childKey)) {
      seen.add(childKey)
      result.push(child)
    }
  }
  return result
}

export function isChildOfSession(child: SessionInfo, parent: SessionInfo): boolean {
  return childrenForParent(parent).some((candidate) => sessionKey(candidate) === sessionKey(child))
}

export function descendantsForParent(parent: SessionInfo): SessionInfo[] {
  const result: SessionInfo[] = []
  const seen = new Set<string>()
  const visit = (node: SessionInfo) => {
    for (const child of childrenForParent(node)) {
      const key = sessionKey(child)
      if (seen.has(key)) continue
      seen.add(key)
      result.push(child)
      visit(child)
    }
  }
  visit(parent)
  return result
}

export interface SubAgentWithDepth {
  session: SessionInfo
  depth: number
}

export function flattenSubAgentTreeWithDepth(sessions: SessionInfo[]): SubAgentWithDepth[] {
  const result: SubAgentWithDepth[] = []
  const seen = new Set<string>()
  const visit = (nodes: SessionInfo[] | undefined, depth: number) => {
    for (const node of nodes || []) {
      const key = sessionKey(node)
      if (!seen.has(key)) {
        seen.add(key)
        result.push({ session: node, depth })
      }
      visit(node.children, depth + 1)
    }
  }
  for (const session of sessions) visit(session.children, 0)
  return result
}

export function flattenSubAgentTree(sessions: SessionInfo[]): SessionInfo[] {
  return flattenSubAgentTreeWithDepth(sessions).map((entry) => entry.session)
}

export function matchesSelfOrDescendant(
  session: SessionInfo,
  matches: (s: SessionInfo) => boolean,
  seen = new Set<string>(),
): boolean {
  const key = sessionKey(session)
  if (seen.has(key)) return false
  seen.add(key)
  if (matches(session)) return true
  return childrenForParent(session).filter(isVisibleSubAgent).some((child) => matchesSelfOrDescendant(child, matches, seen))
}

export function isVisibleSubAgent(session: SessionInfo): boolean {
  // Always show sub-agents (running AND completed) so users can open and review
  // them. Previously this filtered to running/waiting_input/pending only — a
  // completed sub-agent vanished from the sidebar immediately, and with the
  // (now fixed) unreliable running flag even active ones could disappear.
  // Only historical legacy rows are hidden.
  return session.historical !== true
}
