/**
 * FileToolbar — file panel header: file name + edit/preview toggle (Spec 5 §3.6).
 *
 * Layout: [fileIcon] [fileName] ............ [edit] [preview]
 *
 *   - The active mode button is highlighted with the accent color.
 *   - The toggle is only rendered for files that can switch views
 *     (markdown). Image files are preview-only, so no toggle is shown.
 *   - All visible text goes through i18n.
 */
import { Eye, Loader2, Pencil, Save } from 'lucide-react'
import { createElement, type ReactNode } from 'react'

import { fileIcon } from './FileIcon'
import { useI18n } from '@/providers/i18n'
import type { FileViewMode } from './fileTypes'

export interface FileToolbarProps {
  fileName: string
  /** Current view mode. */
  mode: FileViewMode
  /** Switch the view; undefined when the file has no toggle (images). */
  onModeChange?: (mode: FileViewMode) => void
  /** Whether to offer the toggle at all (false for images). */
  canToggle: boolean
  /** True when the in-memory editor buffer differs from the last saved disk content. */
  dirty?: boolean
  /** True while persisting via /api/fs/write. */
  saving?: boolean
  /** Read-only virtual file (e.g. embedded:...) */
  readOnly?: boolean
  /** Save callback (wired to Save button & ⌘S / Ctrl+S). */
  onSave?: () => void
}

export function FileToolbar({
  fileName,
  mode,
  onModeChange,
  canToggle,
  dirty = false,
  saving = false,
  readOnly = false,
  onSave,
}: FileToolbarProps) {
  const { t } = useI18n()

  return (
    <div className="flex h-9 shrink-0 items-center gap-2 border-b border-border-subtle bg-bg-secondary/75 px-3">
      <FileGlyph name={fileName} />
      <span className="truncate text-[13px] text-text-primary" title={fileName}>
        {fileName}
      </span>
      {dirty && (
        <span
          data-testid="file-dirty-dot"
          title="Unsaved changes"
          className="size-2 shrink-0 rounded-full bg-amber-500"
        />
      )}
      {readOnly && (
        <span className="shrink-0 rounded bg-text-primary/[0.07] px-1.5 py-px text-[10px] font-medium text-text-muted">
          Read-only
        </span>
      )}

      <div className="ml-auto flex items-center gap-1.5">
        {!readOnly && onSave && (
          <button
            type="button"
            data-testid="file-save-btn"
            disabled={!dirty || saving}
            onClick={onSave}
            title="Save (⌘S / Ctrl+S)"
            className="inline-flex cursor-pointer items-center gap-1 rounded-md border border-border/80 bg-bg-primary px-2 py-1 text-[11px] font-medium text-text-primary transition-colors hover:bg-bg-tertiary disabled:cursor-not-allowed disabled:opacity-45"
          >
            {saving ? <Loader2 className="size-3 animate-spin" /> : <Save className="size-3" />}
            <span>Save</span>
          </button>
        )}
        {canToggle && onModeChange && (
          <div className="flex items-center gap-1">
            <ModeButton
              active={mode === 'editor'}
              onClick={() => onModeChange('editor')}
              label={t('workspace.edit')}
              ariaLabel={t('file.editMode')}
            >
              <Pencil className="size-3.5" />
            </ModeButton>
            <ModeButton
              active={mode === 'preview'}
              onClick={() => onModeChange('preview')}
              label={t('workspace.preview')}
              ariaLabel={t('file.previewMode')}
            >
              <Eye className="size-3.5" />
            </ModeButton>
          </div>
        )}
      </div>
    </div>
  )
}

interface ModeButtonProps {
  active: boolean
  onClick: () => void
  label: string
  ariaLabel: string
  children: ReactNode
}

function ModeButton({ active, onClick, label, ariaLabel, children }: ModeButtonProps) {
  return (
    <button
      type="button"
      onClick={onClick}
      aria-label={ariaLabel}
      aria-pressed={active}
      className="flex items-center gap-1.5 rounded-md px-2 py-1 text-xs transition-colors"
      style={{
        backgroundColor: active ? 'color-mix(in srgb, var(--accent) 15%, transparent)' : 'transparent',
        color: active ? 'var(--accent)' : 'var(--text-secondary)',
      }}
    >
      {children}
      <span>{label}</span>
    </button>
  )
}

/**
 * Module-level glyph wrapper so the dynamic Lucide icon is never "created" in
 * a component's render body (which the react-hooks/static-components rule
 * forbids). `fileIcon` resolves to an existing module-level component; we render
 * it via `createElement` so the lookup stays a plain function call.
 */
function FileGlyph({ name }: { name: string }) {
  const Glyph = fileIcon(name)
  return createElement(Glyph, { className: 'size-4 shrink-0 text-text-secondary' })
}

