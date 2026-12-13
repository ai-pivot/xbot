/**
 * MarkdownRenderer — renders Markdown with GFM, math (KaTeX), and syntax
 * highlighting (Spec 4 §3.6).
 *
 * Plugins: remark-gfm (tables/lists/strikethrough), remark-math + rehype-katex
 * (math), and a custom `code` component that highlights via highlight.js.
 *
 * Performance:
 *  - `React.memo` with a custom equality on `content` so an unchanged message
 *    never re-parses (history scroll, collapse toggles).
 *  - The Markdown is re-parsed only when `content` changes; streaming appends
 *    hit the streaming throttle in useProgressStream before reaching here.
 *
 * Security: react-markdown v10 does not render raw HTML by default (skipHtml is
 * not set, but raw HTML nodes are not present from remark output), and we only
 * pass through highlight.js token spans we generated ourselves.
 */
import {
  memo,
  useCallback,
  createContext,
  useContext,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type ComponentPropsWithoutRef,
} from "react";
import Markdown, { defaultUrlTransform } from "react-markdown";
import { usePreviewResource, usePreviewResourceLink } from "@/hooks/usePreviewResource";
import remarkGfm from "remark-gfm";
import remarkMath from "remark-math";
import rehypeKatex from "rehype-katex";
import type { PluggableList } from "unified";
import i18n from "@/i18n";
import { Check, Copy, Download, ExternalLink, FileText, Film, Music, Paperclip } from "lucide-react";

import { highlightSync, normalizeLanguage, ensureHljsLoaded, useHljsReady } from './highlight'
import { MermaidDiagram, MermaidSourceBlock } from './MermaidDiagram'
import { openLightbox } from './Lightbox'
import { useCodeWordWrap } from '@/hooks/useCodeWordWrap'
import { useIsTouch } from '@/hooks/useIsMobile'
import { commands } from '@/lib/commandRouter'
import { formatMediaSize, parseMediaSegments, type MediaTagSpec } from '@/lib/mediaTags'
import { cn } from '@/lib/utils'
import { stripFrontmatter } from '@/lib/markdown'
import { codeFenceAfterLine, protectBareURLs } from '@/lib/markdownSource'
import { detectInlineFileLink, parseFileDeepLink, useWorkspaceActions } from '@/workspace/workspaceActions'
import { MarkdownSelectionBoundary } from './MarkdownSelectionBoundary'


interface MarkdownRendererProps {
  content: string;
  className?: string;
  /** True while the source is live; keeps the rendered markdown current. */
  streaming?: boolean;
  /** Skip debounce and render immediately. Used by committed messages
   *  that don't need the streaming debounce delay. */
  noDebounce?: boolean;
  /** Number of source characters to reveal without re-parsing markdown. */
  visibleChars?: number;
}

/**
 * Debounce a value by `delay` ms. During non-streaming renders, this reduces
 * Markdown parse frequency. During streaming (typewriter), `streaming` prop
 * bypasses the debounce so each 50ms tick renders immediately.
 */
function useDebouncedValue<T>(value: T, delay: number, enabled: boolean): T {
  const [debounced, setDebounced] = useState(value);
  const prevEnabledRef = useRef(enabled);
  useEffect(() => {
    if (!enabled) {
      setDebounced(value);
      return;
    }
    const timer = setTimeout(() => setDebounced(value), delay);
    return () => clearTimeout(timer);
  }, [value, delay, enabled]);
  // If transitioning from disabled (streaming) → enabled (finished), never flash
  // a stale pre-stream debounced value for `delay` ms.
  const justEnabled = enabled && !prevEnabledRef.current;
  prevEnabledRef.current = enabled;
  if (!enabled || justEnabled) return value;
  return debounced;
}

/**
 * Copy-to-clipboard button shown on hover of a code block. Uses the async
 * Clipboard API with a transient "copied" state. Self-contained so the memoized
 * parent never re-renders on click.
 */
function CopyButton({ getText, lang }: { getText: () => string; lang?: string }) {
  const [copied, setCopied] = useState(false);
  const isTouch = useIsTouch();
  // "已复制"复位定时器必须由组件自己持有、卸载时清掉（与 UserMessage 同一模式）。
  // 裸 setTimeout 在 1200ms 内卸载（虚拟滚动回收旧消息 / 切会话）后回调仍在跑；
  // 测试环境 teardown 之后 jsdom 的 window 已销毁 ⇒ 回调路径抛
  // `ReferenceError: window is not defined` 的未捕获异常：用例全过但 vitest
  // 退出码非 0，把所有人的 pre-commit 一起拦下。
  const copyResetTimer = useRef<ReturnType<typeof setTimeout> | null>(null);
  // clipboard.writeText 是 promise：卸载可能发生在它 resolve 之前，那种情况下
  // 不许再 setState、也不许再起 timer（否则等于把泄漏换个入口）。
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      if (copyResetTimer.current !== null) {
        clearTimeout(copyResetTimer.current);
        copyResetTimer.current = null;
      }
    };
  }, []);

  const onClick = useCallback(async () => {
    try {
      await navigator.clipboard.writeText(getText());
      if (!mountedRef.current) return;
      setCopied(true);
      // 连点时先清旧 timer 再起新的：任何时刻最多只有一个待触发的复位定时器。
      if (copyResetTimer.current !== null) clearTimeout(copyResetTimer.current);
      copyResetTimer.current = setTimeout(() => {
        copyResetTimer.current = null;
        setCopied(false);
      }, 1200);
    } catch {
      /* clipboard unavailable — ignore */
    }
  }, [getText]);

  const copyLabel = copied
    ? (i18n.t("common.copied", { defaultValue: "Copied" }) as string)
    : (i18n.t("agent.tool.copy", { defaultValue: "Copy" }) as string);

  return (
    <button
      type="button"
      data-testid="code-copy-pill"
      aria-label="Copy code"
      title={copied ? "Copied" : "Copy code"}
      onClick={onClick}
      className={cn(
        "absolute right-2.5 top-2 z-10 inline-flex h-6 cursor-pointer select-none items-center gap-1.5 rounded-full border px-2.5 text-[10.5px] font-medium backdrop-blur-md transition-all duration-150 active:scale-95 focus-visible:opacity-100 focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-accent",
        copied
          ? "border-emerald-500/40 bg-emerald-500/12 text-emerald-600 opacity-100 dark:text-emerald-400"
          : cn(
              "border-border-subtle/90 bg-bg-elevated/85 text-text-secondary shadow-[var(--shadow-sm)] hover:border-border-strong hover:bg-bg-elevated hover:text-text-primary",
              lang || isTouch ? "opacity-85 group-hover/code:opacity-100" : "opacity-0 group-hover/code:opacity-100",
            ),
      )}
    >
      {lang && (
        <>
          <span className="font-mono text-[10px] opacity-80">{lang}</span>
          <span aria-hidden className="opacity-35">·</span>
        </>
      )}
      {copied ? <Check className="size-3 shrink-0" strokeWidth={2.4} /> : <Copy className="size-3 shrink-0" />}
      <span>{copyLabel}</span>
    </button>
  );
}

/**
 * Context that tells code-block-level components whether the markdown source
 * is actively streaming. Mermaid diagrams are expensive (async SVG render) and
 * the source is incomplete during streaming, so they are shown as plain source
 * until streaming ends — only then does MermaidDiagram mount and render once.
 */
const StreamingContext = createContext(false);

/**
 * Inline or block code. Block code (a <pre><code> with a language) is rendered
 * with highlight.js tokens and a copy button; inline code is a plain styled
 * <code>. react-markdown passes `inline` for inline spans (v9+) — we also
 * detect block by presence of a newline or language for resilience.
 */
type CodeProps = ComponentPropsWithoutRef<"code"> & {
  inline?: boolean;
  /** react-markdown 传入的 AST 节点 —— **绝不能落到 DOM 上**（否则产出的 HTML
   *  带 `node="[object Object]"`；用户复制/导出消息就会带出这种垃圾属性，
   *  2026-09-18 用户用真实 HTML 证据报告）。 */
  node?: unknown;
};

const CodeBlock = memo(function CodeBlock({
  inline,
  className,
  children,
  node: _node,
  ...props
}: CodeProps) {
  const { wordWrap } = useCodeWordWrap();
  const text = String(children ?? "");
  const lang = normalizeLanguage(
    /language-(\w+)/.exec(className ?? "")?.[1] ??
      (props as unknown as { "data-language"?: string })["data-language"],
  );
  const isInline = inline || (!lang && !text.includes("\n"));

  // Whether the markdown source is actively streaming. Mermaid diagrams are
  // expensive (async SVG render) and the source is incomplete during streaming,
  // so they are shown as plain source until streaming ends — only then does
  // MermaidDiagram mount and render the complete diagram exactly once.
  const streaming = useContext(StreamingContext);
  const workspace = useWorkspaceActions();

  // Synchronous highlighting: compute the highlighted HTML during render
  // (via useMemo), not in a post-render useEffect. This shares the streaming
  // debounce + typewriter clip optimizations — no "plain text → highlighted"
  // flash on every content change or re-render.
  //
  // First render: hljs not yet loaded → ensureHljsLoaded() kicks off the
  // dynamic import (fire-and-forget). useHljsReady() subscribes to the load
  // status so the component re-renders when hljs becomes available — then
  // highlightSync() returns immediately (synchronous, no async gap).
  const hljsReady = useHljsReady();
  const html = useMemo(
    () => (!isInline && hljsReady ? highlightSync(text, lang) : null),
    // Re-compute when text/lang changes, or when hljs finishes loading
    // (transitions from plain-text → highlighted on the first code block).
    [text, lang, isInline, hljsReady],
  );

  // Kick off hljs load on first block render (no-op if already loaded/loading).
  useEffect(() => {
    if (!isInline) ensureHljsLoaded();
  }, [isInline]);

  // Mermaid diagrams: render to SVG instead of syntax-highlighted source.
  // All hooks above must run unconditionally before any early return.
  if (lang === "mermaid") {
    const source = text.replace(/\n$/, "");
    return streaming ? (
      <MermaidSourceBlock source={source} />
    ) : (
      <MermaidDiagram source={source} />
    );
  }

  // Inline code: short, no newline, no language fence.
  if (isInline) {
    const fileLink = detectInlineFileLink(text);
    if (fileLink) {
      return (
        <code
          role="button"
          tabIndex={0}
          data-file-chip={fileLink.filePath}
          title={fileLink.line ? `${fileLink.filePath}:${fileLink.line}` : fileLink.filePath}
          onClick={(e) => {
            if (typeof window !== "undefined" && window.getSelection()?.toString()) return;
            if (workspace.openFile(text, { split: e.metaKey || e.ctrlKey })) {
              e.stopPropagation();
            }
          }}
          onKeyDown={(e) => {
            if (e.key === "Enter" || e.key === " ") {
              e.preventDefault();
              workspace.openFile(text, { split: e.metaKey || e.ctrlKey });
            }
          }}
          className="cursor-pointer rounded-md border border-border-subtle px-1.5 py-0.5 font-mono text-[0.84em] underline decoration-dotted decoration-accent/40 underline-offset-2 transition-colors hover:border-accent/60 hover:text-accent"
          style={{
            backgroundColor: "var(--md-inline-code-bg)",
            color: "var(--md-inline-code-text)",
          }}
          {...props}
        >
          {children}
        </code>
      );
    }
    return (
      <code
        className="rounded-md border border-border-subtle px-1.5 py-0.5 font-mono text-[0.84em]"
        style={{
          backgroundColor: "var(--md-inline-code-bg)",
          color: "var(--md-inline-code-text)",
        }}
        {...props}
      >
        {children}
      </code>
    );
  }

  return (
    <div className="md-code-block group/code relative my-2.5 overflow-hidden rounded-xl">
      <CopyButton getText={() => text} lang={lang} />
      <pre
        className={cn(
          "px-3.5 pb-3.5 pt-9 text-[13px] leading-[1.65]",
          wordWrap
            ? "whitespace-pre-wrap break-words"
            : "overflow-x-auto whitespace-pre",
        )}
      >
        {html ? (
          <code
            className={cn("font-mono hljs", className)}
            // highlight.js returns already-escaped token spans; safe to inject.
            dangerouslySetInnerHTML={{ __html: html }}
          />
        ) : (
          <code className={cn("font-mono", className)} {...props}>
            {children}
          </code>
        )}
      </pre>
    </div>
  );
});

/**
 * MarkdownImage — the markdown img renderer: height-constrained, click opens
 * the lightbox (module-level host in App — no per-renderer state, keeps the
 * memoized markdown tree untouched), load failure degrades to a compact
 * placeholder with the original link (expired OSS signed URLs in history).
 */
/**
 * 已实测的图片高度（module 级、按 src 记忆）。
 *
 * 抖动机制（用户 2026-09-15：「加载图片时已渲染内容可能抖动」）：`<img>` 初始高度为 0，
 * 加载完成后行高 0→N 突变 ⇒ 视口内的行被推走。两层修复：
 *   ① 未实测前 **预留** 一块高度（`minHeight`），把跳变幅度从 N 压到 |N - 预留|；
 *   ② 实测后把高度**记住**：再次渲染（滚动回来 / 重挂载）直接用该高度 ⇒ 零跳变。
 */
const IMG_HEIGHT_MEMORY = new Map<string, number>()
const IMG_PLACEHOLDER_MIN_HEIGHT = 140

function MarkdownImage({ node: _node, alt, ...props }: ComponentPropsWithoutRef<"img"> & { node?: unknown }) {
  const [failed, setFailed] = useState(false)
  const original = typeof props.src === 'string' ? props.src : ''
  const resource = usePreviewResource(original)
  const src = resource.src
  useEffect(() => setFailed(false), [original])
  if (resource.loading) return <span role="status">Loading image…</span>
  if (failed || !src) {
    return (
      <span
        data-testid="img-load-failed"
        className="my-2 inline-flex items-center gap-1.5 rounded-md border border-border bg-bg-tertiary px-2 py-1 text-xs text-text-muted"
      >
        <span aria-hidden>🖼</span>
        <span className="max-w-[30ch] truncate">{resource.error || alt || 'image'}</span>
        {src ? (
          <a href={src} target="_blank" rel="noopener noreferrer" className="underline hover:text-text-secondary" style={{ color: 'var(--md-link)' }}>
            link
          </a>
        ) : null}
      </span>
    )
  }
  const remembered = IMG_HEIGHT_MEMORY.get(src)
  return (
    <span
      // 预留高度：未实测过时先占位，避免 0→N 的整行跳变把视口推走
      className="my-2 inline-block max-w-full align-top"
      data-testid={remembered ? undefined : 'img-placeholder'}
      style={remembered ? undefined : { minHeight: IMG_PLACEHOLDER_MIN_HEIGHT }}
    >
      <img
        alt={alt ?? ''}
        className="my-2 max-h-[400px] max-w-full cursor-zoom-in rounded object-contain"
        loading="lazy"
        onClick={() => openLightbox(original, alt ?? '')}
        onError={() => setFailed(true)}
        onLoad={(e) => {
          // 记住实测高度（含缩放后）⇒ 同一 src 后续渲染零跳变
          const box = e.currentTarget.getBoundingClientRect()
          if (box.height > 0) IMG_HEIGHT_MEMORY.set(src, box.height)
        }}
        style={remembered ? { height: remembered } : undefined}
        {...props}
        src={src}
      />
    </span>
  )
}

/** Protected links require an explicit bounded fetch; local workspace links & xbot:// URIs route into panels. */
function MarkdownResourceLink({ node: _node, children, ...props }: ComponentPropsWithoutRef<"a"> & { node?: unknown }) {
  const rawHref = props.href || ''
  const workspace = useWorkspaceActions()
  const isCmdLink = rawHref !== '' && commands.parseUri(rawHref) !== null
  const localFileTarget =
    !isCmdLink &&
    rawHref !== '' &&
    !/^(?:https?:|mailto:|tel:|#|\/api\/|\/s\/)/i.test(rawHref) &&
    (rawHref.startsWith('file://') ? parseFileDeepLink(rawHref) : detectInlineFileLink(rawHref))
  const resource = usePreviewResourceLink(rawHref)
  if (isCmdLink) {
    return (
      <a
        {...props}
        href={rawHref}
        className="underline decoration-accent/60 underline-offset-2 transition-colors hover:text-accent"
        style={{ color: 'var(--md-link)' }}
        onClick={(event) => {
          event.preventDefault()
          void commands.navigate(rawHref)
          props.onClick?.(event)
        }}
      >
        {children}
      </a>
    )
  }
  if (!resource.protectedResource && localFileTarget) {
    return (
      <a
        {...props}
        href={rawHref}
        data-testid="md-file-link"
        className="cursor-pointer underline decoration-dotted decoration-accent/60 underline-offset-2 transition-colors hover:text-accent"
        style={{ color: 'var(--md-link)' }}
        onClick={(event) => {
          event.preventDefault()
          workspace.openFile(rawHref, { split: event.metaKey || event.ctrlKey })
          props.onClick?.(event)
        }}
      >
        {children}
      </a>
    )
  }
  return <>
    <a target="_blank" rel="noopener noreferrer" className="underline" style={{ color: 'var(--md-link)' }}
      {...props} href={resource.src || (resource.protectedResource ? '#' : undefined)} download={resource.protectedResource && resource.src ? (props.download || true) : props.download}
      onClick={event => {
        if (resource.protectedResource && !resource.src) {
          event.preventDefault()
          resource.prepare()
        } else props.onClick?.(event)
      }}>
      {children}{resource.loading ? ' (Loading…)' : resource.protectedResource && resource.src ? ' (Ready — click to download)' : ''}
    </a>
    {resource.error && <span role="alert"> {resource.error}</span>}
  </>
}

/** Custom component map applied to the Markdown tree. */
const COMPONENTS = {
  code: CodeBlock,
  // Open links in a new tab safely; render anchor styling inline.
  a: MarkdownResourceLink,
  // MarkdownImage: height-constrained, click opens the lightbox (module-level
  // host — no per-renderer state, keeps the memoized markdown tree untouched),
  // load failure degrades to a compact placeholder with the original link
  // (expired OSS signed URLs in history).
  img: MarkdownImage,
};

const REMARK_PLUGINS: PluggableList = [remarkGfm, remarkMath];
// KaTeX 只输出 HTML 树（默认 htmlAndMathml 双份 DOM）：数学密集的 reasoning
// 巨块渲染节点数减半 —— 挂载 commit 与 style recalc 同步降半（Trace-
// 20260829T181624：新行 mount 100ms 级 commit + UpdateLayoutTree 22-29ms，
// KaTeX 数千节点是主要成分）。MathML 副本仅服务读屏 a11y，视觉零变化。
const REHYPE_PLUGINS: PluggableList = [[rehypeKatex, { throwOnError: false, katexOptions: { output: 'html' as const } }]];

/**
 * remark-math follows Markdown math syntax ($ / $$), while models commonly
 * emit TeX delimiters (\\( / \\[). Normalize only outside fenced and inline
 * code so both notations reach the same authoritative remark-math parser.
 */
function normalizeMathDelimiters(markdown: string): string {
  const lines = markdown.split("\n");
  let fence = "";
  return lines
    .map((line) => {
      const nextFence = codeFenceAfterLine(line, fence);
      if (fence || nextFence) {
        fence = nextFence;
        return line;
      }

      const parts = line.split(/(`+[^`]*`+)/g);
      return parts
        .map((part, index) => {
          if (index % 2 === 1) return part;
          return part
            .replace(/\\\[/g, () => "$$")
            .replace(/\\\]/g, () => "$$")
            .replace(/\\\(/g, () => "$")
            .replace(/\\\)/g, () => "$");
        })
        .join("");
    })
    .join("\n");
}

/**
 * During streaming, drop the trailing UNCLOSED math region so only COMPLETE
 * formulas reach the markdown parser (the same guard Mermaid gets via
 * StreamingContext, applied at the source level because math has no component
 * boundary).
 *
 * Why: remark-math only pairs $$/$ delimiters. An unclosed trailing `$$` is
 * consumed by the math-flow rule to the end of the text and the partial TeX
 * body (`\begin{aligned}`, `\\`, `&`, `\item`) is handed to KaTeX, which with
 * `throwOnError: false` emits raw markers / empty structures. As the stream
 * advances, every re-parse re-emits this garbage at the bottom — literal `$$`
 * markers and empty-looking blocks piling up (user report). Clipping at the
 * LAST unpaired delimiter means complete formulas above it still render, the
 * partial tail renders nothing until it closes, and the finished (non-stream)
 * content is untouched.
 *
 * Skips fenced code and inline code spans (same fence tracking as
 * normalizeMathDelimiters). Must run AFTER normalizeMathDelimiters so `\[`
 * delimiters are already normalized to `$$` and counted uniformly.
 */
function clipTrailingUnclosedMath(markdown: string): string {
  const lines = markdown.split("\n");
  let fence = "";
  // Absolute index (in `markdown`) of the opening delimiter of the currently
  // open block-math region, or -1 when all $$ are paired.
  let openBlockAt = -1;
  let offset = 0;
  for (const line of lines) {
    const lineStart = offset;
    offset += line.length + 1;
    const nextFence = codeFenceAfterLine(line, fence);
    if (fence || nextFence) {
      fence = nextFence;
      continue;
    }
    // Even-index parts of this split are outside inline code spans.
    const parts = line.split(/(`+[^`]*`+)/g);
    let col = 0;
    for (let p = 0; p < parts.length; p++) {
      const part = parts[p];
      const partStart = lineStart + col;
      col += part.length;
      if (p % 2 === 1) continue; // inside an inline code span
      let idx = part.indexOf("$$");
      while (idx !== -1) {
        openBlockAt = openBlockAt === -1 ? partStart + idx : -1;
        idx = part.indexOf("$$", idx + 2);
      }
    }
  }
  if (openBlockAt !== -1) {
    const clipped = markdown.slice(0, openBlockAt);
    // ⛔ 绝不返回空串（2026-09-18 用户报告「有概率内容全部消失」）：模型刚开写公式时
    // 未闭合 `$$` 就落在内容最前面 ⇒ slice(0, 0) === "" ⇒ 整条消息渲染成空白（
    // 概率性出现，因为取决于 $$ 落在流式文本的哪个位置）。此时既不能裁空、也不能
    // 原样交给 remark-math（未闭合 $$ 会把到结尾的内容全吞进 KaTeX，同样看不见）——
    // 把定界符转义为普通文本，其余内容照常渲染；公式闭合后自动恢复成真公式。
    if (clipped.trim() === "") {
      return "\\$\\$" + markdown.slice(openBlockAt + 2);
    }
    return clipped;
  }

  // No unclosed block math — check the LAST line for an unclosed INLINE `$`.
  // remark-math inline math pairs `$...$` on the SAME line, so a trailing
  // unpaired `$` only affects its own line: clip from it to the end of line.
  const lastLine = lines[lines.length - 1] ?? "";
  const parts = lastLine.split(/(`+[^`]*`+)/g);
  let lastSingleDollar = -1;
  let col = 0;
  for (let p = 0; p < parts.length; p++) {
    const part = parts[p];
    const partStart = col;
    col += part.length;
    if (p % 2 === 1) continue;
    let idx = part.indexOf("$");
    while (idx !== -1) {
      if (part.startsWith("$$", idx)) {
        idx = part.indexOf("$", idx + 2); // skip the paired $$ as a unit
        continue;
      }
      lastSingleDollar = partStart + idx;
      idx = part.indexOf("$", idx + 1);
    }
  }
  if (lastSingleDollar !== -1) {
    const cut = markdown.length - (lastLine.length - lastSingleDollar);
    return markdown.slice(0, cut).replace(/\n$/, "");
  }
  return markdown;
}

// Replacing all of text.data resets native Range offsets, even when the value
// is unchanged. Keep the shared prefix and change only the tail so selections
// in already revealed text survive the next typewriter frame.
function updateTextNode(text: Text, value: string): void {
  const previous = text.data;
  if (previous === value) return;
  let prefixLength = 0;
  while (
    prefixLength < previous.length &&
    prefixLength < value.length &&
    previous.charCodeAt(prefixLength) === value.charCodeAt(prefixLength)
  ) prefixLength++;
  text.replaceData(prefixLength, previous.length - prefixLength, value.slice(prefixLength));
}

const MAX_FADE_SPANS_PER_NODE = 12;

function isInsideFadeSpan(node: Node): boolean {
  const parent = node.parentElement;
  return Boolean(parent && parent.getAttribute("data-tw-fade") === "1");
}

const NON_FADE_DIRECT_PARENTS = new Set([
  "UL",
  "OL",
  "TABLE",
  "THEAD",
  "TBODY",
  "TFOOT",
  "TR",
  "BLOCKQUOTE",
]);

function canFadeTextNode(text: Text): boolean {
  const parent = text.parentElement;
  if (!parent) return false;
  if (parent.classList.contains("markdown-body")) return false;
  if (NON_FADE_DIRECT_PARENTS.has(parent.tagName)) return false;
  if (parent.closest("code, pre, svg, .katex, script, style, textarea")) return false;
  return true;
}

function getCombinedText(text: Text, spans: HTMLSpanElement[] | undefined): string {
  if (!spans || spans.length === 0) return text.data;
  let out = text.data;
  for (const span of spans) {
    out += span.textContent ?? "";
  }
  return out;
}

function foldFadeSpansIntoText(text: Text, spansToFold: HTMLSpanElement[]): void {
  if (spansToFold.length === 0) return;
  const baseLen = text.data.length;
  const sel = typeof document !== "undefined" ? document.getSelection() : null;
  let savedAnchor: [Node, number] | null = null;
  let savedFocus: [Node, number] | null = null;

  if (sel && sel.rangeCount > 0 && !sel.isCollapsed && sel.anchorNode && sel.focusNode) {
    const mapEndpoint = (node: Node, offset: number): [Node, number] | null => {
      let cursor = baseLen;
      for (const span of spansToFold) {
        const chunk = span.textContent ?? "";
        if (node === span) {
          return [text, cursor + (offset > 0 ? chunk.length : 0)];
        }
        if (span.contains(node)) {
          return [text, cursor + Math.min(offset, chunk.length)];
        }
        cursor += chunk.length;
      }
      return null;
    };
    const mappedAnchor = mapEndpoint(sel.anchorNode, sel.anchorOffset);
    const mappedFocus = mapEndpoint(sel.focusNode, sel.focusOffset);
    if (mappedAnchor || mappedFocus) {
      savedAnchor = mappedAnchor ?? [sel.anchorNode, sel.anchorOffset];
      savedFocus = mappedFocus ?? [sel.focusNode, sel.focusOffset];
    }
  }

  let merged = "";
  for (const span of spansToFold) {
    merged += span.textContent ?? "";
    span.remove();
  }
  if (merged) {
    text.appendData(merged);
  }
  if (sel && savedAnchor && savedFocus) {
    try {
      sel.setBaseAndExtent(savedAnchor[0], savedAnchor[1], savedFocus[0], savedFocus[1]);
    } catch {
      // Ignore if an external endpoint was concurrently detached
    }
  }
}

function flushFadeSpans(text: Text, fadeSpansByText: Map<Text, HTMLSpanElement[]>): void {
  const spans = fadeSpansByText.get(text);
  if (!spans || spans.length === 0) return;
  fadeSpansByText.delete(text);
  foldFadeSpansIntoText(text, spans);
}

function flushAllFadeSpans(fadeSpansByText: Map<Text, HTMLSpanElement[]>): void {
  for (const text of Array.from(fadeSpansByText.keys())) {
    flushFadeSpans(text, fadeSpansByText);
  }
}

function appendFadeChunk(
  text: Text,
  delta: string,
  fadeSpansByText: Map<Text, HTMLSpanElement[]>,
  initialDelayMs = 0,
): void {
  if (!delta) return;
  if (delta.trim().length === 0) {
    text.appendData(delta);
    return;
  }
  const parent = text.parentNode;
  if (!parent) {
    text.appendData(delta);
    return;
  }
  let spans = fadeSpansByText.get(text);
  if (!spans) {
    spans = [];
    fadeSpansByText.set(text, spans);
  }
  // Fold oldest spans into the committed text node when cap is exceeded
  if (spans.length >= MAX_FADE_SPANS_PER_NODE) {
    const overflow = spans.splice(0, spans.length - MAX_FADE_SPANS_PER_NODE + 1);
    foldFadeSpansIntoText(text, overflow);
  }
  const span = document.createElement("span");
  span.className = "v4-tw-reveal";
  span.dataset.twFade = "1";
  if (initialDelayMs !== 0) {
    span.style.animationDelay = `${initialDelayMs}ms`;
  }
  span.textContent = delta;
  const anchor = spans.length > 0 ? spans[spans.length - 1] : text;
  parent.insertBefore(span, anchor.nextSibling);
  spans.push(span);
  span.addEventListener(
    "animationend",
    () => {
      const list = fadeSpansByText.get(text);
      if (!list) return;
      // Only fold contiguous finished spans from the head to preserve exact order
      const idx = list.indexOf(span);
      if (idx === -1) return;
      span.dataset.twDone = "1";
      const doneSpans: HTMLSpanElement[] = [];
      while (list.length > 0 && list[0].dataset.twDone === "1") {
        doneSpans.push(list.shift()!);
      }
      foldFadeSpansIntoText(text, doneSpans);
      if (list.length === 0) {
        fadeSpansByText.delete(text);
      }
    },
    { once: true },
  );
}

const UNREACHED_BLOCK_SELECTOR =
  "p, li, pre, blockquote, h1, h2, h3, h4, h5, h6, tr, hr, .md-code-block, .katex-display";

function clearHiddenBlocks(hiddenEls: Set<HTMLElement>, root?: HTMLElement | null): void {
  if (hiddenEls.size > 0) {
    for (const el of hiddenEls) {
      el.removeAttribute("data-tw-hidden");
    }
    hiddenEls.clear();
  }
  if (root) {
    for (const el of root.querySelectorAll<HTMLElement>("[data-tw-first], [data-tw-last]")) {
      el.removeAttribute("data-tw-first");
      el.removeAttribute("data-tw-last");
    }
  }
}

/**
 * Hide block shells that have not yet been reached by `visibleChars` during
 * streaming. Without this, empty `<pre>` code blocks (with copy buttons),
 * empty `<li>` bullets, empty `<p>`/`<blockquote>`/`<tr>` margins, and `<hr>`
 * pop in ahead of the typewriter frontier on every re-parse and make the
 * message height jump up and down.
 */
function syncUnreachedBlocks(
  root: HTMLElement,
  hiddenEls: Set<HTMLElement>,
  hasUnreachedTail: boolean,
): void {
  clearHiddenBlocks(hiddenEls, root);
  if (!hasUnreachedTail) return;

  const hide = (el: HTMLElement) => {
    el.setAttribute("data-tw-hidden", "1");
    hiddenEls.add(el);
  };

  const candidates = root.querySelectorAll<HTMLElement>(UNREACHED_BLOCK_SELECTOR);
  for (const el of candidates) {
    if (el.classList.contains("md-code-block")) {
      const codeEl = el.querySelector("code");
      if (!codeEl || (codeEl.textContent ?? "").length === 0) {
        hide(el);
      }
      continue;
    }
    if (el.tagName === "HR") {
      // Hide trailing <hr> while there is still unreached content after or at it
      let next = el.nextElementSibling as HTMLElement | null;
      let anyVisibleAfter = false;
      while (next) {
        if ((next.textContent ?? "").trim().length > 0) {
          anyVisibleAfter = true;
          break;
        }
        next = next.nextElementSibling as HTMLElement | null;
      }
      if (!anyVisibleAfter) hide(el);
      continue;
    }
    if (el.classList.contains("katex-display")) {
      if ((el.textContent ?? "").trim().length === 0) hide(el);
      continue;
    }
    if (el.querySelector("img, video, audio, canvas")) continue;
    if ((el.textContent ?? "").length === 0) {
      hide(el);
    }
  }

  // Hide parent containers (ul, ol, table) whose item/row children are all hidden
  const containers = root.querySelectorAll<HTMLElement>("ul, ol, table");
  for (const container of containers) {
    const children =
      container.tagName === "TABLE"
        ? container.querySelectorAll<HTMLElement>("tr")
        : container.querySelectorAll<HTMLElement>(":scope > li");
    if (children.length > 0 && Array.from(children).every((c) => c.getAttribute("data-tw-hidden") === "1")) {
      hide(container);
    }
  }

  // Mark the true first & last VISIBLE direct children so margin-top/bottom
  // never bounce when hidden future siblings appear or disappear on re-parse.
  let firstVisible: HTMLElement | null = null;
  let lastVisible: HTMLElement | null = null;
  for (let i = 0; i < root.children.length; i++) {
    const child = root.children[i] as HTMLElement;
    if (child.getAttribute("data-tw-hidden") === "1") continue;
    if (!firstVisible) firstVisible = child;
    lastVisible = child;
  }
  if (firstVisible) firstVisible.setAttribute("data-tw-first", "1");
  if (lastVisible) lastVisible.setAttribute("data-tw-last", "1");
}

function clipTextNodes(
  root: HTMLElement,
  visibleChars: number,
  sourceCache: ReadonlyMap<Text, string>,
  fadeSpansByText: Map<Text, HTMLSpanElement[]>,
  prevVisibleOnRemount?: number,
): boolean {
  let remaining = Math.max(0, visibleChars);
  let hasUnreached = false;
  let committedRemaining =
    prevVisibleOnRemount !== undefined ? Math.max(0, prevVisibleOnRemount) : undefined;
  const walker = document.createTreeWalker(root, NodeFilter.SHOW_TEXT);
  let node: Node | null;
  while ((node = walker.nextNode())) {
    if (isInsideFadeSpan(node)) continue;
    const text = node as Text;
    const source = sourceCache.get(text);
    if (source === undefined) continue;
    if (remaining === 0) {
      if (source.length > 0) hasUnreached = true;
      flushFadeSpans(text, fadeSpansByText);
      updateTextNode(text, "");
      if (committedRemaining !== undefined) committedRemaining = 0;
      continue;
    }
    const runes = Array.from(source);
    const visCount = Math.min(remaining, runes.length);
    if (visCount < runes.length) hasUnreached = true;
    const visible = visCount >= runes.length ? source : runes.slice(0, visCount).join("");
    if (committedRemaining !== undefined) {
      const commCount = Math.min(committedRemaining, visCount);
      flushFadeSpans(text, fadeSpansByText);
      if (canFadeTextNode(text) && visCount > commCount) {
        // Carry over a soft ~6-char mid-fade tail across remounts so the fade
        // frontier continues smoothly instead of snapping to 100% solid.
        const carryStart = Math.max(0, commCount - 6);
        const committed = carryStart > 0 ? runes.slice(0, carryStart).join("") : "";
        const carryTail = commCount > carryStart ? runes.slice(carryStart, commCount).join("") : "";
        const fresh = runes.slice(commCount, visCount).join("");
        updateTextNode(text, committed);
        if (carryTail) appendFadeChunk(text, carryTail, fadeSpansByText, -180);
        if (fresh) appendFadeChunk(text, fresh, fadeSpansByText);
      } else {
        updateTextNode(text, visible);
      }
      committedRemaining = Math.max(0, committedRemaining - runes.length);
    } else {
      const currentSpans = fadeSpansByText.get(text);
      const current = getCombinedText(text, currentSpans);
      if (visible !== current) {
        if (
          canFadeTextNode(text) &&
          visible.length > current.length &&
          visible.startsWith(current)
        ) {
          appendFadeChunk(text, visible.slice(current.length), fadeSpansByText);
        } else {
          flushFadeSpans(text, fadeSpansByText);
          updateTextNode(text, visible);
        }
      }
    }
    remaining = Math.max(0, remaining - runes.length);
  }
  return hasUnreached;
}

function safeMarkdownUrlTransform(url: string): string {
  if (/^(?:file|xbot):/i.test(url)) return url
  return defaultUrlTransform(url)
}

function MediaAttachmentCard({ media }: { media: MediaTagSpec }) {
  const sizeLabel = media.size ? formatMediaSize(media.size) : ''
  const isStreamable = media.kind === 'video' || media.kind === 'audio'
  const streamResource = usePreviewResource(media.url, isStreamable)
  const linkResource = usePreviewResourceLink(media.url)

  if (media.kind === 'video') {
    const src = streamResource.src
      ? (streamResource.src.includes('#') ? streamResource.src : `${streamResource.src}#t=0.1`)
      : undefined
    return (
      <div
        data-testid="media-card-video"
        className="my-2 overflow-hidden rounded-xl border border-border-subtle/80 bg-bg-secondary/75 shadow-[var(--shadow-sm)]"
      >
        {streamResource.loading ? (
          <div className="flex h-36 items-center justify-center text-xs text-text-muted">
            Loading video…
          </div>
        ) : streamResource.error || !src ? (
          <div className="flex items-center gap-2 px-3 py-2.5 text-xs text-text-muted">
            <Film className="size-4 shrink-0" />
            <span className="truncate">{streamResource.error || media.name}</span>
          </div>
        ) : (
          <video
            controls
            preload="metadata"
            src={src}
            aria-label={media.name}
            className="max-h-[320px] w-full bg-black/90 object-contain"
          />
        )}
        <div className="flex items-center justify-between gap-2 border-t border-border/50 px-3 py-2 text-xs">
          <div className="flex min-w-0 items-center gap-2">
            <Film className="size-3.5 shrink-0 text-text-muted" />
            <span className="truncate font-medium text-text-primary">{media.name}</span>
            {sizeLabel && (
              <span className="shrink-0 font-mono text-[10.5px] tabular-nums text-text-muted">
                {sizeLabel}
              </span>
            )}
          </div>
          {streamResource.src && (
            <a
              href={streamResource.src}
              download={media.name}
              target="_blank"
              rel="noopener noreferrer"
              aria-label={`Download ${media.name}`}
              className="shrink-0 rounded p-1 text-text-muted transition-colors hover:bg-text-primary/[0.06] hover:text-text-primary"
            >
              <Download className="size-3.5" />
            </a>
          )}
        </div>
      </div>
    )
  }

  if (media.kind === 'audio') {
    return (
      <div
        data-testid="media-card-audio"
        className="my-2 rounded-xl border border-border-subtle/80 bg-bg-secondary/75 px-3 py-2.5 shadow-[var(--shadow-sm)]"
      >
        <div className="flex items-center justify-between gap-2 text-xs">
          <div className="flex min-w-0 items-center gap-2">
            <span className="flex size-6 shrink-0 items-center justify-center rounded-lg bg-accent/12 text-accent">
              <Music className="size-3.5" />
            </span>
            <span className="truncate font-medium text-text-primary">{media.name}</span>
          </div>
          <div className="flex shrink-0 items-center gap-2">
            {sizeLabel && (
              <span className="font-mono text-[10.5px] tabular-nums text-text-muted">
                {sizeLabel}
              </span>
            )}
            {streamResource.src && (
              <a
                href={streamResource.src}
                download={media.name}
                target="_blank"
                rel="noopener noreferrer"
                aria-label={`Download ${media.name}`}
                className="rounded p-1 text-text-muted transition-colors hover:bg-text-primary/[0.06] hover:text-text-primary"
              >
                <Download className="size-3.5" />
              </a>
            )}
          </div>
        </div>
        {streamResource.loading ? (
          <div className="mt-2 text-xs text-text-muted">Loading audio…</div>
        ) : streamResource.error || !streamResource.src ? (
          <div className="mt-2 text-xs text-text-muted">{streamResource.error || 'Audio unavailable'}</div>
        ) : (
          <audio
            controls
            preload="metadata"
            src={streamResource.src}
            aria-label={media.name}
            className="mt-2 h-8 w-full"
          />
        )}
      </div>
    )
  }

  const isPdf = media.kind === 'pdf'
  return (
    <div
      data-testid={isPdf ? 'media-card-pdf' : 'media-card-file'}
      className="my-2 flex items-center justify-between gap-3 rounded-xl border border-border-subtle/80 bg-bg-secondary/75 px-3 py-2.5 shadow-[var(--shadow-sm)]"
    >
      <div className="flex min-w-0 items-center gap-2.5">
        {isPdf ? (
          <span className="inline-flex shrink-0 items-center gap-1 rounded-md bg-rose-500/14 px-1.5 py-0.5 font-mono text-[10px] font-semibold text-rose-500">
            <FileText className="size-3" />
            PDF
          </span>
        ) : (
          <Paperclip className="size-4 shrink-0 text-text-muted" />
        )}
        <div className="min-w-0">
          <p className="truncate text-xs font-medium text-text-primary">{media.name}</p>
          {(sizeLabel || linkResource.error) && (
            <p className="mt-0.5 truncate font-mono text-[10.5px] text-text-muted">
              {linkResource.error || sizeLabel}
            </p>
          )}
        </div>
      </div>
      <a
        href={linkResource.src || (linkResource.protectedResource ? '#' : undefined)}
        target="_blank"
        rel="noopener noreferrer"
        download={linkResource.protectedResource && linkResource.src ? media.name : undefined}
        onClick={(event) => {
          if (linkResource.protectedResource && !linkResource.src) {
            event.preventDefault()
            linkResource.prepare()
          }
        }}
        aria-label={`Open ${media.name}`}
        className="inline-flex shrink-0 items-center gap-1 rounded-lg border border-border-subtle px-2 py-1 text-[11px] font-medium text-text-secondary transition-colors hover:bg-text-primary/[0.06] hover:text-text-primary"
      >
        <ExternalLink className="size-3" />
        <span>
          {linkResource.loading
            ? 'Loading…'
            : linkResource.protectedResource && linkResource.src
              ? 'Save'
              : 'Open'}
        </span>
      </a>
    </div>
  )
}

const ParsedMarkdown = memo(function ParsedMarkdown({
  content,
  streaming,
}: {
  content: string;
  streaming: boolean;
}) {
  // Streaming guard (Mermaid's principle, at the source level): clip the
  // trailing UNCLOSED math region so partial TeX never reaches remark-math /
  // KaTeX mid-stream — only complete formulas render; the finished content is
  // never clipped. Frontmatter is stripped BEFORE math normalization (the
  // closing `---` would parse as a setext heading underline, and `$` in YAML
  // values must not become math delimiters).
  // `protectBareURLs` turns bare URLs that are glued to Markdown syntax into
  // hard autolinks (`<https://…>`), so GFM's greedy literal autolink cannot
  // swallow the syntax that follows the URL (2026-11-09 user report).
  const stripped = stripFrontmatter(content)
  const segments = useMemo(() => parseMediaSegments(stripped), [stripped])
  const hasMediaSegments = segments.some((s) => s.type === 'media')

  if (hasMediaSegments) {
    return (
      <StreamingContext.Provider value={streaming}>
        <div className="flex flex-col gap-1">
          {segments.map((seg, idx) => {
            if (seg.type === 'media') {
              return <MediaAttachmentCard key={`media-${idx}-${seg.media.url}`} media={seg.media} />
            }
            const normalized = protectBareURLs(normalizeMathDelimiters(seg.text))
            const src = streaming ? clipTrailingUnclosedMath(normalized) : normalized
            return (
              <Markdown
                key={`md-${idx}`}
                remarkPlugins={REMARK_PLUGINS}
                rehypePlugins={REHYPE_PLUGINS}
                components={COMPONENTS}
                urlTransform={safeMarkdownUrlTransform}
              >
                {src}
              </Markdown>
            )
          })}
        </div>
      </StreamingContext.Provider>
    )
  }

  const normalized = protectBareURLs(normalizeMathDelimiters(stripped));
  const src = streaming ? clipTrailingUnclosedMath(normalized) : normalized;
  return (
    <StreamingContext.Provider value={streaming}>
      <Markdown
        remarkPlugins={REMARK_PLUGINS}
        rehypePlugins={REHYPE_PLUGINS}
        components={COMPONENTS}
        urlTransform={safeMarkdownUrlTransform}
      >
        {src}
      </Markdown>
    </StreamingContext.Provider>
  );
});

export const MarkdownRenderer = memo(
  function MarkdownRenderer({
    content,
    className,
    streaming = false,
    noDebounce = false,
    visibleChars,
  }: MarkdownRendererProps) {
    // ── Typewriter-gated re-parse ──
    // During streaming, the typewriter reveals content at gap/3 per 50ms tick.
    // Re-parsing markdown on every SSE chunk is wasteful — the user can't see
    // content beyond visibleChars yet. We hold the parsed content steady until
    // the typewriter catches up to (or past) the end of the currently-parsed
    // content. Only then do we advance to the latest content and re-parse.
    //
    // This makes md re-parse frequency = typewriter catch-up frequency (a few
    // times per second at most), NOT SSE chunk frequency (~50ms). The typewriter's
    // adaptive gap/3 speed ensures re-parse frequency scales with content growth
    // — fast SSE → larger gap → faster catch-up → slightly more frequent re-parses,
    // but still far less than per-chunk.
    //
    // parsedContentRef tracks what ParsedMarkdown actually rendered. We compare
    // visibleChars (from the parent's useTypewriter) against the rune length of
    // parsedContent to decide whether to advance.
    const parsedContentRef = useRef(content);
    const isStreamingMode = streaming && visibleChars !== undefined;

    // Decide what content ParsedMarkdown should render this frame.
    // - Non-streaming: always use the latest (debounced) content.
    // - Streaming + content shrank (new iteration reset): advance immediately.
    // - Streaming + typer hasn't caught up: keep the old parsed content
    //   (parsedContentRef). The typer keeps clipping the existing DOM.
    // - Streaming + typer caught up: advance to latest content + re-parse.
    const latestContent = useDebouncedValue(
      content,
      150,
      !streaming && !noDebounce,
    );
    if (isStreamingMode) {
      // Content shrank (new iteration / store reset) → must advance immediately
      // so the old content doesn't linger.
      if (content.length < parsedContentRef.current.length) {
        parsedContentRef.current = latestContent;
      } else {
        const parsedRunes = Array.from(parsedContentRef.current);
        if (visibleChars >= parsedRunes.length) {
          // Typer has caught up to the end of parsed content → advance.
          parsedContentRef.current = latestContent;
        }
        // else: typer still catching up → keep old parsed content, typer clips.
      }
    } else {
      parsedContentRef.current = latestContent;
    }
    const debouncedContent = parsedContentRef.current;

    const rootRef = useRef<HTMLDivElement>(null);
    // Cache of full text per Text node. Keyed by node identity — valid only
    // within a single ParsedMarkdown render (React reuses nodes when content
    // is unchanged, replaces them when content changes). We rebuild this cache
    // whenever debouncedContent changes, and clip directly from the cached
    // source on typewriter ticks without restoring/replacing selected text.
    const sourceRef = useRef(new Map<Text, string>());
    const sourceContentRef = useRef<string | null>(null);
    const fadeSpansRef = useRef(new Map<Text, HTMLSpanElement[]>());
    const hiddenElsRef = useRef(new Set<HTMLElement>());
    const prevVisibleCharsRef = useRef<number>(0);

    useLayoutEffect(() => {
      const root = rootRef.current;
      if (!root) return;
      if (visibleChars === undefined) {
        // Streaming stopped (cancel/freeze/done): reveal any hidden blocks,
        // fold transient ink-fade spans back into owning Text nodes, and
        // restore clipped text nodes from sourceRef.
        prevVisibleCharsRef.current = 0;
        clearHiddenBlocks(hiddenElsRef.current, root);
        flushAllFadeSpans(fadeSpansRef.current);
        const walker = document.createTreeWalker(root, NodeFilter.SHOW_TEXT);
        let node: Node | null;
        while ((node = walker.nextNode())) {
          if (isInsideFadeSpan(node)) continue;
          const text = node as Text;
          const saved = sourceRef.current.get(text);
          if (saved !== undefined) {
            updateTextNode(text, saved);
          }
        }
        return;
      }

      const contentChanged = sourceContentRef.current !== debouncedContent;
      const hadPriorContent = sourceContentRef.current !== null;

      if (contentChanged) {
        // New content → React rendered fresh DOM. Capture full text from DOM
        // (React just set it, so text.data is the full value). No restore needed.
        sourceContentRef.current = debouncedContent;
        sourceRef.current = new Map();
        fadeSpansRef.current = new Map();
        hiddenElsRef.current = new Set();
      }

      // Capture fresh nodes once. Existing nodes retain their visible prefix;
      // restoring the full value before clipping would collapse native ranges.
      // Nodes recreated within the same key (e.g. async highlighting) also need
      // their full source captured before their first clip.
      const sourceCache = sourceRef.current;
      const walker = document.createTreeWalker(root, NodeFilter.SHOW_TEXT);
      let node: Node | null;
      while ((node = walker.nextNode())) {
        if (isInsideFadeSpan(node)) continue;
        const text = node as Text;
        if (!sourceCache.has(text)) {
          // Capture: full text from fresh DOM (React just set it).
          sourceCache.set(text, text.data);
        }
      }

      const prevVis = prevVisibleCharsRef.current;
      const remountFadeFrom =
        contentChanged && hadPriorContent && visibleChars > prevVis ? prevVis : undefined;
      const hasUnreached = clipTextNodes(
        root,
        visibleChars,
        sourceCache,
        fadeSpansRef.current,
        remountFadeFrom,
      );
      syncUnreachedBlocks(root, hiddenElsRef.current, hasUnreached);
      prevVisibleCharsRef.current = visibleChars;
    }, [visibleChars, debouncedContent]);

    return (
      <MarkdownSelectionBoundary
        rootRef={rootRef}
        streaming={streaming}
        content={debouncedContent}
        className={cn("markdown-body text-sm leading-relaxed", className)}
      >
        {/* key forces React to create fresh DOM nodes on every content change.
          clipTextNodes mutates text.data behind React's back; without a remount,
          React's reconciler skips DOM updates for text nodes whose virtual DOM
          value is unchanged, leaving clipped (empty) values in place. */}
        <ParsedMarkdown
          key={debouncedContent}
          content={debouncedContent}
          streaming={isStreamingMode}
        />
      </MarkdownSelectionBoundary>
    );
  },
  (prev, next) => {
    // During streaming, `content` changes on every SSE chunk but we must NOT
    // block the re-render — the component needs to run the parsedContentRef
    // gate check (visibleChars >= parsed length?) to decide whether to advance.
    // If we short-circuit on content equality, the gate never runs and the
    // typer can't trigger a re-parse when it catches up.
    if (
      prev.streaming &&
      next.streaming &&
      prev.visibleChars !== undefined &&
      next.visibleChars !== undefined
    ) {
      // Only visibleChars changed (typer tick) — allow render so the
      // useLayoutEffect can clip. The parsedContentRef won't advance (visible
      // hasn't caught up yet), so no re-parse — just a clip.
      if (
        prev.content === next.content &&
        prev.className === next.className &&
        prev.noDebounce === next.noDebounce
      ) {
        return false; // allow render (visibleChars changed)
      }
    }
    return (
      prev.content === next.content &&
      prev.className === next.className &&
      prev.streaming === next.streaming &&
      prev.noDebounce === next.noDebounce &&
      prev.visibleChars === next.visibleChars
    );
  },
);
