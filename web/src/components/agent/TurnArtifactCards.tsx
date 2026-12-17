/**
 * TurnArtifactCards — AGY-inspired in-conversation Artifact Deliverable Cards
 * rendered inline at the bottom of an assistant turn (directly above the
 * `N files changed [Review]` card).
 *
 * Design principles:
 *   - Calm, tactile bordered card matching TurnChangedFilesCard's exact surface
 *     grammar (`rounded-xl border border-border/75 bg-bg-secondary/35`)
 *   - Whole card clickable → opens ArtifactPanel in right split (or mobile sheet)
 *   - Semantic kind icon (or crisp 36×36 thumbnail for image artifacts)
 *   - Live status overlay from interactions store: version pill, waiting/proceeded,
 *     draft comment count, and deleted guard
 *   - Zero accidental-click Proceed buttons on the card — Proceed lives inside
 *     ArtifactPanel after the user inspects the content.
 */
import { memo, useCallback } from 'react'
import { ArrowUpRight, CheckCircle2, MessageSquareText } from 'lucide-react'
import { artifactContentUrl } from '@/interactions/api'
import { ArtifactKindIcon } from '@/interactions/ArtifactKindIcon'
import { useWorkspaceActions } from '@/workspace/workspaceActions'
import type { ResolvedTurnArtifact } from './turnArtifactSummary'

export interface TurnArtifactCardsProps {
  artifacts: readonly ResolvedTurnArtifact[]
  channel?: string
  chatID?: string
  isZh?: boolean
}

function formatCompactBytes(bytes?: number): string {
  if (!bytes || bytes <= 0) return ''
  if (bytes < 1024) return `${bytes} B`
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`
  return `${(bytes / (1024 * 1024)).toFixed(1)} MB`
}

export const TurnArtifactCards = memo(function TurnArtifactCards({
  artifacts,
  channel,
  chatID,
  isZh = true,
}: TurnArtifactCardsProps) {
  const wsActions = useWorkspaceActions()

  const handleOpen = useCallback(
    (art: ResolvedTurnArtifact) => {
      if (art.deleted || !art.id) return
      wsActions.openArtifact?.({
        artifactId: art.id,
        title: art.title || art.fileName,
        channel,
        chatID,
        split: true,
      })
    },
    [channel, chatID, wsActions],
  )

  if (artifacts.length === 0) return null

  return (
    <div data-testid="turn-artifact-cards" className="space-y-2">
      {artifacts.map((art) => {
        const disabled = art.deleted || !art.id
        const isImage = art.kind === 'image' && Boolean(art.id) && !art.deleted
        const hasNewerVersion =
          art.turnVersion > 0 && art.latestVersion > art.turnVersion
        const versionLabel =
          art.turnVersion > 0
            ? hasNewerVersion
              ? `v${art.turnVersion} · ${isZh ? '最新' : 'latest'} v${art.latestVersion}`
              : `v${art.turnVersion}`
            : art.latestVersion > 0
              ? `v${art.latestVersion}`
              : ''
        const sizeLabel = formatCompactBytes(art.sizeBytes)

        return (
          <button
            key={art.key}
            type="button"
            disabled={disabled}
            data-testid="turn-artifact-card"
            data-artifact-id={art.id || undefined}
            data-artifact-slug={art.slug || undefined}
            onClick={() => handleOpen(art)}
            className={`group/art flex w-full items-start gap-3 rounded-xl border px-3.5 py-2.5 text-left transition-all ${
              disabled
                ? 'cursor-not-allowed border-border/50 bg-bg-secondary/20 opacity-60'
                : 'cursor-pointer border-border/75 bg-bg-secondary/35 hover:border-border-strong hover:bg-bg-secondary/65 hover:shadow-[0_1px_4px_rgba(0,0,0,0.04)] active:scale-[0.998]'
            }`}
          >
            {/* Leading thumbnail (image) or semantic kind icon */}
            {isImage ? (
              <div className="mt-0.5 size-9 shrink-0 overflow-hidden rounded-lg border border-border/60 bg-bg-tertiary/60">
                <img
                  src={artifactContentUrl(art.id, { version: art.latestVersion || undefined })}
                  alt={art.title}
                  loading="lazy"
                  className="size-full object-cover"
                />
              </div>
            ) : (
              <div className="mt-0.5 flex size-7 shrink-0 items-center justify-center rounded-lg border border-border/50 bg-bg-primary/80 transition-colors group-hover/art:border-border/80">
                <ArtifactKindIcon kind={art.kind} className="size-3.5" />
              </div>
            )}

            {/* Main content: Title + Version + Badges, then 2-line summary */}
            <div className="min-w-0 flex-1">
              <div className="flex flex-wrap items-center gap-1.5">
                <span
                  data-testid="turn-artifact-title"
                  className="truncate text-[13px] font-semibold leading-snug text-text-primary"
                >
                  {art.title}
                </span>

                {versionLabel && (
                  <span
                    data-testid="turn-artifact-version"
                    className="shrink-0 rounded-md border border-border/60 bg-bg-primary/70 px-1.5 py-px font-mono text-[10.5px] font-medium text-text-muted tabular-nums"
                  >
                    {versionLabel}
                  </span>
                )}

                {art.deleted ? (
                  <span className="shrink-0 rounded-md bg-bg-tertiary px-1.5 py-px text-[10.5px] font-medium text-text-muted">
                    {isZh ? '已删除' : 'Deleted'}
                  </span>
                ) : (
                  <>
                    {art.reviewStatus === 'waiting' && (
                      <span
                        data-testid="turn-artifact-status-waiting"
                        className="shrink-0 rounded-md bg-amber-500/12 px-1.5 py-px text-[10.5px] font-medium text-amber-600 dark:text-amber-400"
                      >
                        {isZh ? '待确认' : 'Waiting review'}
                      </span>
                    )}
                    {art.reviewStatus === 'proceeded' && (
                      <span
                        data-testid="turn-artifact-status-proceeded"
                        className="inline-flex shrink-0 items-center gap-0.5 rounded-md bg-emerald-500/12 px-1.5 py-px text-[10.5px] font-medium text-emerald-600 dark:text-emerald-400"
                      >
                        <CheckCircle2 className="size-2.5" />
                        <span>{isZh ? '已确认' : 'Proceeded'}</span>
                      </span>
                    )}
                    {art.draftCommentCount > 0 && (
                      <span
                        data-testid="turn-artifact-draft-comments"
                        className="inline-flex shrink-0 items-center gap-0.5 rounded-md bg-accent/12 px-1.5 py-px text-[10.5px] font-medium text-accent"
                      >
                        <MessageSquareText className="size-2.5" />
                        <span>
                          {art.draftCommentCount} {isZh ? '批注' : 'draft'}
                        </span>
                      </span>
                    )}
                  </>
                )}
              </div>

              {art.summary ? (
                <p
                  data-testid="turn-artifact-summary"
                  className="mt-1 line-clamp-2 text-xs leading-relaxed text-text-secondary/90"
                >
                  {art.summary}
                </p>
              ) : art.fileName && art.fileName !== art.title ? (
                <p className="mt-0.5 truncate font-mono text-[11px] text-text-muted">
                  {art.fileName}
                  {sizeLabel ? ` · ${sizeLabel}` : ''}
                </p>
              ) : sizeLabel ? (
                <p className="mt-0.5 font-mono text-[11px] text-text-muted">{sizeLabel}</p>
              ) : null}
            </div>

            {/* Quiet right affordance */}
            {!disabled && (
              <span className="mt-0.5 inline-flex shrink-0 items-center gap-0.5 rounded-md px-1.5 py-0.5 text-[11px] font-medium text-text-muted transition-colors group-hover/art:bg-bg-tertiary/80 group-hover/art:text-text-primary">
                <span>{isZh ? '打开' : 'Open'}</span>
                <ArrowUpRight className="size-3 transition-transform duration-150 group-hover/art:translate-x-0.5 group-hover/art:-translate-y-0.5" />
              </span>
            )}
          </button>
        )
      })}
    </div>
  )
})
