/**
 * MessageInput — the Agent panel composer (Spec C §1.1).
 *
 * Redesigned with a tiptap WYSIWYG editor:
 *   - Markdown shortcuts (typing **bold**, `code`, - lists, > quotes)
 *   - Code blocks with syntax highlighting
 *   - Tab completion (/ commands, @ file paths) via useCompletion
 *   - Configurable send key (Enter or Ctrl+Enter)
 *   - File-attach button + goal mode + cancel button
 *   - Draft persistence (localStorage, markdown serialized)
 *
 * The editor outputs markdown (via tiptap-markdown), so onSend still receives
 * a plain string — zero interface change for downstream consumers.
 */
import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from 'react'
import { useEditor, EditorContent, ReactNodeViewRenderer, NodeViewWrapper, type NodeViewProps, type Editor } from '@tiptap/react'
import StarterKit from '@tiptap/starter-kit'
import Link from '@tiptap/extension-link'
import Image from '@tiptap/extension-image'
import { appResourceUrl } from '@/lib/appUrl'
import { previewEnabled } from '@/lib/previewConnection'
import { usePreviewResource } from '@/hooks/usePreviewResource'
import { Placeholder } from '@tiptap/extension-placeholder'
import { Markdown } from 'tiptap-markdown'
import { ArrowUp, FileText, Film, Image as ImageIcon, Loader2, Mail, Music, Paperclip, Square, Target, Terminal, X, Zap, Clock } from 'lucide-react'
import { toast } from 'sonner'

import { Button } from '@/components/ui/button'
import { useI18n } from '@/providers/i18n'
import { useCwd } from '@/providers/CwdProvider'
import { useWSConnection } from '@/hooks/useWSConnection'
import { useSendKeyMode, isSendKey } from '@/hooks/useSendKeyMode'
import type { Attachments } from '@/hooks/useChatMessages'
import { cn } from '@/lib/utils'
import { setChatInsertHandler } from '@/lib/chatInputBridge'
import { formatMediaSize } from '@/lib/mediaTags'
import { TodoPullOut } from './TodoPullOut'
import { GoalBanner } from './GoalBanner'
import { AnnotationChip, useAnnotationActions, useAnnotationDraft } from './MessageAnnotations'
import { formatAnnotatedMessage } from '@/lib/messageAnnotations'
import { CompletionPopup } from './CompletionPopup'
import { SelectionToolbar } from './SelectionToolbar'
import { openLightbox } from './Lightbox'
import { useCompletion, type CompletionKeyEvent } from '@/hooks/useCompletion'
import type { TodoState } from '@/hooks/useTodos'
import type { GoalInfo, TodoItem } from '@/types/shared'

/** Render-only preview resolution: never write the temporary Blob URL into the document. */
function ComposerImageNodeView({ node }: NodeViewProps) {
  const original = typeof node.attrs.src === 'string' ? node.attrs.src : ''
  const resource = usePreviewResource(original)
  const alt = typeof node.attrs.alt === 'string' ? node.attrs.alt : ''
  return (
    <NodeViewWrapper as="span" contentEditable={false} className="inline-block" data-composer-image>
      {resource.src ? (
        <img src={resource.src} alt={alt} title={node.attrs.title ?? undefined} />
      ) : resource.error ? (
        <span role="alert" className="text-xs text-muted-foreground">
          Image preview unavailable: {resource.error}. Reconnect to the preview backend or open the image in the backend application.
        </span>
      ) : (
        <span role="status" className="text-xs text-muted-foreground">Loading image preview…</span>
      )}
    </NodeViewWrapper>
  )
}

// Client-side size pre-check (200MB multimodal ceiling).
const MAX_UPLOAD_BYTES = 200 * 1024 * 1024
const MAX_UPLOAD_LABEL = '200MB'

interface MessageInputProps {
  /** True while the agent is producing output; shows the cancel button. */
  busy: boolean
  /** True while cancel is in flight; shows spinner on cancel button. */
  cancelling?: boolean
  /** Send a message, optionally with uploaded attachments.
   *  interrupt=true: ⚡ interject — deliver into the active turn (no new turn). */
  onSend: ((content: string, attachments?: Attachments, interrupt?: boolean, requestID?: string) => void) | ((content: string, attachments?: Attachments, interrupt?: boolean, requestID?: string) => Promise<boolean>)
  /** Cancel the running agent. */
  onCancel: () => void
  /** Rewind to the latest user message, matching TUI /rewind intent in Web. */
  onRewindLatest?: () => void
  /** Open the right Tasks panel for the current session. */
  onOpenTasks?: () => void
  /** Upload a file; resolves with server metadata. */
  onUpload: (file: File, onProgress?: (loaded: number, total: number) => void) => Promise<{
    upload_key?: string
    name?: string
    size?: number
    mime?: string
    kind?: MediaKind
    duration_sec?: number
  }>
  /** TODO state from the progress snapshot; null hides the inset TODO toolbar. */
  todoState?: TodoState | null
  /** Active goal from the progress snapshot; null hides the goal banner. */
  goal?: GoalInfo | null
  /** Edit the goal objective (direct RPC, does not trigger a Run). */
  onSetGoal?: (objective: string) => void
  /** Replace the TODO list (rename / toggle done / delete). Direct RPC; the
   *  backend persists it and pushes the new list back over the progress stream. */
  onUpdateTodos?: (todos: TodoItem[]) => void
  /** Set one TODO's text as the session goal (one click). */
  onSetGoalTodo?: (text: string) => void
  /** Clear the active goal. */
  onClearGoal?: () => void
  /** Controls rendered immediately before the send/cancel button. */
  trailingControls?: ReactNode
  draft?: string
  onDraftConsumed?: () => void
  /** Session identifier for localStorage draft persistence. */
  sessionKey?: string
  /** ⚡ Interject mode: when true, onSend is called with interrupt=true. */
  interruptMode?: boolean
  /** Callback when interject mode is toggled. */
  onInterruptModeChange?: (mode: boolean) => void
  /** Current model's vision (multimodal image input) switch — purely manual
   * per-model config (NO whitelist). undefined = unknown (no hint shown);
   * false = attachments with images get the "vision not enabled" advisory
   * bar; true = image attachments send a confirmation toast. */
  modelVision?: boolean
  /** Centered Spotlight Stage mode on empty conversations (glides to bottom dock once messages exist). */
  spotlight?: boolean
  /** Number of active Side Questions (/btw) anchored to this session. */
  sideCount?: number
  /** True when at least one Side Question branch is currently streaming/running. */
  sideRunning?: boolean
  /** True when the Side Question deck is currently expanded above the composer. */
  sideOpen?: boolean
  /** Toggle Side Question floating deck. */
  onToggleSideDeck?: () => void
  /** Trigger Side Question via /btw or /side command (with optional inline prompt text). */
  onTriggerSideQuestion?: (question: string) => void
}

export type MediaKind = 'image' | 'video' | 'audio' | 'pdf' | 'file'

interface PendingAttachment {
  name: string
  size: number
  uploadKey: string
  mime: string
  kind?: MediaKind
  durationSec?: number
  /** Upload-in-progress state（乐观 chip：上传中渲染进度条，完成前 uploadKey 为空）。 */
  uploading?: boolean
  /** 0..1 — XHR upload.onprogress（驱动 chip 进度条）。 */
  progress?: number
}

function imageAttachmentURL(uploadKey: string): string {
  return `/api/files/download?key=${encodeURIComponent(uploadKey)}&inline=1`
}

function detectAttachmentKind(mime: string, name: string, serverKind?: MediaKind): MediaKind {
  if (serverKind && serverKind !== 'file') return serverKind
  const lowerMime = (mime || '').toLowerCase()
  if (lowerMime.startsWith('image/') || /\.(png|jpe?g|gif|webp|avif|svg|bmp|ico)$/i.test(name)) return 'image'
  if (lowerMime.startsWith('video/') || /\.(mp4|webm|mov|mkv|avi|m4v|ogv)$/i.test(name)) return 'video'
  if (lowerMime.startsWith('audio/') || /\.(mp3|wav|flac|ogg|m4a|aac|opus|weba)$/i.test(name)) return 'audio'
  if (lowerMime === 'application/pdf' || /\.pdf$/i.test(name)) return 'pdf'
  return serverKind ?? 'file'
}

function isImageAttachment(p: Pick<PendingAttachment, 'mime' | 'name' | 'kind'>): boolean {
  return detectAttachmentKind(p.mime, p.name, p.kind) === 'image'
}

function isRichMediaAttachment(p: Pick<PendingAttachment, 'mime' | 'name' | 'kind'>): boolean {
  const k = detectAttachmentKind(p.mime, p.name, p.kind)
  return k === 'video' || k === 'audio' || k === 'pdf'
}

function escapeMediaAttr(value: string): string {
  return value
    .replace(/&/g, '&amp;')
    .replace(/"/g, '&quot;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/\r?\n/g, ' ')
}

function buildMediaTag(p: PendingAttachment): string {
  const kind = detectAttachmentKind(p.mime, p.name, p.kind)
  const url = imageAttachmentURL(p.uploadKey)
  return `<media kind="${kind}" name="${escapeMediaAttr(p.name)}" url="${url}" mime="${escapeMediaAttr(p.mime || '')}" size="${p.size}" />`
}

/** Module-level editor instance ref for test access. */
let __testEditor: import('@tiptap/react').Editor | null = null

/**
 * Chat-input Link extension — reconfigured for an INPUT box, not a document editor:
 *
 *  - inclusive:false      → typed text NEVER merges into an existing link
 *                            (upstream default `inclusive = autolink = true` is the
 *                            "意料之外的文字变成超链接" root cause; autolink re-scans on
 *                            whitespace so it is unaffected by inclusivity)
 *  - openOnClick:false    → editing, not navigating (upstream default true opens
 *                            a new tab when a link inside the input is clicked)
 *  - linkOnPaste:false    → pasting a URL never converts selected text into a
 *                            link (predictable paste semantics)
 *  - markdownLinks:true   → typing `[text](url)` renders as a live link (WYSIWYG
 *                            — otherwise the syntax stays literal and invisible)
 *  - shouldAutoLink       → strict: only http(s):// or www. — bare domains like
 *                            `file.tar.gz` (`.gz` is a valid TLD!) are NOT
 *                            auto-linked (upstream linkifies them → false positives)
 *  - autolink:true        → typing a full URL then whitespace still auto-links
 *  - target:null          → no target=_blank in the editing surface
 */
const EditorLink = Link.extend({
  inclusive() {
    return false
  },
}).configure({
  openOnClick: false,
  enableClickSelection: false,
  linkOnPaste: false,
  autolink: true,
  markdownLinks: true,
  shouldAutoLink: (url: string) => /^(https?:\/\/|www\.)/i.test(url),
  HTMLAttributes: { target: null, rel: 'noopener noreferrer nofollow' },
})

/** Select the word at the cursor (used by Ctrl/Cmd+K with an empty selection). */
/**
 * 编辑器当前内容的 markdown 快照（Markdown 扩展缺失时退回纯文本）。
 * 用于「内容真的不同才 setContent」判据 —— setContent 一律派发事务，
 * 触发编辑器事件监听器的 setState（见 draft effect 的 #185 注释）。
 */
function editorMarkdown(editor: Editor): string {
  return (editor.storage as unknown as { markdown?: { getMarkdown?: () => string } }).markdown?.getMarkdown?.() ?? editor.getText()
}

function selectWordAtCursor(editor: Editor): boolean {
  const { selection } = editor.state
  const { $from } = selection
  if (!$from.parent.isTextblock) return false
  const text = $from.parent.textContent
  const offset = $from.parentOffset
  const isBoundary = (ch: string) => /\s/.test(ch)
  let start = offset
  let end = offset
  while (start > 0 && !isBoundary(text[start - 1])) start -= 1
  while (end < text.length && !isBoundary(text[end])) end += 1
  if (start >= end) return false
  const base = $from.pos - offset
  return editor.commands.setTextSelection({ from: base + start, to: base + end })
}

export function MessageInput({ busy, cancelling = false, onSend, onCancel, onRewindLatest, onOpenTasks, onUpload, todoState, goal, onSetGoal, onClearGoal, onUpdateTodos, onSetGoalTodo, trailingControls, draft, onDraftConsumed, sessionKey, interruptMode = false, onInterruptModeChange, modelVision, spotlight = false, onToggleSideDeck, onTriggerSideQuestion }: MessageInputProps) {
  const { t } = useI18n()
  const ws = useWSConnection()
  const { cwd } = useCwd()
  const { mode: sendKeyMode } = useSendKeyMode()
  const annotationActions = useAnnotationActions()
  const annotationDraft = useAnnotationDraft()
  const annotations = useMemo(() => annotationDraft?.items ?? [], [annotationDraft?.items])
  const [submitting, setSubmitting] = useState(false)
  const submittingRef = useRef(false)
  const contentRevisionRef = useRef(0)
  const annotationAttemptRef = useRef<{ snapshot: string; requestID: string } | null>(null)
  const mountedRef = useRef(true)
  const [goalMode, setGoalMode] = useState(false)
  const [addingGoal, setAddingGoal] = useState(false)
  const [goalDraft, setGoalDraft] = useState('')
  const draftStorageKey = sessionKey ? `xbot:draft:${sessionKey}` : null
  const [pending, setPending] = useState<PendingAttachment[]>([])
  const [uploading, setUploading] = useState(false)
  const [focused, setFocused] = useState(false)
  const [hasContent, setHasContent] = useState(false)
  // `!cmd` bang mode: the composer shows a hint that the text will be executed
  // as a terminal command (the backend runs it in the sandbox, skipping the
  // LLM). Purely informational — the message is sent verbatim.
  const [bangMode, setBangMode] = useState(false)
  const fileRef = useRef<HTMLInputElement>(null)

  // Refs for stable callbacks inside editor's handleKeyDown (avoids stale closures)
  const completionHandlerRef = useRef<(e: CompletionKeyEvent) => boolean>(() => false)
  const submitRef = useRef<() => void>(() => {})
  const sendKeyModeRef = useRef(sendKeyMode)
  sendKeyModeRef.current = sendKeyMode
  // File-pick/upload handler ref — editorProps closures capture this once, the
  // ref always points at the latest onPickFiles (which depends on onUpload).
  const onPickFilesRef = useRef<(files: FileList | null) => void>(() => {})
  // Ctrl/Cmd+K → open the selection toolbar's link editor (SelectionToolbar)
  const [linkEditSignal, setLinkEditSignal] = useState(0)
  // File drag-over highlight (dragenter/dragleave depth counted — children fire both)
  const [dragOverFiles, setDragOverFiles] = useState(false)
  const dragDepthRef = useRef(0)

  // Dynamic placeholder text (updates with goalMode/sendKeyMode/interruptMode/busy)
  const placeholderText = goalMode
    ? t('agent.goal.inputPlaceholderMain')
    : interruptMode
      ? t('agent.inputPlaceholderInterject')
      : busy
        ? t('agent.inputPlaceholderBusy')
        : t(sendKeyMode === 'enter' ? 'agent.inputPlaceholderEnter' : 'agent.inputPlaceholder')
  const placeholderRef = useRef(placeholderText)
  placeholderRef.current = placeholderText

  // Initial content (from draft prop or localStorage — computed once)
  const [initialContent] = useState(() => {
    if (draft !== undefined) return draft
    if (draftStorageKey) {
      try {
        return localStorage.getItem(draftStorageKey) ?? ''
      } catch { /* ignore */ }
    }
    return ''
  })

  // Latest content ref — updated on every onUpdate, used for unmount flush
  const latestContentRef = useRef('')
  // Latest onDraftConsumed —— **只经 ref 现读**（绝不进 effect deps；原因见下方
  // draft effect 的注释：父组件内联箭头会让 effect 每次渲染重跑 → commit 期派发
  // 事务 → 编辑器事件监听器 setState → React #185）。
  const onDraftConsumedRef = useRef(onDraftConsumed)
  onDraftConsumedRef.current = onDraftConsumed
  // Keep editor ref for unmount flush (editor may be destroyed by useEditor cleanup)
  const editorRef = useRef<Editor | null>(null)

  // --- tiptap editor ---
  const editor = useEditor({
    extensions: [
      StarterKit.configure({
        heading: false,
        horizontalRule: false,
        // StarterKit ships the Link extension with document-editor defaults
        // (openOnClick, inclusive marks, aggressive autolink) — replaced by
        // our chat-input-tuned EditorLink below.
        link: false,
        dropcursor: { color: 'var(--accent, #6366f1)', width: 2 },
      }),
      // Paste-markdown image rendering: pasted/uploaded images insert as ![name](url)
      // markdown — this extension makes tiptap render them inline in the composer
      // (tiptap-markdown parses ![alt](src) into image nodes when the schema has one).
      Image.extend({
        selectable: false,
        addNodeView() {
          return previewEnabled() ? ReactNodeViewRenderer(ComposerImageNodeView, { as: 'span' }) : null
        },
        addAttributes() {
          const attributes = this.parent!()
          return {
            ...attributes,
            src: {
              default: null,
              renderHTML: ({ src }) => ({ src: typeof src === 'string' && !previewEnabled() ? appResourceUrl(src) : src }),
            },
          }
        },
      }).configure({ inline: true }),
      EditorLink,
      Placeholder.configure({
        placeholder: () => placeholderRef.current,
      }),
      Markdown.configure({
        html: false,
        tightLists: true,
        linkify: false,
        breaks: true,
      }),
    ],
    content: initialContent,
    editorProps: {
      attributes: {
        class: 'xbot-editor',
        'aria-label': 'Message input',
      },
      handleKeyDown: (_view, event) => {
        // Don't trigger during IME composition
        if (event.isComposing) return false
        // 1. Completion first (ArrowUp/Down, Tab, Escape, Enter for file completion)
        if (completionHandlerRef.current(event)) return true
        // 2. Link editor shortcut (Ctrl/Cmd+K) — before the send key so it
        //    never collides with Enter / Ctrl+Enter modes
        if ((event.metaKey || event.ctrlKey) && !event.altKey && !event.shiftKey && event.key.toLowerCase() === 'k') {
          event.preventDefault()
          const ed = editorRef.current
          if (ed) {
            // Sync PM state from the DOM before word detection — the browser may
            // have just moved the caret (Home/End/arrows) and prosemirror-view
            // reads DOM selection on the async 'selectionchange' task, which
            // can lag a same-frame keychord (PM itself flushes on mousedown).
            ;(ed.view as unknown as { domObserver: { flush: () => void } }).domObserver.flush()
            // Select the word at the cursor (or the whole link under it) so the
            // toolbar has a target even when nothing is selected
            if (ed.state.selection.empty) {
              if (ed.isActive('link')) ed.chain().extendMarkRange('link').focus().run()
              else selectWordAtCursor(ed)
            }
            setLinkEditSignal((n) => n + 1)
          }
          return true
        }
        // 3. Send key (Enter or Ctrl+Enter depending on settings)
        if (isSendKey(event, sendKeyModeRef.current)) {
          event.preventDefault()
          submitRef.current()
          return true
        }
        return false
      },
      // Paste files/images (screenshots) → upload as attachments instead of
      // letting the clipboard content hit the editor
      handlePaste: (_view, event) => {
        const files = event.clipboardData?.files
        if (files && files.length > 0) {
          event.preventDefault()
          onPickFilesRef.current(files)
          return true
        }
        return false
      },
      // Drag-and-drop files onto the editor → upload as attachments
      handleDrop: (_view, event, _slice, moved) => {
        if (moved) return false
        const files = event.dataTransfer?.files
        if (!files || files.length === 0) return false
        event.preventDefault()
        onPickFilesRef.current(files)
        return true
      },
      // Drag-over highlight (depth-counted — dragenter/leave fire per child element)
      handleDOMEvents: {
        click: (_view, event) => {
          if (!(event.target instanceof HTMLImageElement)) return false
          event.preventDefault()
          openLightbox(event.target.getAttribute('src') || '', event.target.alt)
          return true
        },
        dragenter: () => {
          dragDepthRef.current += 1
          setDragOverFiles(true)
          return false
        },
        dragleave: () => {
          dragDepthRef.current = Math.max(0, dragDepthRef.current - 1)
          if (dragDepthRef.current === 0) setDragOverFiles(false)
          return false
        },
        dragover: () => false,
        drop: () => {
          dragDepthRef.current = 0
          setDragOverFiles(false)
          return false
        },
      },
    },
    onUpdate: ({ editor, transaction }) => {
      // Reconcile only removed image references. Upload-in-progress chips and
      // ordinary files are independent of editor content and must survive.
      const removedImages = new Set<string>()
      transaction.before.descendants((node) => {
        if (node.type.name === 'image') removedImages.add(node.attrs.src)
      })
      editor.state.doc.descendants((node) => {
        if (node.type.name === 'image') removedImages.delete(node.attrs.src)
      })
      if (removedImages.size) {
        setPending((current) => {
          const next = current.filter((item) => item.uploading || !isImageAttachment(item)
            || !removedImages.has(imageAttachmentURL(item.uploadKey)))
          return next.length === current.length ? current : next
        })
      }
      contentRevisionRef.current++
      setHasContent(!editor.isEmpty)
      // Markdown snapshot — used for the draft AND for the `!` bang-mode hint.
      const md = (editor.storage as unknown as { markdown?: { getMarkdown?: () => string } }).markdown?.getMarkdown?.() ?? editor.getText()
      // `!cmd` (but NOT a pasted markdown image `![...]`, and not a bare `!`)
      // → terminal-command hint. Mirrors agent/bang_command.go `isBangCommand`.
      setBangMode(isBangDraft(md))
      // IMMEDIATE save on every keystroke — no debounce.
      // Previous debounce approach failed on mobile: if user switches sessions
      // within 300ms, clearTimeout cancels the timer and the draft is lost.
      // Use editor.getText() (always available, no extension dependency)
      // as fallback when getMarkdown() returns empty (before Markdown ext parses).
      if (draftStorageKey) {
        try {
          if (md) {
            latestContentRef.current = md
            localStorage.setItem(draftStorageKey, md)
          } else if (!editor.isEmpty) {
            // getMarkdown() returned empty but editor has content —
            // use getText() as fallback (plain text, better than losing draft)
            const text = editor.getText()
            if (text) {
              latestContentRef.current = text
              localStorage.setItem(draftStorageKey, text)
            }
          } else {
            // Editor is empty (e.g. after sending a message) — clear the draft
            latestContentRef.current = ''
            localStorage.removeItem(draftStorageKey)
          }
        } catch { /* ignore */ }
      }
    },
    onFocus: () => setFocused(true),
    onBlur: () => setFocused(false),
  })

  // Keep editor ref for unmount flush
  editorRef.current = editor

  useEffect(() => {
    mountedRef.current = true
    return () => { mountedRef.current = false }
  }, [])

  useEffect(() => {
    if (!editor || !annotationActions) return
    annotationActions.registerComposer(() => {
      const { from, to } = editor.state.selection
      const revision = contentRevisionRef.current
      return () => {
        if (editor.isDestroyed) return
        const chain = editor.chain()
        if (revision === contentRevisionRef.current) chain.setTextSelection({ from, to })
        chain.focus().run()
      }
    })
    return () => annotationActions.registerComposer(null)
  }, [editor, annotationActions])

  // Expose editor for test access
  useEffect(() => {
    __testEditor = editor
    return () => { __testEditor = null }
  }, [editor])

  // --- Completion (wired to tiptap editor) ---
  const onCommandCompleted = useCallback(
    (command: string, range: { from: number; to: number }) => {
      if (!editor) return false
      if (command === '/goal') {
        const before = editor.getText().trim()
        if (before.startsWith('/')) {
          editor.chain().focus().deleteRange(range).run()
          setGoalMode(true)
          return true
        }
      }
      return false
    },
    [editor],
  )
  const completion = useCompletion({ editor, ws, cwd, onCommandCompleted })
  completionHandlerRef.current = completion.handleKeyDown

  // --- Get markdown text from editor ---
  const getText = useCallback(() => {
    if (!editor) return ''
    return (editor.storage as unknown as { markdown?: { getMarkdown?: () => string } }).markdown?.getMarkdown?.()?.trim() ?? editor.getText().trim()
  }, [editor])

  // --- Submit ---
  const submit = useCallback(async () => {
    if (!editor || submittingRef.current) return
    if (annotationDraft?.editing) {
      toast.error(t('agent.annotations.finishEditing'))
      return
    }
    const text = getText()
    if (!text && !pending.some((p) => !p.uploading && p.uploadKey) && annotations.length === 0) return
    if (annotations.length && (goalMode || interruptMode || text.startsWith('/') || isBangDraft(text))) {
      toast.error(t('agent.annotations.normalSendOnly'))
      return
    }
    const hasCompletedAttachments = pending.some((p) => !p.uploading && p.uploadKey)
    if ((text === '/btw' || text === '/side' || text.startsWith('/btw ') || text.startsWith('/side ')) && !hasCompletedAttachments && (onTriggerSideQuestion || onToggleSideDeck)) {
      const sideText = text.replace(/^\/(?:btw|side)\b/, '').trim()
      if (sideText && onTriggerSideQuestion) {
        onTriggerSideQuestion(sideText)
      } else if (onToggleSideDeck) {
        onToggleSideDeck()
      } else if (onTriggerSideQuestion) {
        onTriggerSideQuestion('')
      }
      editor.commands.clearContent()
      return
    }
    if (text === '/rewind' && !hasCompletedAttachments && onRewindLatest) {
      if (!busy) onRewindLatest()
      editor.commands.clearContent()
      return
    }
    if (text === '/cancel' && !hasCompletedAttachments) {
      if (busy) onCancel()
      editor.commands.clearContent()
      return
    }
    if (text === '/goal' && !hasCompletedAttachments) {
      setGoalMode(true)
      editor.commands.clearContent()
      return
    }
    if (text === '/tasks' && !hasCompletedAttachments && onOpenTasks) {
      onOpenTasks()
      editor.commands.clearContent()
      return
    }
    if (busy && text === '/new' && pending.length === 0) {
      toast.error(t('agent.busy'))
      return
    }
    if (uploading && annotations.length > 0) return
    // 只发完成态的附件（uploading 中的 chip uploadKey 为空——乐观 chip 上传期间不可发送）
    const completed = pending.filter((p) => !p.uploading && p.uploadKey)
    const attachments: Attachments | undefined = completed.length
      ? {
          uploadKeys: completed.map((p) => p.uploadKey),
          fileNames: completed.map((p) => p.name),
          fileSizes: completed.map((p) => p.size),
          fileMimes: completed.map((p) => p.mime),
        }
      : undefined
    // Vision confirmation toast: image attachments + model vision ON → tell
    // the user the images are actually sent to the model as multimodal input.
    if (modelVision && completed.some(isImageAttachment)) {
      const n = completed.filter(isImageAttachment).length
      toast.success(t('agent.visionImagesAttached', { count: String(n) }))
    }
    const baseText = goalMode
      ? (text === '/goal' || text.startsWith('/goal ') ? text : `/goal ${text}`)
      : formatAnnotatedMessage(text, annotations, t)
    const mediaTags = completed
      .filter(isRichMediaAttachment)
      .filter((p) => !baseText.includes(imageAttachmentURL(p.uploadKey)))
      .map(buildMediaTag)
    const content = mediaTags.length > 0
      ? (baseText ? `${baseText}\n\n${mediaTags.join('\n')}` : mediaTags.join('\n'))
      : baseText
    const sentRevision = contentRevisionRef.current
    let annotationRequestID: string | undefined
    if (annotations.length) {
      const snapshot = JSON.stringify([content, attachments])
      if (annotationAttemptRef.current?.snapshot !== snapshot) {
        annotationAttemptRef.current = { snapshot, requestID: `req-${crypto.randomUUID()}` }
      }
      annotationRequestID = annotationAttemptRef.current.requestID
    }
    submittingRef.current = true
    setSubmitting(true)
    try {
      const accepted = annotationRequestID
        ? onSend(content, attachments, undefined, annotationRequestID)
        : onSend(content, attachments, interruptMode || undefined)
      // Synchronous callbacks remain supported; real sends return the ingress acceptance.
      if (accepted && await accepted === false) return
      annotationAttemptRef.current = null
      annotationDraft?.removeSent(annotations)
      if (!mountedRef.current) return
      setGoalMode(false)
      if (interruptMode) onInterruptModeChange?.(false)
      if (!editor.isDestroyed && sentRevision === contentRevisionRef.current) editor.commands.clearContent()
      setPending((current) => current.filter((p) => !completed.includes(p)))
    } catch (error) {
      toast.error(error instanceof Error ? error.message : t('agent.annotations.sendError'))
    } finally {
      submittingRef.current = false
      if (mountedRef.current) setSubmitting(false)
    }
  }, [editor, getText, pending, onCancel, onRewindLatest, onOpenTasks, onSend, onToggleSideDeck, onTriggerSideQuestion, busy, goalMode, interruptMode, onInterruptModeChange, modelVision, t, annotations, annotationDraft, uploading])

  // Update submit ref (so handleKeyDown always calls the latest submit)
  submitRef.current = submit

  // --- Draft prop changes (external session switch) ---
  //
  // ⛔ 两个不变量（2026-09-24 React #185「Maximum update depth exceeded」根治）：
  //  ① `onDraftConsumed` **只经 ref 现读、绝不进 deps**：父组件习惯传内联箭头
  //     （`onDraftConsumed={() => setDraft(undefined)}`），它每次渲染都换身份 ⇒
  //     这个 effect 会**每次渲染都重跑**；
  //  ② **内容相同就不 setContent**：`setContent` 一律派发事务，会触发编辑器事件
  //     监听器里的 setState（`useCompletion` 的 update 等）⇒ 在 commit 期形成
  //     「渲染 → 派发 → setState → 渲染」闭环，叠上高频输入（语音输入）即崩。
  useEffect(() => {
    if (draft === undefined || !editor) return
    if (editorMarkdown(editor) !== draft) {
      editor.commands.setContent(draft)
    }
    onDraftConsumedRef.current?.()
  }, [draft, editor])

  // --- chatInputBridge: let file explorer inject text ---
  useEffect(() => {
    if (!editor) return
    const insertHandler = (text: string) => {
      const currentText = editor.getText()
      const sep = (!currentText || currentText.endsWith('\n')) ? '' : '\n'
      editor.chain().focus('end').insertContent(sep + text).run()
    }
    setChatInsertHandler(insertHandler)
    return () => setChatInsertHandler(null)
  }, [editor])

  // --- Update placeholder when goalMode changes ---
  useEffect(() => {
    if (!editor) return
    const ext = editor.extensionManager.extensions.find(e => e.name === 'placeholder')
    if (ext) {
      const changed = ext.options.placeholder !== placeholderText
      ext.options.placeholder = placeholderText
      // ⛔ 只在 placeholder 文案**真的变了**、且编辑器为空时补派一次空事务让占位符
      // 重新求值 —— 不给每次渲染都派发（派发发生在 commit 期，会和编辑器事件监听器
      // 的 setState 组成嵌套更新链，见 draft effect 的 #185 注释）。
      if (changed && editor.isEmpty) {
        editor.view.dispatch(editor.view.state.tr)
      }
    }
  }, [placeholderText, editor])

  // Auto-reset interject mode when the session leaves busy — the ⚡/queue toggle
  // is meaningless while idle, and a stale interruptMode=true keeps the composer
  // in 插话 UI (violet send button + interject placeholder) after busy→idle
  // (user report: "插话/排队 UI 不会自动转变普通发送 UI")，and a queued
  // message would carry interrupt=true against an idle session. Resetting also
  // makes the next busy period start from the default queue mode (反之亦然).
  useEffect(() => {
    if (!busy && interruptMode) onInterruptModeChange?.(false)
  }, [busy, interruptMode, onInterruptModeChange])

  // --- Flush draft synchronously on unmount / key change ---
  useEffect(() => {
    return () => {
      if (!draftStorageKey) return
      // Priority 1: latestContentRef (updated on every onUpdate, always current)
      if (latestContentRef.current) {
        try { localStorage.setItem(draftStorageKey, latestContentRef.current) } catch { /* ignore */ }
        return
      }
      // Priority 2: editorRef (editor might still be alive — React runs cleanups
      // in reverse registration order, so useEditor's destroy runs AFTER ours)
      const ed = editorRef.current
      if (!ed || ed.isEmpty) return
      try {
        // Try markdown first, fall back to HTML
        const md = (ed.storage as unknown as { markdown?: { getMarkdown?: () => string } }).markdown?.getMarkdown?.() ?? ''
        if (md) {
          localStorage.setItem(draftStorageKey, md)
        } else {
          localStorage.setItem(draftStorageKey, ed.getHTML())
        }
      } catch { /* ignore */ }
    }
  }, [draftStorageKey])

  // --- File upload ---

  /** 上传成功后向编辑器插入媒体引用（用户需求：粘贴的文件/图片在 tiptap 里可见）：
   *  - 图片（image/* 或图片扩展名）→ markdown 图片 ![name](view-url)，
   *    经 /api/files/download?inline=1 在编辑器内 <img> 渲染（tiptap Image 扩展）
   *  - 其他文件 → markdown 引用链接 [name](download-url)（点击下载，attachment 语义）
   * URL 是同源相对路径（cookie 认证）—— 302 到签名 OSS URL；attachment upload_key
   * 随消息单独发送（agent 的语义载荷），编辑器里的链接仅供用户浏览。 */
  const insertUploadedMedia = useCallback(
    (res: { upload_key?: string; name?: string; mime?: string; kind?: MediaKind }, file: File) => {
      if (!editor || !res.upload_key) return
      const fileName = res.name ?? file.name
      const mime = res.mime ?? file.type
      const kind = detectAttachmentKind(mime, fileName, res.kind)
      // Non-image rich media (video/audio/pdf) stay as structured composer chips
      // and serialize cleanly as <media .../> on submit so tiptap-markdown never escapes them.
      if (kind === 'video' || kind === 'audio' || kind === 'pdf') return
      const isImage = kind === 'image'
      const url = `/api/files/download?key=${encodeURIComponent(res.upload_key)}${isImage ? '&inline=1' : ''}`
      // alt 文本里的 markdown 特殊字符（] / 换行）会破坏解析 —— 清洗
      const safeAlt = fileName.replace(/[[\]\n]/g, ' ')
      const md = isImage ? `![${safeAlt}](${url})` : `[${safeAlt}](${url})`
      const current = editor.getText()
      const sep = !current || current.endsWith('\n') ? '' : '\n'
      editor.chain().focus().insertContent(sep + md + '\n').run()
    },
    [editor],
  )

  const onPickFiles = useCallback(
    async (files: FileList | null) => {
      if (!files || files.length === 0) return
      // Client-side size pre-check (faster feedback than the server's 413)
      const all = Array.from(files)
      const oversized = all.filter((f) => f.size > MAX_UPLOAD_BYTES)
      const valid = all.filter((f) => f.size <= MAX_UPLOAD_BYTES)
      if (oversized.length > 0) {
        toast.error(t('agent.uploadTooLarge', { names: oversized.map((f) => f.name).join('、'), size: MAX_UPLOAD_LABEL }))
      }
      if (valid.length === 0) return
      setUploading(true)
      try {
        // 顺序上传（每个文件一个乐观 chip：上传中渲染进度条，完成后写 uploadKey + 插入编辑器媒体引用）
        for (const file of valid) {
          const initialKind = detectAttachmentKind(file.type, file.name)
          setPending((prev) => [...prev, {
            name: file.name,
            size: file.size,
            uploadKey: '',
            mime: file.type,
            kind: initialKind,
            uploading: true,
            progress: 0,
          }])
          try {
            const res = await onUpload(file, (loaded, total) => {
              setPending((prev) => prev.map((p) => (p.uploading && p.name === file.name)
                ? { ...p, progress: total > 0 ? loaded / total : 0 }
                : p))
            })
            const resolvedName = res.name ?? file.name
            const resolvedMime = res.mime ?? file.type
            const resolvedKind = detectAttachmentKind(resolvedMime, resolvedName, res.kind)
            // finalize：chip 落定（uploadKey 填充，进度 100%）
            setPending((prev) => prev.map((p) => (p.uploading && p.name === file.name)
              ? {
                ...p,
                uploading: false,
                progress: 1,
                uploadKey: res.upload_key ?? '',
                name: resolvedName,
                size: res.size ?? file.size,
                mime: resolvedMime,
                kind: resolvedKind,
                durationSec: res.duration_sec,
              }
              : p))
            // 编辑器插入媒体引用（图片 → 内联渲染；普通文件 → 引用链接；音视频/PDF → chip + submit 序列化 <media>）
            insertUploadedMedia(res, file)
          } catch (e) {
            // 失败：移除该文件的乐观 chip + toast（其他文件继续）
            setPending((prev) => prev.filter((p) => !(p.uploading && p.name === file.name)))
            toast.error(`${file.name}: ${e instanceof Error ? e.message : t('agent.uploadFailed')}`)
          }
        }
      } finally {
        setUploading(false)
      }
    },
    [onUpload, t, insertUploadedMedia],
  )

  const removeAttachment = (attachment: PendingAttachment) => {
    if (editor && isImageAttachment(attachment)) {
      const src = imageAttachmentURL(attachment.uploadKey)
      const ranges: { from: number; to: number }[] = []
      editor.state.doc.descendants((node, pos) => {
        if (node.type.name === 'image' && node.attrs.src === src) {
          ranges.push({ from: pos, to: pos + node.nodeSize })
        }
      })
      if (ranges.length) {
        const transaction = editor.state.tr
        for (const { from, to } of ranges.reverse()) transaction.delete(from, to)
        editor.view.dispatch(transaction)
      }
    }
    setPending((current) => current.filter((item) => item !== attachment))
  }

  const canSend = hasContent || pending.some((p) => !p.uploading && p.uploadKey) || annotations.length > 0
  const sendDisabled = submitting || (canSend ? uploading && annotations.length > 0 : busy ? cancelling : true)

  // Keep the ref current — editorProps closures capture it once (paste/drop).
  onPickFilesRef.current = onPickFiles

  const goalAuraActive = goalMode || Boolean(goal?.objective)

  return (
    <div
      data-testid="message-input-shell"
      data-spotlight={spotlight ? 'true' : undefined}
      className={cn(
        'relative w-full transition-[max-width,padding] duration-300 ease-[cubic-bezier(0.22,1,0.36,1)]',
        spotlight
          ? 'mx-auto max-w-2xl bg-transparent px-3 py-1 sm:px-6'
          : 'mx-auto max-w-[828px] bg-transparent px-3 pb-3.5 pt-1.5 sm:px-6 sm:pb-4',
      )}
    >
      {!spotlight && (
        <div
          aria-hidden
          data-testid="composer-top-fade"
          className="pointer-events-none absolute inset-x-0 -top-6 h-6 bg-gradient-to-t from-bg-primary to-transparent"
        />
      )}
      {goal ? <GoalBanner goal={goal} onEdit={onSetGoal ?? (() => {})} onClear={onClearGoal ?? (() => {})} /> : null}
      {addingGoal && (
        <div className="mx-1 mb-2 flex items-center gap-2 rounded-xl border border-accent/30 bg-accent/8 px-3 py-1.5">
          <Target className="size-3.5 shrink-0 text-accent" />
          <input
            autoFocus
            value={goalDraft}
            onChange={(e) => setGoalDraft(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === 'Enter' && !e.nativeEvent.isComposing && goalDraft.trim()) {
                e.preventDefault()
                onSetGoal?.(goalDraft.trim())
                setGoalDraft('')
                setAddingGoal(false)
              } else if (e.key === 'Escape') {
                e.preventDefault()
                setGoalDraft('')
                setAddingGoal(false)
              }
            }}
            onBlur={() => {
              if (goalDraft.trim()) {
                onSetGoal?.(goalDraft.trim())
              }
              setGoalDraft('')
              setAddingGoal(false)
            }}
            className="min-w-0 flex-1 rounded-md bg-transparent px-1.5 py-0.5 text-xs text-text-primary outline-none ring-1 ring-accent/40"
            placeholder={t('agent.goal.inputPlaceholder')}
          />
          <span className="shrink-0 text-[10px] text-text-muted">{t('agent.goal.enterSaveHint')}</span>
        </div>
      )}
      {todoState ? (
        <TodoPullOut
          todoState={todoState}
          hasGoal={!!goal || addingGoal}
          goalText={goal?.objective ?? null}
          onSetGoal={
            onSetGoal
              ? () => {
                  setAddingGoal(true)
                }
              : undefined
          }
          onUpdateTodos={onUpdateTodos}
          onSetGoalTodo={onSetGoalTodo}
        />
      ) : null}

      {/* V4 Precision Seamless Floating Composer — single-surface 24px porcelain/obsidian deck (no heavy divider bar) */}
      <div
        data-testid="floating-composer-card"
        data-goal-aura={goalAuraActive ? 'true' : undefined}
        className={cn(
          'v4-command-dock relative rounded-[24px] border bg-bg-elevated px-3.5 pt-3 pb-2.5 transition-[border-color,box-shadow] duration-200',
          goalAuraActive
            ? 'border-amber-400/70 shadow-[var(--shadow-composer),0_0_32px_-6px_var(--goal-aura),0_0_0_2px_rgba(245,158,11,0.2)]'
            : interruptMode
              ? 'border-violet-400/65 shadow-[var(--shadow-composer),0_0_0_3px_rgba(139,92,246,0.2)]'
              : focused
                ? 'border-border-strong shadow-[0_12px_36px_-12px_rgba(15,23,42,0.14),0_2px_8px_-2px_rgba(15,23,42,0.05)] dark:border-white/20 dark:shadow-[0_18px_44px_-12px_rgba(0,0,0,0.75),inset_0_1px_0_rgba(255,255,255,0.12)]'
                : spotlight
                  ? 'border-border/90 shadow-[0_14px_40px_-14px_rgba(15,23,42,0.12),0_2px_6px_-1px_rgba(15,23,42,0.04)] hover:border-border-strong dark:border-white/12 dark:shadow-[0_20px_50px_-14px_rgba(0,0,0,0.72),inset_0_1px_0_rgba(255,255,255,0.10)]'
                  : 'border-border/85 shadow-[0_8px_28px_-10px_rgba(15,23,42,0.09),0_1px_4px_rgba(15,23,42,0.04)] hover:border-border-strong/80 dark:border-white/10 dark:shadow-[0_14px_38px_-10px_rgba(0,0,0,0.68),inset_0_1px_0_rgba(255,255,255,0.09)]',
          dragOverFiles && 'border-accent/75 shadow-[var(--shadow-composer),var(--ring-accent-soft)]',
        )}
      >
        <div
          aria-hidden="true"
          className="pointer-events-none absolute inset-x-8 top-0 h-px transition-opacity duration-200"
          style={{
            background: goalAuraActive
              ? 'linear-gradient(90deg, transparent 0%, rgba(251, 191, 36, 0.9) 50%, transparent 100%)'
              : focused || busy
                ? 'linear-gradient(90deg, transparent 0%, color-mix(in srgb, var(--accent) 65%, transparent) 50%, transparent 100%)'
                : 'linear-gradient(90deg, transparent 0%, rgba(255, 255, 255, 0.12) 50%, transparent 100%)',
          }}
        />
        {/* File drag-over hint — files dropped on the editor auto-upload as attachments */}
        {dragOverFiles && (
          <div className="pointer-events-none absolute inset-0 z-20 flex items-center justify-center rounded-2xl bg-bg-primary/80 backdrop-blur-xs">
            <span className="flex items-center gap-2 text-sm font-medium text-accent">
              <Paperclip className="size-4" />
              {t('agent.dropToUpload')}
            </span>
          </div>
        )}
        {/* `!cmd` bang hint: the message is a terminal command executed directly
            in the sandbox (skips the LLM). Non-blocking — the text still sends
            verbatim; this only makes the `!` contract discoverable. */}
        {bangMode && (
          <div className="mb-2 flex items-center gap-2 rounded-xl border border-app-accent/30 bg-app-accent/10 px-2.5 py-1.5" data-testid="bang-command-hint">
            <Terminal className="size-3.5 shrink-0 text-app-accent" aria-hidden />
            <span className="min-w-0 flex-1 text-[11px] leading-snug text-text-secondary">
              {t('agent.bangCommandHint')}
            </span>
          </div>
        )}
        {/* Vision advisory: image attachments + current model's vision switch OFF →
            non-blocking hint (the images still send as name-only placeholders;
            the model will tell the user it can't see them). modelVision ===
            undefined = unknown state → no hint. */}
        {modelVision === false && pending.some(isImageAttachment) && (
          <div className="mb-2 flex items-center gap-2 rounded-xl border border-amber-500/30 bg-amber-500/10 px-2.5 py-1.5" data-testid="vision-off-hint">
            <span className="shrink-0 text-[13px]" aria-hidden>👁</span>
            <span className="min-w-0 flex-1 text-[11px] leading-snug text-amber-600 dark:text-amber-400">
              {t('agent.visionOffHint')}
            </span>
          </div>
        )}
        {/* Attachment chips (inside container, above editor) */}
        {(pending.length > 0 || annotations.length > 0) && (
          <div className="mb-2 flex flex-wrap gap-1.5 px-1">
            <AnnotationChip />
            {pending.map((p, i) => {
              const kind = detectAttachmentKind(p.mime, p.name, p.kind)
              const ChipIcon = p.uploading
                ? Loader2
                : kind === 'video'
                  ? Film
                  : kind === 'audio'
                    ? Music
                    : kind === 'pdf'
                      ? FileText
                      : kind === 'image'
                        ? ImageIcon
                        : Paperclip
              return (
              <span
                key={`${p.uploadKey}-${i}`}
                data-testid={`upload-chip-${p.name}`}
                className="inline-flex items-center gap-1.5 rounded-lg border border-border-subtle bg-bg-tertiary/75 px-2.5 py-1 text-xs text-text-secondary"
              >
                <ChipIcon className={cn('size-3 shrink-0', p.uploading && 'animate-spin')} />
                <span className="max-w-[20ch] truncate">{p.name}</span>
                {!p.uploading && p.size > 0 && (
                  <span className="shrink-0 font-mono text-[10px] tabular-nums text-text-muted">
                    {formatMediaSize(p.size)}
                  </span>
                )}
                {p.uploading && (
                  <span
                    data-testid={`upload-progress-${p.name}`}
                    className="flex w-16 shrink-0 select-none items-center gap-1"
                    aria-label={`uploading ${(p.progress ?? 0)}`}
                  >
                    <span className="h-1 flex-1 overflow-hidden rounded-full bg-text-muted/20">
                      <span
                        className="block h-full rounded-full bg-accent transition-[width] duration-150"
                        style={{ width: `${Math.round((p.progress ?? 0) * 100)}%` }}
                      />
                    </span>
                    <span className="w-7 text-right text-[10px] tabular-nums text-text-muted">
                      {Math.round((p.progress ?? 0) * 100)}%
                    </span>
                  </span>
                )}
                <button
                  type="button"
                  aria-label="remove"
                  disabled={p.uploading || submitting}
                  onClick={() => removeAttachment(p)}
                  className="text-text-muted hover:text-text-primary disabled:opacity-30"
                >
                  <X className="size-3" />
                </button>
              </span>
              )
            })}
          </div>
        )}

        {/* tiptap WYSIWYG editor */}
        {/* Top editorial writing canvas */}
        <div className="relative px-1.5 pb-1">
          <CompletionPopup
            candidates={completion.candidates}
            selectedIndex={completion.selectedIndex}
            visible={completion.visible}
            triggerType={completion.triggerType}
            onSelect={completion.completeCandidate}
          />
          <EditorContent editor={editor} />
          {/* Floating selection toolbar — link add/edit/unlink + inline marks.
              Hidden while the completion popup is open (it takes priority). */}
          <SelectionToolbar editor={editor} hidden={completion.visible} linkEditSignal={linkEditSignal} />
        </div>

        {/* Seamless bottom action bar (transparent border-t keeps legacy DOM contract without visible divider) */}
        <div className="mt-1 flex min-w-0 items-center justify-between gap-2 border-t border-transparent px-0.5">
          <div className="flex items-center gap-0.5">
            <input
              ref={fileRef}
              type="file"
              multiple
              accept="image/*,video/*,audio/*,application/pdf"
              className="hidden"
              onChange={(e) => {
                onPickFiles(e.target.files)
                e.target.value = ''
              }}
            />
            <Button
              type="button"
              variant="ghost"
              size="icon-sm"
              aria-label={t('agent.attach')}
              disabled={uploading || submitting}
              onClick={() => fileRef.current?.click()}
              className={cn('size-8 rounded-lg text-text-muted hover:bg-bg-tertiary/80 hover:text-text-primary', uploading && 'opacity-40')}
            >
              {uploading ? <Loader2 className="size-4 animate-spin" /> : <Paperclip className="size-4" />}
            </Button>
            {/* Goal aura pill — rendered only when goalMode is active via /goal */}
            {goalMode && (
              <span
                data-testid="goal-aura-badge"
                className="inline-flex items-center gap-1 rounded-full border border-amber-500/35 bg-amber-500/12 px-2 py-0.5 text-[10.5px] font-medium text-amber-600 dark:text-amber-400"
              >
                <span className="size-1.5 rounded-full bg-amber-500" />
                <span>{t('session.goalAuraActive')}</span>
                <button
                  type="button"
                  data-testid="goal-mode-dismiss"
                  aria-label={t('agent.goalModeOff')}
                  onClick={() => setGoalMode(false)}
                  className="ml-0.5 inline-flex size-3.5 cursor-pointer items-center justify-center rounded-full text-amber-600/80 hover:bg-amber-500/20 hover:text-amber-700 dark:text-amber-300"
                >
                  <X className="size-2.5" />
                </button>
              </span>
            )}
            {/* ⚡ Interject / 💬 Queue mode toggle — icon-only on narrow screens
                (text overflows on mobile). Title attr carries the full label. */}
            {busy && onInterruptModeChange && (
              <button
                type="button"
                disabled={submitting}
                aria-label={interruptMode ? t('agent.switchToQueueMode') : t('agent.switchToInterjectMode')}
                onClick={() => onInterruptModeChange(!interruptMode)}
                className={cn(
                  'flex size-8 shrink-0 items-center justify-center rounded-lg transition-all',
                  interruptMode
                    ? 'bg-violet-500/15 text-violet-600 ring-1 ring-violet-500/40 shadow-[0_0_10px_rgba(139,92,246,0.28)] dark:text-violet-400'
                    : 'bg-indigo-500/10 text-indigo-600 ring-1 ring-indigo-500/20 dark:text-indigo-400',
                  'hover:opacity-85',
                )}
                title={interruptMode ? t('agent.interjectModeHint') : t('agent.queueModeHint')}
              >
                {interruptMode ? <Zap className="size-4" /> : <Clock className="size-4" />}
              </button>
            )}
          </div>

          {/* Send / Cancel button: empty input + busy → Cancel (stop agent);
              has input → Send (queue/interject depending on mode). Single slot,
              no overflow — icon only. */}
          <div className="flex min-w-0 items-center gap-1.5">
            {trailingControls}
            {/* ⛔ 运行中必须有独立、永远可点的「停止」（P0，2026-10-12 用户报告
                「cancel 之后会话还显示 busy」）。主按钮的 `canSend || !busy` 语义会在
                输入框有内容（文字/附件/批注）时把点击变成「发送/排队」，运行中就**没有
                任何可点的停止**；用户点的那一下被当成排队发送 ⇒ 取消发不出去、busy 常驻。
                这里额外渲染一颗只走 onCancel 的破坏性按钮——保留「排队发送」能力，
                绝不用"单按钮猜意图"实现两种语义。 */}
            {busy && canSend && (
              <Button
                type="button"
                size="icon-sm"
                data-testid="composer-cancel"
                aria-label={t('common.cancel')}
                title={t('common.cancel')}
                disabled={cancelling}
                onClick={onCancel}
                className={cn(
                  'size-8 shrink-0 rounded-xl bg-destructive text-destructive-foreground shadow-[var(--shadow-sm)] transition-all duration-150 hover:bg-destructive/90 active:scale-95',
                  !cancelling && 'composer-stop-pulse',
                  cancelling && 'opacity-40',
                )}
              >
                {cancelling ? <Loader2 className="size-4 animate-spin" /> : <Square className="size-3.5 fill-current" />}
              </Button>
            )}
            <Button
              type="button"
              size="icon-sm"
              aria-label={canSend && busy ? (interruptMode ? t('agent.interjectSend') : t('agent.queuedSend')) : busy ? t('common.cancel') : goalMode ? t('agent.setAsGoal') : t('agent.send')}
              disabled={sendDisabled}
              onClick={canSend || !busy ? submit : onCancel}
              style={
                !busy && !interruptMode && !sendDisabled
                  ? goalMode
                    ? {
                        background:
                          'linear-gradient(180deg, #fbbf24 0%, #f59e0b 100%)',
                        boxShadow: 'inset 0 1px 0 rgba(255, 255, 255, 0.4), 0 0 14px rgba(245, 158, 11, 0.38)',
                      }
                    : {
                        background:
                          'linear-gradient(180deg, color-mix(in srgb, var(--accent) 88%, white) 0%, var(--accent) 100%)',
                        boxShadow: 'inset 0 1px 0 rgba(255, 255, 255, 0.28), var(--shadow-sm)',
                      }
                  : undefined
              }
              className={cn(
                'size-8 shrink-0 rounded-full transition-all duration-150 active:scale-95',
                canSend || !busy
                  ? sendDisabled
                    ? 'bg-text-primary/[0.08] text-text-muted/60 shadow-none'
                    : goalMode
                      ? 'bg-amber-500 text-slate-950 shadow-[var(--shadow-sm)] hover:brightness-110'
                      : interruptMode
                        ? 'bg-violet-600 text-white shadow-[0_0_12px_rgba(139,92,246,0.4)] hover:brightness-110 dark:bg-violet-500'
                        : busy
                          ? 'bg-indigo-500/90 text-white shadow-[0_0_10px_rgba(99,102,241,0.32)] hover:brightness-110 dark:bg-indigo-500'
                          : 'bg-accent text-accent-foreground shadow-[var(--shadow-sm)] hover:brightness-110'
                  : cn('bg-destructive text-destructive-foreground shadow-[var(--shadow-sm)] hover:bg-destructive/90', !cancelling && 'composer-stop-pulse'),
                sendDisabled && !(!canSend && !busy) && 'opacity-40 shadow-none hover:brightness-100',
              )}
            >
              {(submitting || (cancelling && !canSend && busy)) ? (
                <Loader2 className="size-4 animate-spin" />
              ) : canSend || !busy ? (
                goalMode ? <Target className="size-4" /> : interruptMode ? <Zap className="size-4" /> : busy ? <Mail className="size-4" /> : <ArrowUp className="size-4 stroke-[2.4]" />
              ) : (
                <Square className="size-3.5 fill-current" />
              )}
            </Button>
          </div>
        </div>
      </div>
    </div>
  )
}

/** Test-only: get the current tiptap editor instance for integration tests. */
export function __getTestEditor() {
  return __testEditor
}

/**
 * isBangDraft mirrors the backend's bang-command rule
 * (agent/bang_command.go `isBangCommand`): the first non-space character is `!`
 * and a non-empty command follows it. `![...]` is markdown image syntax (a
 * pasted screenshot) and a bare `!` carries no command — neither is a bang
 * command, so neither shows the terminal-command hint.
 */
export function isBangDraft(text: string): boolean {
  const trimmed = text.trimStart()
  if (!trimmed.startsWith('!') || trimmed.startsWith('![')) return false
  return trimmed.slice(1).trim().length > 0
}
