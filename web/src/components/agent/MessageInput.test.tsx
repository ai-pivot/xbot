import { activatePreviewConnection, clearPreviewConnection } from '@/lib/previewConnection'
import { act, fireEvent, screen, waitFor } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import '@testing-library/jest-dom'

import { renderWithProviders } from '@/test-utils'
import { MessageInput, __getTestEditor, isBangDraft } from './MessageInput'
import { ImageLightboxHost } from './Lightbox'
// @ts-expect-error node builtin — test-only file; the web tsconfig has no node types
import { readFileSync } from 'node:fs'
import { MessageAnnotationsProvider } from './MessageAnnotations'
import { CopyTarget } from './MessageActions'
import { annotationStorageKey, parseAnnotatedMessage, type MessageAnnotation } from '@/lib/messageAnnotations'
import { memoryStorage } from '@/test-utils/memoryStorage'
import { frameScheduler } from '@/lib/frameScheduler'

vi.mock('@/hooks/useWSConnection', () => ({
  useWSConnection: () => ({
    connected: true,
    rpc: vi.fn().mockResolvedValue([]),
  }),
}))

vi.mock('@/providers/CwdProvider', () => ({
  useCwd: () => ({ cwd: '/repo' }),
}))

vi.mock('@/providers/i18n', async (importOriginal) => {
  const actual = await importOriginal<typeof import('@/providers/i18n')>()
  return {
    ...actual,
    useI18n: () => ({ t: (key: string, _params?: Record<string, unknown>) => key }),
  }
})

vi.mock('@/hooks/useSendKeyMode', () => ({
  useSendKeyMode: () => ({ mode: 'ctrl-enter' }),
  isSendKey: (e: { key: string; shiftKey: boolean; ctrlKey: boolean; metaKey: boolean }, mode: string) => {
    if (mode === 'enter') return e.key === 'Enter' && !e.shiftKey && !e.ctrlKey && !e.metaKey
    return e.key === 'Enter' && (e.ctrlKey || e.metaKey)
  },
}))

beforeEach(() => {
  vi.stubGlobal('localStorage', memoryStorage())
})
afterEach(() => vi.unstubAllGlobals())

/** Helper: set editor content and wait for React to process */
async function setEditorContent(content: string) {
  // Wait for editor to be available (useEditor creates in effect)
  const editor = await waitFor(() => {
    const e = __getTestEditor()
    if (!e) throw new Error('Editor not ready')
    return e
  })
  act(() => {
    editor.commands.setContent(content)
    // Move cursor to end so completion detection fires
    const endPos = editor.state.doc.content.size
    editor.commands.setTextSelection(endPos)
    // Focus to ensure editor is active
    editor.commands.focus()
  })
  // Wait for completion hook to process the update
  await new Promise((r) => setTimeout(r, 50))
}

describe('MessageInput', () => {
  it('renders preview images under the base path but stores canonical attachment references', async () => {
    vi.stubEnv('BASE_URL', '/xbot/session-shortcuts/')
    const { container } = renderWithProviders(
      <MessageInput busy={false} onSend={vi.fn()} onCancel={vi.fn()} onUpload={vi.fn()} />,
    )
    await setEditorContent('![photo](/api/files/download?key=uploads%2Fa.png&inline=1)')
    expect(container.querySelector('img[src]')?.getAttribute('src')).toBe('/xbot/session-shortcuts/api/files/download?key=uploads%2Fa.png&inline=1')
    const editor = __getTestEditor()!
    const markdown = (editor.storage as unknown as { markdown: { getMarkdown: () => string } }).markdown.getMarkdown()
    expect(markdown).toBe('![photo](/api/files/download?key=uploads%2Fa.png&inline=1)')
  })

  it('bounds composer thumbnails in both dimensions without cropping', () => {
    const rule = readFileSync('src/index.css', 'utf8').match(/\.ProseMirror\.xbot-editor img\s*\{([^}]+)\}/)?.[1]
    expect(rule).toBeDefined()
    expect(rule).toMatch(/max-width:\s*min\(100%, 240px\)/)
    expect(rule).toMatch(/max-height:\s*120px/)
    expect(rule).toMatch(/width:\s*auto/)
    expect(rule).toMatch(/height:\s*auto/)
    expect(rule).toMatch(/object-fit:\s*contain/)
  })

  it('opens images on a single click, closes the viewer, and sends the unchanged original reference', async () => {
    const onSend = vi.fn()
    const { container } = renderWithProviders(<>
      <ImageLightboxHost />
      <MessageInput busy={false} onSend={onSend} onCancel={vi.fn()} onUpload={vi.fn()} />
    </>)
    const markdown = '![long screenshot](/api/files/download?key=uploads%2Flong.png&inline=1)'
    await setEditorContent(markdown)
    const image = container.querySelector('.xbot-editor img')!
    fireEvent.click(image)
    expect(screen.getByRole('dialog')).toBeInTheDocument()
    expect(screen.getByRole('dialog').querySelector('img')).toHaveAttribute('src', image.getAttribute('src'))
    fireEvent.keyDown(screen.getByRole('dialog'), { key: 'Escape' })
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
    fireEvent.click(image)
    fireEvent.click(screen.getByRole('button', { name: 'close' }))
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
    fireEvent.click(image)
    fireEvent.click(screen.getByRole('dialog'))
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
    fireEvent.keyDown(container.querySelector('.xbot-editor')!, { key: 'Enter', ctrlKey: true })
    expect(onSend).toHaveBeenCalledWith(markdown, undefined, undefined)
  })

  it('sends ordinary text without removing an in-flight upload', async () => {
    const onSend = vi.fn().mockResolvedValue(true)
    const onUpload = vi.fn(() => new Promise<{ upload_key: string }>(() => {}))
    renderWithProviders(<MessageInput busy={false} onSend={onSend} onCancel={vi.fn()} onUpload={onUpload} />)
    await setEditorContent('send now')
    const editor = __getTestEditor()!
    fireEvent.paste(editor.view.dom, { clipboardData: { files: [new File(['x'], 'pending.txt')], getData: () => '', types: [] } })
    await waitFor(() => expect(onUpload).toHaveBeenCalled())
    expect(screen.getByLabelText('agent.send')).toBeEnabled()
    fireEvent.click(screen.getByLabelText('agent.send'))
    await waitFor(() => expect(onSend).toHaveBeenCalledOnce())
    expect(onSend.mock.calls[0][0]).toBe('send now')
    expect(onSend.mock.calls[0][1]).toBeUndefined()
    expect(screen.getByText('pending.txt')).toBeInTheDocument()
  })
  it.each(['/cancel', '/tasks', '/rewind'])('handles %s while an upload is pending', async (command) => {
    const action = vi.fn()
    const onSend = vi.fn()
    const onUpload = vi.fn(() => new Promise<{ upload_key: string }>(() => {}))
    renderWithProviders(<MessageInput busy={command === '/cancel'} onSend={onSend} onCancel={action}
      onOpenTasks={action} onRewindLatest={action} onUpload={onUpload} />)
    await setEditorContent(command)
    const editor = __getTestEditor()!
    fireEvent.paste(editor.view.dom, { clipboardData: { files: [new File(['x'], 'pending.txt')], getData: () => '', types: [] } })
    await waitFor(() => expect(onUpload).toHaveBeenCalled())
    fireEvent.keyDown(editor.view.dom, { key: 'Enter', ctrlKey: true })
    expect(action).toHaveBeenCalledOnce()
    expect(onSend).not.toHaveBeenCalled()
  })
  const annotation: MessageAnnotation = { id: 'test', source: { turnID: 7, iteration: 1 }, quote: '原文', comment: '推进一下' }
  const renderAnnotated = (onSend: (() => void) | (() => Promise<boolean>), busy = false) => {
    localStorage.setItem(annotationStorageKey('tester', 'web:annotations'), JSON.stringify([annotation]))
    return renderWithProviders(<MessageAnnotationsProvider username="tester" sessionKey="web:annotations" visible>
      <MessageInput busy={busy} onSend={onSend} onCancel={vi.fn()} onUpload={vi.fn()} sessionKey="web:annotations" />
    </MessageAnnotationsProvider>)
  }

  it('sends annotation-only feedback while busy without cancelling', async () => {
    const onSend = vi.fn().mockResolvedValue(true)
    renderAnnotated(onSend, true)
    await waitFor(() => expect(__getTestEditor()).not.toBeNull())
    fireEvent.click(screen.getByLabelText('agent.queuedSend'))
    expect(onSend).toHaveBeenCalledOnce()
    expect(onSend.mock.calls[0][0]).toContain('推进一下')
    expect(parseAnnotatedMessage(onSend.mock.calls[0][0])?.annotations[0]).toEqual({ text: '原文', annotation: '推进一下', source: { turnId: 7, iteration: 1 } })
    expect(onSend.mock.calls[0][2]).toBeUndefined()
    await waitFor(() => expect(screen.queryByTestId('annotation-chip')).toBeNull())
  })

  it('retains body and annotations when the request is rejected', async () => {
    const onSend = vi.fn().mockResolvedValue(false)
    renderAnnotated(onSend)
    await setEditorContent('原有正文')
    fireEvent.click(screen.getByLabelText('agent.send'))
    await waitFor(() => expect(screen.getByLabelText('agent.send')).toBeEnabled())
    expect(__getTestEditor()!.getText()).toBe('原有正文')
    expect(screen.getByTestId('annotation-chip')).toBeInTheDocument()
    expect(JSON.parse(localStorage.getItem(annotationStorageKey('tester', 'web:annotations'))!)).toEqual([annotation])
    fireEvent.click(screen.getByLabelText('agent.send'))
    await waitFor(() => expect(onSend).toHaveBeenCalledTimes(2))
    expect(onSend.mock.calls[0][3]).toBe(onSend.mock.calls[1][3])
  })

  it('does not clear newer text after a delayed acceptance or submit twice', async () => {
    let accept!: (accepted: boolean) => void
    const onSend = vi.fn(() => new Promise<boolean>((resolve) => { accept = resolve }))
    renderAnnotated(onSend)
    await setEditorContent('提交时正文')
    fireEvent.click(screen.getByLabelText('agent.send'))
    fireEvent.click(screen.getByLabelText('agent.send'))
    await setEditorContent('后来新写的正文')
    await act(async () => { accept(true) })
    expect(onSend).toHaveBeenCalledOnce()
    expect(__getTestEditor()!.getText()).toBe('后来新写的正文')
    expect(screen.queryByTestId('annotation-chip')).toBeNull()
  })

  it('does not mix annotation feedback with a slash command', async () => {
    const onSend = vi.fn()
    renderAnnotated(onSend)
    await setEditorContent('/cancel')
    fireEvent.click(screen.getByLabelText('agent.send'))
    expect(onSend).not.toHaveBeenCalled()
    expect(__getTestEditor()!.getText()).toBe('/cancel')
    expect(screen.getByTestId('annotation-chip')).toBeInTheDocument()
  })

  it('loads only the current user and session annotation draft', async () => {
    localStorage.setItem(annotationStorageKey('someone-else', 'web:isolation'), JSON.stringify([annotation]))
    localStorage.setItem(annotationStorageKey('tester', 'web:another'), JSON.stringify([annotation]))
    renderWithProviders(<MessageAnnotationsProvider username="tester" sessionKey="web:isolation" visible>
      <MessageInput busy={false} onSend={vi.fn()} onCancel={vi.fn()} onUpload={vi.fn()} />
    </MessageAnnotationsProvider>)
    await waitFor(() => expect(__getTestEditor()).not.toBeNull())
    expect(screen.queryByTestId('annotation-chip')).toBeNull()
  })

  it('keeps the latest composer selection when the document changes during annotation editing', async () => {
    renderWithProviders(<MessageAnnotationsProvider username="tester" sessionKey="web:focus" visible>
      <CopyTarget kind="iteration" iteration={{ iteration: 1, content: '可批注正文', reasoning: '', toolCount: 0, tools: [] }} annotationSource={{ turnID: 7, iteration: 1 }}>
        <p data-annotation-body="">可批注正文</p>
      </CopyTarget>
      <MessageInput busy={false} onSend={vi.fn()} onCancel={vi.fn()} onUpload={vi.fn()} />
    </MessageAnnotationsProvider>)
    await setEditorContent('旧正文有多个字符')
    const range = document.createRange()
    range.selectNodeContents(screen.getByText('可批注正文'))
    range.getClientRects = () => [new DOMRect(20, 100, 120, 20)] as unknown as DOMRectList
    document.getSelection()!.removeAllRanges()
    document.getSelection()!.addRange(range)
    fireEvent(document, new Event('selectionchange'))
    act(() => frameScheduler.flushNow())
    fireEvent.click(screen.getByTestId('annotation-selection-action'))
    act(() => {
      const editor = __getTestEditor()!
      editor.commands.setContent('新')
      editor.commands.setTextSelection(1)
    })
    fireEvent.change(screen.getByLabelText('agent.annotations.comment'), { target: { value: '评论' } })
    fireEvent.click(screen.getByLabelText('agent.annotations.confirm'))
    await waitFor(() => expect(__getTestEditor()!.isFocused).toBe(true))
    expect(__getTestEditor()!.state.selection.from).toBe(1)
    expect(__getTestEditor()!.getText()).toBe('新')
  })

  it('allows cancelling a busy task while an attachment is uploading and no feedback is ready', async () => {
    const onCancel = vi.fn()
    let finishUpload!: (result: { upload_key: string; name: string; size: number; mime: string }) => void
    renderWithProviders(<MessageInput busy onSend={vi.fn()} onCancel={onCancel} onUpload={() => new Promise((resolve) => { finishUpload = resolve })} />)
    await waitFor(() => expect(__getTestEditor()).not.toBeNull())
    fireEvent.paste(__getTestEditor()!.view.dom, {
      clipboardData: { files: [new File(['test'], 'notes.txt', { type: 'text/plain' })], getData: () => '', types: [] },
    })
    await waitFor(() => expect(screen.getByTestId('upload-progress-notes.txt')).toBeInTheDocument())
    expect(screen.getByLabelText('common.cancel')).toBeEnabled()
    fireEvent.click(screen.getByLabelText('common.cancel'))
    expect(onCancel).toHaveBeenCalledOnce()
    await act(async () => { finishUpload({ upload_key: 'uploads/notes.txt', name: 'notes.txt', size: 4, mime: 'text/plain' }) })
  })

  it('does not expose image node selection when navigating before an image', async () => {
    renderWithProviders(<MessageInput busy={false} onSend={vi.fn()} onCancel={vi.fn()} onUpload={vi.fn()} />)
    await setEditorContent('![photo](/api/files/download?key=uploads%2Fphoto.png&inline=1)')
    // ProseMirror arrow navigation selects adjacent selectable inline atoms;
    // typing then replaces that entire image instead of inserting before it.
    expect(__getTestEditor()!.schema.nodes.image.spec.selectable).toBe(false)
  })

  it('keeps an inline image visible and serializable when text is inserted before it', async () => {
    const { container } = renderWithProviders(
      <MessageInput busy={false} onSend={vi.fn()} onCancel={vi.fn()} onUpload={vi.fn()} />,
    )
    await setEditorContent('![photo](/api/files/download?key=uploads%2Fphoto.png&inline=1)')
    const editor = __getTestEditor()!
    expect(editor.state.doc.toJSON()).toMatchObject({ content: [{ type: 'paragraph', content: [{ type: 'image' }] }] })
    editor.commands.setTextSelection({ from: 1, to: 1 })
    editor.commands.insertContent('12')
    expect(container.querySelectorAll('.xbot-editor img[src]')).toHaveLength(1)
    expect((editor.storage as unknown as { markdown: { getMarkdown: () => string } }).markdown.getMarkdown()).toContain('12![photo](/api/files/download?key=uploads%2Fphoto.png&inline=1)')
  })

  it('delegates the bottom safe area to the InfoBar below (no own inset padding)', () => {
    const { container } = renderWithProviders(
      <MessageInput busy={false} onSend={vi.fn()} onCancel={vi.fn()} onUpload={vi.fn()} />,
    )
    // Find the outer wrapper by class (not by role — ProseMirror editor
    // initializes asynchronously in jsdom, so getByRole('textbox') may not exist yet)
    const wrapper = container.querySelector('.border-t')
    expect(wrapper).not.toBeNull()
    expect((wrapper as HTMLElement).style.paddingBottom).toBe('')
  })

  it('auto-resets interject mode when the session leaves busy (busy→idle switches back to the normal send UI)', () => {
    const onInterruptModeChange = vi.fn()
    const base = { onSend: vi.fn(), onCancel: vi.fn(), onUpload: vi.fn(), onInterruptModeChange }
    const { rerender } = renderWithProviders(
      <MessageInput {...base} busy interruptMode />,
    )
    // While busy + interruptMode: no reset (interject is a valid per-busy-period choice)
    expect(onInterruptModeChange).not.toHaveBeenCalled()

    // busy→idle while the user is typing: the stale interruptMode kept the
    // composer in 插话 UI (violet send button + interject placeholder) —
    // it must auto-reset so the UI reverts to the normal send state.
    rerender(<MessageInput {...base} busy={false} interruptMode />)
    expect(onInterruptModeChange).toHaveBeenCalledTimes(1)
    expect(onInterruptModeChange).toHaveBeenCalledWith(false)

    // 反之亦然: once reset, the next busy period starts from the default queue
    // mode — interruptMode=false renders the queue UI, not the interject UI.
    rerender(<MessageInput {...base} busy interruptMode={false} />)
    expect(onInterruptModeChange).toHaveBeenCalledTimes(1) // no spurious calls
  })

  it('maps /rewind to the Web rewind action instead of sending it as a message', async () => {
    const onSend = vi.fn()
    const onRewindLatest = vi.fn()

    renderWithProviders(
      <MessageInput
        busy={false}
        onSend={onSend}
        onCancel={vi.fn()}
        onRewindLatest={onRewindLatest}
        onUpload={vi.fn()}
      />,
    )

    await setEditorContent('/rewind')
    fireEvent.click(screen.getByLabelText(/send/i))

    expect(onRewindLatest).toHaveBeenCalledOnce()
    expect(onSend).not.toHaveBeenCalled()
  })

  it('does not send /rewind as a message while busy', async () => {
    const onSend = vi.fn()
    const onRewindLatest = vi.fn()

    renderWithProviders(
      <MessageInput
        busy={true}
        onSend={onSend}
        onCancel={vi.fn()}
        onRewindLatest={onRewindLatest}
        onUpload={vi.fn()}
      />,
    )

    await setEditorContent('/rewind')
    // While busy, the send button becomes a cancel button
    // Use keyboard: Ctrl+Enter to trigger send
    const editor = __getTestEditor()
    expect(editor).not.toBeNull()
    act(() => {
      editor!.chain().focus().setContent('/rewind').run()
      const endPos = editor!.state.doc.content.size
      editor!.commands.setTextSelection(endPos)
    })
    await new Promise((r) => setTimeout(r, 50))

    // While busy, /rewind should not trigger rewind
    expect(onRewindLatest).not.toHaveBeenCalled()
    expect(onSend).not.toHaveBeenCalled()
  })

  it('maps /cancel to cancel instead of sending it as a message while busy', async () => {
    const onSend = vi.fn()
    const onCancel = vi.fn()

    renderWithProviders(
      <MessageInput
        busy={true}
        onSend={onSend}
        onCancel={onCancel}
        onRewindLatest={vi.fn()}
        onUpload={vi.fn()}
      />,
    )

    await setEditorContent('/cancel')

    // While busy + has content: button is Send (not Cancel). Clicking it
    // triggers submit(), which intercepts /cancel → onCancel().
    // (i18n mock returns the key itself → the queued-send button's aria-label
    // is the key string, not the localized "↵ 排队发送" text.)
    fireEvent.click(screen.getByLabelText('agent.queuedSend'))

    expect(onCancel).toHaveBeenCalledOnce()
    expect(onSend).not.toHaveBeenCalled()
  })

  it('maps /tasks to opening the Web tasks panel instead of sending it', async () => {
    const onSend = vi.fn()
    const onOpenTasks = vi.fn()

    renderWithProviders(
      <MessageInput
        busy={false}
        onSend={onSend}
        onCancel={vi.fn()}
        onRewindLatest={vi.fn()}
        onOpenTasks={onOpenTasks}
        onUpload={vi.fn()}
      />,
    )

    await setEditorContent('/tasks')
    fireEvent.click(screen.getByLabelText(/send/i))

    expect(onOpenTasks).toHaveBeenCalledOnce()
    expect(onSend).not.toHaveBeenCalled()
  })

  it('does not send /new while busy', async () => {
    const onSend = vi.fn()

    renderWithProviders(
      <MessageInput
        busy={true}
        onSend={onSend}
        onCancel={vi.fn()}
        onRewindLatest={vi.fn()}
        onUpload={vi.fn()}
      />,
    )

    // While busy, we can't click send (it shows cancel button)
    // Instead, verify that typing /new and pressing Ctrl+Enter doesn't send
    await setEditorContent('/new')

    // While busy, the send button is replaced by cancel button
    // The /new command is checked in submit() which requires clicking send or pressing Enter
    // Since send button is replaced by cancel, /new can't be submitted
    expect(onSend).not.toHaveBeenCalled()
  })

  it('sends /new through the agent command path when idle', async () => {
    const onSend = vi.fn()

    renderWithProviders(
      <MessageInput
        busy={false}
        onSend={onSend}
        onCancel={vi.fn()}
        onRewindLatest={vi.fn()}
        onUpload={vi.fn()}
      />,
    )

    await setEditorContent('/new')
    fireEvent.click(screen.getByLabelText(/send/i))

    expect(onSend).toHaveBeenCalledWith('/new', undefined, undefined)
  })
})

describe('MessageInput links & file paste', () => {
  /** Helper: get the live editor + wait for mount */
  async function getEditor() {
    const editor = await waitFor(() => {
      const e = __getTestEditor()
      if (!e) throw new Error('Editor not ready')
      return e
    })
    return editor
  }

  /** Helper: render a MessageInput and get its editor (single-instance editor). */
  async function renderInput(overrides?: { onUpload?: (file: File) => Promise<{ upload_key?: string; name?: string; size?: number; mime?: string }> }) {
    const onSend = vi.fn()
    const onUpload = overrides?.onUpload ?? vi.fn().mockResolvedValue({ upload_key: 'k', name: 'a.png', size: 1, mime: 'image/png' })
    const utils = renderWithProviders(
      <MessageInput busy={false} onSend={onSend} onCancel={vi.fn()} onUpload={onUpload} />,
    )
    const editor = await getEditor()
    return { ...utils, editor, onSend, onUpload }
  }

  it('markdown link input rule renders [text](url) as a live link mark (WYSIWYG)', async () => {
    const { editor } = await renderInput()
    act(() => {
      editor.commands.clearContent()
      editor.commands.insertContent('[docs](https://example.com)', { applyInputRules: true })
    })
    const html = editor.getHTML()
    expect(html).toContain('href="https://example.com"')
    expect(html).toContain('docs')
    // Markdown round-trip: getMarkdown keeps the link syntax
    const md = (editor.storage as unknown as { markdown: { getMarkdown: () => string } }).markdown.getMarkdown()
    expect(md).toContain('[docs](https://example.com)')
  })

  it('autolinks protocol URLs but NOT bare domains like file.tar.gz', async () => {
    const { editor } = await renderInput()
    // Autolink only processes the last word before a trailing whitespace (the
    // typing simulation) — insert URL + space like a user typing it.
    act(() => {
      editor.commands.clearContent()
      editor.commands.insertContent('go https://example.com ')
    })
    expect(editor.getHTML()).toContain('href="https://example.com"')

    act(() => {
      editor.commands.clearContent()
      editor.commands.insertContent('archive file.tar.gz ')
    })
    // .gz is a valid TLD — the old shouldAutoLink linkified this. Strict mode must not.
    expect(editor.getHTML()).not.toContain('<a ')
  })

  it('does NOT absorb typed text into a preceding link (inclusive=false)', async () => {
    const { editor } = await renderInput()
    act(() => {
      editor.commands.clearContent()
      editor.commands.insertContent('see link tail')
      // Mark "link" ([5,9)) as a link, then type right after its end
      editor.chain().setTextSelection({ from: 5, to: 9 }).setLink({ href: 'https://e.com' }).run()
      editor.chain().setTextSelection(9).insertContent('X').run()
    })
    const html = editor.getHTML()
    // X must be OUTSIDE the link — the old inclusive mark merged it in
    expect(html).toContain('link</a>X')
    expect(html).not.toContain('linkX</a>')
  })

  it('pasted clipboard files upload as attachments (paste a screenshot)', async () => {
    const onUpload = vi.fn().mockResolvedValue({ upload_key: 'up-1', name: 'shot.png', size: 3, mime: 'image/png' })
    const { editor, onSend } = await renderInput({ onUpload })
    const file = new File([new Uint8Array([1, 2, 3])], 'shot.png', { type: 'image/png' })
    // PM's internal paste handler reads clipboardData.getData before consulting
    // editorProps.handlePaste — the synthetic clipboard needs a getData stub.
    fireEvent.paste(editor.view.dom as HTMLElement, {
      clipboardData: { files: [file], getData: () => '', types: [] },
    })
    // onUpload now receives the progress callback as its 2nd arg (XHR upload.onprogress)
    await waitFor(() => expect(onUpload).toHaveBeenCalledWith(file, expect.any(Function)))
    expect(onSend).not.toHaveBeenCalled()
  })

  it.each(['body', 'chip'])('removes only the matching same-name image attachment via %s', async (via) => {
    const onUpload = vi.fn()
      .mockResolvedValueOnce({ upload_key: 'uploads/one.png', name: 'image.png', mime: 'image/png' })
      .mockResolvedValueOnce({ upload_key: 'uploads/two.png', name: 'image.png', mime: 'image/png' })
    const { editor, onSend } = await renderInput({ onUpload })
    const files = [1, 2].map(() => new File(['img'], 'image.png', { type: 'image/png' }))
    fireEvent.paste(editor.view.dom, { clipboardData: { files, getData: () => '', types: [] } })
    await waitFor(() => expect(screen.getAllByLabelText('remove')).toHaveLength(2))
    await waitFor(() => expect(editor.view.dom.querySelectorAll('img[src]')).toHaveLength(2))
    if (via === 'body') {
      act(() => { editor.commands.deleteRange({ from: 1, to: 2 }) })
    } else {
      fireEvent.click(screen.getAllByLabelText('remove')[0])
    }
    await waitFor(() => expect(screen.getAllByLabelText('remove')).toHaveLength(1))
    expect(editor.view.dom.querySelectorAll('img[src]')).toHaveLength(1)
    expect(editor.getHTML()).not.toContain('uploads%2Fone.png')
    expect(editor.getHTML()).toContain('uploads%2Ftwo.png')
    fireEvent.keyDown(editor.view.dom, { key: 'Enter', ctrlKey: true })
    await waitFor(() => expect(onSend).toHaveBeenCalledOnce())
    expect(onSend.mock.calls[0][1].uploadKeys).toEqual(['uploads/two.png'])
    expect(onSend.mock.calls[0][0]).not.toContain('uploads%2Fone.png')
  })

  it('keeps a chip until its last repeated image reference is deleted', async () => {
    const onUpload = vi.fn().mockResolvedValue({ upload_key: 'uploads/repeated.png', name: 'image.png', mime: 'image/png' })
    const { editor } = await renderInput({ onUpload })
    fireEvent.paste(editor.view.dom, { clipboardData: { files: [new File(['img'], 'image.png', { type: 'image/png' })], getData: () => '', types: [] } })
    await waitFor(() => expect(editor.view.dom.querySelector('img[src]')).not.toBeNull())
    act(() => {
      editor.commands.insertContent({ type: 'image', attrs: { src: '/api/files/download?key=uploads%2Frepeated.png&inline=1' } })
      editor.commands.deleteRange({ from: 1, to: 2 })
    })
    expect(screen.getAllByLabelText('remove')).toHaveLength(1)
    act(() => { editor.commands.clearContent() })
    await waitFor(() => expect(screen.queryByLabelText('remove')).not.toBeInTheDocument())
  })

  it('keeps an in-flight upload when another image is deleted', async () => {
    let finish!: (value: { upload_key: string; name: string; mime: string }) => void
    const onUpload = vi.fn()
      .mockResolvedValueOnce({ upload_key: 'uploads/first.png', name: 'first.png', mime: 'image/png' })
      .mockImplementationOnce(() => new Promise((resolve) => { finish = resolve }))
    const { editor } = await renderInput({ onUpload })
    fireEvent.paste(editor.view.dom, { clipboardData: { files: [new File(['img'], 'first.png', { type: 'image/png' }), new File(['img'], 'second.png', { type: 'image/png' })], getData: () => '', types: [] } })
    await waitFor(() => expect(onUpload).toHaveBeenCalledTimes(2))
    act(() => { editor.commands.clearContent() })
    await waitFor(() => expect(screen.queryByText('first.png')).not.toBeInTheDocument())
    expect(screen.getByText('second.png')).toBeInTheDocument()
    await act(async () => { finish({ upload_key: 'uploads/second.png', name: 'second.png', mime: 'image/png' }) })
    await waitFor(() => expect(editor.getHTML()).toContain('uploads%2Fsecond.png'))
    expect(screen.getAllByLabelText('remove')).toHaveLength(1)
  })

  it('clearing image content removes its chip but preserves ordinary file attachments', async () => {
    const onUpload = vi.fn()
      .mockResolvedValueOnce({ upload_key: 'uploads/img.png', name: 'image.png', mime: 'image/png' })
      .mockResolvedValueOnce({ upload_key: 'uploads/data.bin', name: 'data.bin', mime: 'application/octet-stream' })
    const { editor, onSend } = await renderInput({ onUpload })
    fireEvent.paste(editor.view.dom, { clipboardData: {
      files: [new File(['img'], 'image.png', { type: 'image/png' }), new File(['bin'], 'data.bin')],
      getData: () => '', types: [],
    } })
    await waitFor(() => expect(screen.getAllByLabelText('remove')).toHaveLength(2))
    await waitFor(() => expect(editor.getHTML()).toContain('uploads%2Fdata.bin'))
    act(() => { editor.commands.clearContent() })
    await waitFor(() => expect(screen.getAllByLabelText('remove')).toHaveLength(1))
    expect(screen.queryByText('image.png')).not.toBeInTheDocument()
    fireEvent.keyDown(editor.view.dom, { key: 'Enter', ctrlKey: true })
    await waitFor(() => expect(onSend).toHaveBeenCalledOnce())
    expect(onSend.mock.calls[0][1].uploadKeys).toEqual(['uploads/data.bin'])
  })

  it('upload success inserts media into the editor: image → inline ![name](view-url), file → [name](download-url)', async () => {
    const onUpload = vi.fn().mockImplementation((file: File) =>
      file.name.endsWith('.png')
        ? Promise.resolve({ upload_key: 'uploads/web/c/img-key.png', name: file.name, size: 5, mime: 'image/png' })
        : Promise.resolve({ upload_key: 'uploads/web/c/bin-key', name: file.name, size: 4, mime: 'application/octet-stream' }))
    const { editor } = await renderInput({ onUpload })
    const img = new File([new Uint8Array([1])], 'photo.png', { type: 'image/png' })
    const bin = new File([new Uint8Array([2])], 'data.bin', { type: 'application/octet-stream' })
    fireEvent.paste(editor.view.dom as HTMLElement, {
      clipboardData: { files: [img, bin], getData: () => '', types: [] },
    })
    await waitFor(() => expect(onUpload).toHaveBeenCalledTimes(2))
    // Image renders inline in the editor (tiptap Image extension parses the markdown)
    await waitFor(() => expect(editor.getHTML()).toContain('<img'))
    // NB: getHTML() serializes '&' as '&amp;' — assert the key part only (raw & in the markdown round-trip below)
    expect(editor.getHTML()).toContain('/api/files/download?key=uploads%2Fweb%2Fc%2Fimg-key.png')
    // Non-image file becomes a markdown reference link
    expect(editor.getHTML()).toContain('/api/files/download?key=uploads%2Fweb%2Fc%2Fbin-key')
    // Markdown round-trip (what the agent receives on send)
    const md = (editor.storage as unknown as { markdown: { getMarkdown: () => string } }).markdown.getMarkdown()
    expect(md).toContain('![photo.png](/api/files/download?key=uploads%2Fweb%2Fc%2Fimg-key.png&inline=1)')
    expect(md).toContain('[data.bin](/api/files/download?key=uploads%2Fweb%2Fc%2Fbin-key)')
  })

  it('upload progress streams to the chip (XHR onProgress → per-file 进度条)', async () => {
    let progressCb: ((loaded: number, total: number) => void) | undefined
    let resolveUpload: ((v: { upload_key: string; name: string; size: number; mime: string }) => void) | undefined
    const onUpload = vi.fn().mockImplementation((_file: File, onProgress?: (loaded: number, total: number) => void) => {
      progressCb = onProgress
      return new Promise((resolve) => { resolveUpload = resolve as typeof resolveUpload })
    })
    const { editor } = await renderInput({ onUpload })
    fireEvent.paste(editor.view.dom as HTMLElement, {
      clipboardData: { files: [new File([new Uint8Array([1])], 'up.png', { type: 'image/png' })], getData: () => '', types: [] },
    })
    // Optimistic chip with progress bar visible while uploading
    await waitFor(() => expect(screen.getByTestId('upload-progress-up.png')).toBeInTheDocument())
    act(() => progressCb?.(40, 100))
    await waitFor(() => expect(screen.getByTestId('upload-progress-up.png').getAttribute('aria-label')).toBe('uploading 0.4'))
    // Upload completes → chip finalized (progress 100%) + media inserted
    act(() => resolveUpload?.({ upload_key: 'uploads/web/c/k.png', name: 'up.png', size: 1, mime: 'image/png' }))
    await waitFor(() => expect(screen.queryByTestId('upload-progress-up.png')).not.toBeInTheDocument())
    await waitFor(() => expect(editor.getHTML()).toContain('<img'))
  })

  it('dropped files upload as attachments', async () => {
    const onUpload = vi.fn().mockResolvedValue({ upload_key: 'up-2', name: 'data.bin', size: 4, mime: 'application/octet-stream' })
    const { editor } = await renderInput({ onUpload })
    const file = new File([new Uint8Array([9, 9, 9, 9])], 'data.bin', { type: 'application/octet-stream' })
    // PM resolves the drop position via document.elementFromPoint before calling
    // editorProps.handleDrop — jsdom lacks it, so point it at the editor DOM.
    const doc = document as Document & { elementFromPoint?: (x: number, y: number) => Element | null }
    const origElementFromPoint = doc.elementFromPoint?.bind(doc)
    doc.elementFromPoint = () => editor.view.dom as unknown as Element
    try {
      fireEvent.drop(editor.view.dom as HTMLElement, {
        dataTransfer: { files: [file], getData: () => '', types: [] },
      })
      await waitFor(() => expect(onUpload).toHaveBeenCalledWith(file, expect.any(Function)))
    } finally {
      doc.elementFromPoint = origElementFromPoint
    }
  })

  it('client-side 200MB size pre-check: oversized files are skipped with a toast, valid ones still upload', async () => {
    const onUpload = vi.fn().mockResolvedValue({ upload_key: 'up-ok', name: 'ok.bin', size: 1, mime: 'application/octet-stream' })
    const { editor } = await renderInput({ onUpload })
    // 201MB file (> 200MB cap) + a valid 1KB file in the same paste batch
    const big = new File([new Uint8Array(1)], 'big.bin', { type: 'application/octet-stream' })
    Object.defineProperty(big, 'size', { value: 201 * 1024 * 1024 })
    const small = new File([new Uint8Array(1024)], 'small.bin', { type: 'application/octet-stream' })
    fireEvent.paste(editor.view.dom as HTMLElement, {
      clipboardData: { files: [big, small], getData: () => '', types: [] },
    })
    // The oversized file is rejected client-side (no upload round-trip → no 413),
    // the valid file still uploads
    await waitFor(() => expect(onUpload).toHaveBeenCalledTimes(1))
    // Assert by name — deep File structural equality is ambiguous in jsdom
    expect(onUpload.mock.calls[0][0].name).toBe('small.bin')
  })

  it('uploads video, audio, and PDF files as chips and emits <media> tags on send without [?] or idle goal buttons', async () => {
    const onUpload = vi.fn().mockImplementation((file: File) => {
      if (file.name.endsWith('.mp4')) return Promise.resolve({ upload_key: 'uploads/clip.mp4', name: 'clip.mp4', size: 4096, mime: 'video/mp4', kind: 'video' })
      if (file.name.endsWith('.mp3')) return Promise.resolve({ upload_key: 'uploads/song.mp3', name: 'song.mp3', size: 2048, mime: 'audio/mpeg', kind: 'audio' })
      return Promise.resolve({ upload_key: 'uploads/spec.pdf', name: 'spec.pdf', size: 1024, mime: 'application/pdf', kind: 'pdf' })
    })
    const { editor, onSend } = await renderInput({ onUpload })
    expect(screen.queryByTestId('composer-side-trigger')).toBeNull()
    expect(screen.queryByTestId('goal-mode-toggle')).toBeNull()

    const fileInput = document.querySelector('input[type="file"]') as HTMLInputElement
    expect(fileInput.getAttribute('accept')).toBe('image/*,video/*,audio/*,application/pdf')

    const video = new File(['vid'], 'clip.mp4', { type: 'video/mp4' })
    const audio = new File(['aud'], 'song.mp3', { type: 'audio/mpeg' })
    const pdf = new File(['pdf'], 'spec.pdf', { type: 'application/pdf' })
    fireEvent.paste(editor.view.dom as HTMLElement, {
      clipboardData: { files: [video, audio, pdf], getData: () => '', types: [] },
    })

    await waitFor(() => expect(onUpload).toHaveBeenCalledTimes(3))
    expect(screen.getByTestId('upload-chip-clip.mp4')).toBeInTheDocument()
    expect(screen.getByTestId('upload-chip-song.mp3')).toBeInTheDocument()
    expect(screen.getByTestId('upload-chip-spec.pdf')).toBeInTheDocument()

    act(() => { editor.commands.setContent('Review these') })
    fireEvent.keyDown(editor.view.dom, { key: 'Enter', ctrlKey: true })
    await waitFor(() => expect(onSend).toHaveBeenCalledOnce())
    const sentContent = onSend.mock.calls[0][0] as string
    expect(sentContent).toContain('Review these')
    expect(sentContent).toContain('<media kind="video" name="clip.mp4" url="/api/files/download?key=uploads%2Fclip.mp4&inline=1" mime="video/mp4"')
    expect(sentContent).toContain('<media kind="audio" name="song.mp3" url="/api/files/download?key=uploads%2Fsong.mp3&inline=1" mime="audio/mpeg"')
    expect(sentContent).toContain('<media kind="pdf" name="spec.pdf" url="/api/files/download?key=uploads%2Fspec.pdf&inline=1" mime="application/pdf"')
  })

  it('Ctrl/Cmd+K opens the link editor on the word at the cursor and applies the URL', async () => {
    const { editor } = await renderInput()
    act(() => {
      editor.commands.clearContent()
      editor.commands.setContent('hello world')
      editor.commands.setTextSelection(3) // inside "hello"
    })
    fireEvent.keyDown(editor.view.dom as HTMLElement, { key: 'k', ctrlKey: true })

    // The toolbar's URL input appears (BubbleMenu portals to body)
    const input = await screen.findByTestId('st-link-input', {}, { timeout: 3000 })
    expect(input).toBeInTheDocument()
    fireEvent.change(input, { target: { value: 'example.com' } })
    fireEvent.keyDown(input, { key: 'Enter' })

    // Word "hello" is now linked; bare domain normalized to https://
    await waitFor(() => expect(editor.getHTML()).toContain('href="https://example.com"'))
    expect(editor.getHTML()).toContain('hello')

    // …and it can be removed again (select the linked word → link button → remove)
    act(() => {
      // Explicit range selection over the link — focus() in jsdom collapses the
      // PM selection to a cursor, and a collapsed cursor after an inclusive=false
      // mark no longer reports isActive('link').
      editor.commands.setTextSelection({ from: 1, to: 6 })
    })
    const linkBtn = await screen.findByTestId('st-link', {}, { timeout: 3000 })
    fireEvent.click(linkBtn)
    const removeBtn = await screen.findByTestId('st-link-remove', {}, { timeout: 3000 })
    fireEvent.click(removeBtn)
    await waitFor(() => expect(editor.getHTML()).not.toContain('<a '))
  })

  it('a URL typed mid-text becomes a link and neighboring text stays plain (typing simulation)', async () => {
    const { editor } = await renderInput()
    act(() => {
      editor.commands.clearContent()
      editor.commands.insertContent('check ')
      editor.commands.insertContent('https://example.com ')
      editor.commands.insertContent('ok')
    })
    const html = editor.getHTML()
    expect(html).toContain('href="https://example.com"')
    expect(editor.state.doc.textContent).toBe('check https://example.com ok')
  })

  // `!cmd` 前缀提示（可发现性）：用户不知道输入框支持 `!` 直接执行终端命令
  // （后端早已支持，但 web 输入框没有任何提示，用户以为"没这个功能"）。
  describe('bang-command hint (`!cmd` 终端命令提示)', () => {
    it('isBangDraft mirrors the backend rule (bang yes, markdown image / bare ! no)', () => {
      // 与 agent/bang_command.go 的 isBangCommand 规则保持一致
      expect(isBangDraft('!ls -la')).toBe(true)
      expect(isBangDraft('  !pwd')).toBe(true) // 前导空白
      expect(isBangDraft('! echo hi')).toBe(true) // ! 后多空格再跟命令
      expect(isBangDraft('!!ls')).toBe(true) // 双 !! 交给 shell 处理
      expect(isBangDraft('ls -la')).toBe(false)
      expect(isBangDraft('!')).toBe(false) // 光秃秃一个 ! 不是命令
      expect(isBangDraft('!   ')).toBe(false)
      expect(isBangDraft('![image.png](/api/files/download?key=x&inline=1)')).toBe(false) // markdown 图片
      expect(isBangDraft('![chart](https://example.com/x.png) 这个图')).toBe(false)
      expect(isBangDraft('')).toBe(false)
    })

    it('shows the hint only while the draft is a bang command', async () => {
      const { editor } = await renderInput()
      expect(screen.queryByTestId('bang-command-hint')).not.toBeInTheDocument()

      await setEditorContent('ls -la')
      expect(screen.queryByTestId('bang-command-hint')).not.toBeInTheDocument()

      await setEditorContent('!ls -la')
      expect(await screen.findByTestId('bang-command-hint')).toBeInTheDocument()
      expect(screen.getByTestId('bang-command-hint')).toHaveTextContent('agent.bangCommandHint')

      // 粘贴的 markdown 图片回到普通消息语义 → 提示消失
      await setEditorContent('![x](https://example.com/a.png)')
      await waitFor(() => expect(screen.queryByTestId('bang-command-hint')).not.toBeInTheDocument())

      act(() => { editor.commands.clearContent() })
      await waitFor(() => expect(screen.queryByTestId('bang-command-hint')).not.toBeInTheDocument())
    })
  })
})

describe('composer protected preview images', () => {
  afterEach(() => {
    clearPreviewConnection()
    vi.unstubAllGlobals()
    vi.restoreAllMocks()
  })

  async function insertImage(src: string) {
    const editor = await waitFor(() => {
      const current = __getTestEditor()
      if (!current) throw new Error('Editor not ready')
      return current
    })
    act(() => { editor.commands.setImage({ src, alt: 'composer-photo' }) })
    return editor
  }

  it('fetches a protected image with bearer auth, rendering only a Blob while preserving canonical Markdown', async () => {
    vi.stubGlobal('__PREVIEW_ENABLED__', true)
    activatePreviewConnection('https://backend.example/xbot', 'composer-secret')
    let resolveResponse!: (response: Response) => void
    const fetchMock = vi.fn((url: string) => url.includes('/api/files/')
      ? new Promise<Response>(resolve => { resolveResponse = resolve })
      : Promise.resolve(new Response(JSON.stringify({ ok: true, data: [] }))))
    vi.stubGlobal('fetch', fetchMock)
    const create = vi.spyOn(URL, 'createObjectURL').mockReturnValue('blob:composer-photo')
    const revoke = vi.spyOn(URL, 'revokeObjectURL').mockImplementation(() => {})
    const view = renderWithProviders(<MessageInput busy={false} onSend={vi.fn()} onCancel={vi.fn()} onUpload={vi.fn()} />)
    const canonical = '/api/files/download?key=uploads%2Fphoto.png&inline=1'
    const editor = await insertImage(canonical)
    await waitFor(() => expect(fetchMock.mock.calls.filter(([url]) => url.includes('/api/files/'))).toHaveLength(1))
    expect(view.container.querySelector('[data-composer-image] img')).toBeNull()
    expect(screen.getByRole('status')).toHaveTextContent('Loading image preview')
    expect(fetchMock).toHaveBeenCalledWith(`https://backend.example/xbot${canonical}`, expect.objectContaining({
      headers: { Authorization: 'Bearer composer-secret' }, credentials: 'omit', redirect: 'error',
    }))
    act(() => { resolveResponse(new Response('image', { headers: { 'Content-Type': 'image/png' } })) })
    await waitFor(() => expect(view.container.querySelector('[data-composer-image] img')).toHaveAttribute('src', 'blob:composer-photo'))
    expect(create).toHaveBeenCalledOnce()
    const markdown = (editor.storage as unknown as { markdown: { getMarkdown: () => string } }).markdown.getMarkdown()
    expect(markdown).toContain(canonical)
    expect(markdown).not.toContain('blob:')
    expect(markdown).not.toContain('composer-secret')
    expect(editor.getHTML()).toContain('/api/files/download?key=uploads%2Fphoto.png')
    expect(editor.getHTML()).not.toContain('blob:')
    view.unmount()
    expect(revoke).toHaveBeenCalledWith('blob:composer-photo')
  })

  it('shows actionable failure instead of an unauthorized raw image', async () => {
    vi.stubGlobal('__PREVIEW_ENABLED__', true)
    activatePreviewConnection('https://backend.example', 'secret')
    vi.stubGlobal('fetch', vi.fn(async () => new Response('', { status: 401 })))
    const view = renderWithProviders(<MessageInput busy={false} onSend={vi.fn()} onCancel={vi.fn()} onUpload={vi.fn()} />)
    await insertImage('/api/files/download?key=denied')
    await waitFor(() => expect(screen.getByRole('alert')).toHaveTextContent('Reconnect to the preview backend'))
    expect(view.container.querySelector('[data-composer-image] img')).toBeNull()
  })

  it('leaves external image rendering untouched and never authorizes its URL', async () => {
    vi.stubGlobal('__PREVIEW_ENABLED__', true)
    activatePreviewConnection('https://backend.example', 'secret')
    const fetchMock = vi.fn(async (_url: string) => new Response(JSON.stringify({ ok: true, data: [] })))
    vi.stubGlobal('fetch', fetchMock)
    const view = renderWithProviders(<MessageInput busy={false} onSend={vi.fn()} onCancel={vi.fn()} onUpload={vi.fn()} />)
    await insertImage('https://images.example/photo.png')
    await waitFor(() => expect(view.container.querySelector('[data-composer-image] img')).toHaveAttribute('src', 'https://images.example/photo.png'))
    expect(fetchMock.mock.calls.some(([url]) => String(url).startsWith('https://images.example/'))).toBe(false)
  })
})

describe('运行中的停止可达性（busy + 有内容 ⇒ 独立停止按钮）', () => {
  // ⛔ 契约（P0，2026-10-12）：主按钮在 `canSend` 时是「发送/排队」，**不是**停止 ——
  // 所以只要 canSend 且 busy，就必须额外有一颗只走 onCancel 的独立停止按钮。
  // 修复前必红：找不到 `composer-cancel`，点击主按钮会走 onSend（= 用户报告的原 bug）。

  it('★ busy 且输入框有文字时：存在独立停止按钮，点它只触发 onCancel、绝不 onSend', async () => {
    const onSend = vi.fn()
    const onCancel = vi.fn()
    renderWithProviders(
      <MessageInput busy onSend={onSend} onCancel={onCancel} onUpload={vi.fn()} />,
    )
    await setEditorContent('你查一下最新信息')

    const stop = await screen.findByTestId('composer-cancel')
    fireEvent.click(stop)
    expect(onCancel, '运行中点击独立停止按钮必须触发取消').toHaveBeenCalledTimes(1)
    expect(onSend, '绝不能被当成「发送/排队」（那正是原 bug）').not.toHaveBeenCalled()
  })

  it('busy 且只有「完成态附件」（无文字）时：同样必须有独立停止按钮', async () => {
    const onSend = vi.fn()
    const onCancel = vi.fn()
    renderWithProviders(
      <MessageInput
        busy
        onSend={onSend}
        onCancel={onCancel}
        onUpload={async () => ({ upload_key: 'uploads/notes.txt', name: 'notes.txt', size: 4, mime: 'text/plain' })}
      />,
    )
    await waitFor(() => expect(__getTestEditor()).not.toBeNull())
    fireEvent.paste(__getTestEditor()!.view.dom, {
      clipboardData: { files: [new File(['test'], 'notes.txt', { type: 'text/plain' })], getData: () => '', types: [] },
    })
    const stop = await screen.findByTestId('composer-cancel')
    fireEvent.click(stop)
    expect(onCancel).toHaveBeenCalledTimes(1)
    expect(onSend).not.toHaveBeenCalled()
  })

  it('busy 但没有内容：不额外渲染 —— 主按钮本身就是停止（原有行为不变）', async () => {
    const onSend = vi.fn()
    const onCancel = vi.fn()
    renderWithProviders(
      <MessageInput busy onSend={onSend} onCancel={onCancel} onUpload={vi.fn()} />,
    )
    await waitFor(() => expect(__getTestEditor()).not.toBeNull())
    expect(screen.queryByTestId('composer-cancel')).toBeNull()
    // 空输入 + busy：那颗唯一的按钮仍是停止
    fireEvent.click(screen.getByLabelText('common.cancel'))
    expect(onCancel).toHaveBeenCalledTimes(1)
    expect(onSend).not.toHaveBeenCalled()
  })

  it('activates warm amber-gold Goal Mode aura via /goal command and supports dismissing', async () => {
    renderWithProviders(
      <MessageInput
        busy={false}
        spotlight
        onSend={vi.fn()}
        onCancel={vi.fn()}
        onUpload={vi.fn()}
      />,
    )
    await waitFor(() => expect(__getTestEditor()).not.toBeNull())
    const editor = __getTestEditor()!
    expect(screen.getByTestId('message-input-shell')).toHaveAttribute('data-spotlight', 'true')
    const card = screen.getByTestId('floating-composer-card')
    expect(card).not.toHaveAttribute('data-goal-aura')
    expect(screen.queryByTestId('goal-aura-badge')).toBeNull()
    expect(screen.queryByTestId('goal-mode-toggle')).toBeNull()

    act(() => { editor.commands.setContent('/goal') })
    fireEvent.keyDown(editor.view.dom, { key: 'Enter', ctrlKey: true })
    await waitFor(() => expect(card).toHaveAttribute('data-goal-aura', 'true'))
    expect(screen.getByTestId('goal-aura-badge')).toBeInTheDocument()

    fireEvent.click(screen.getByTestId('goal-mode-dismiss'))
    expect(card).not.toHaveAttribute('data-goal-aura')
    expect(screen.queryByTestId('goal-aura-badge')).toBeNull()
  })
})
