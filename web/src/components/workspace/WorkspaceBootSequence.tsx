/**
 * WorkspaceBootSequence — Antigravity 启动编排序列（Launch Choreography）。
 *
 * 视觉与性能契约：
 *   - 0–550ms：黑曜石点阵舞台 + 静态极光光晕 + 多面晶体弹性入场 + 激光水平地平线扫光
 *   - 180–820ms：`xbot` 品牌字标 + 等宽遥测副标题 + 120px 光纤进度条展开
 *   - 860ms 后淡出解散（仅动画 `opacity` 与 `transform`，零重排），完成后彻底卸载零驻留 DOM
 *   - 同浏览器标签页会话周期内默认仅播一次（`sessionStorage['xbot:boot-played-v1']`），
 *     可通过 ⌘K「重播启动动画」(`replayNonce`) 随时重放；测试环境与 `prefers-reduced-motion` 自动跳过。
 */
import { useCallback, useEffect, useRef, useState } from 'react'
import { AnimatePresence, motion, useReducedMotion } from 'framer-motion'

import { PointCloudLoader } from '@/components/brand/PointCloudLoader'
import { useI18n } from '@/providers/i18n'

export const BOOT_SESSION_KEY = 'xbot:boot-played-v1'
const BOOT_HOLD_MS = 860

export interface WorkspaceBootSequenceProps {
  /** 测试或外部强行展示时绕过测试环境 / sessionStorage 门控。 */
  forceShow?: boolean
  /** 递增即重播启动序列（命令面板「重播启动动画」触发）。 */
  replayNonce?: number
  onComplete?: () => void
}

function shouldAutoPlayBoot(forceShow: boolean): boolean {
  // Never block cold tab opens with an artificial 1.14s dark splash veil;
  // keep the launch choreography available on demand via ⌘K ("重播启动动画")
  // or explicit `forceShow` in tests/demos.
  return forceShow
}

export function WorkspaceBootSequence({
  forceShow = false,
  replayNonce = 0,
  onComplete,
}: WorkspaceBootSequenceProps) {
  const { t } = useI18n()
  const prefersReduced = useReducedMotion()
  const [visible, setVisible] = useState<boolean>(() => !prefersReduced && shouldAutoPlayBoot(forceShow))
  const prevNonceRef = useRef(replayNonce)
  const completedRef = useRef(false)
  const onCompleteRef = useRef(onComplete)
  onCompleteRef.current = onComplete

  const dismiss = useCallback(() => {
    setVisible(false)
  }, [])

  useEffect(() => {
    if (prefersReduced) {
      setVisible(false)
      return
    }
    if (replayNonce > 0 && replayNonce !== prevNonceRef.current) {
      prevNonceRef.current = replayNonce
      completedRef.current = false
      setVisible(true)
      return
    }
    prevNonceRef.current = replayNonce
  }, [replayNonce, prefersReduced])

  useEffect(() => {
    if (!visible) return
    if (prefersReduced) {
      setVisible(false)
      return
    }
    try {
      sessionStorage.setItem(BOOT_SESSION_KEY, '1')
    } catch {
      /* sessionStorage unavailable */
    }
    const timer = setTimeout(() => {
      setVisible(false)
    }, BOOT_HOLD_MS)

    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape' || e.key === 'Enter' || e.key === ' ') {
        e.preventDefault()
        setVisible(false)
      }
    }
    window.addEventListener('keydown', onKeyDown, true)
    return () => {
      clearTimeout(timer)
      window.removeEventListener('keydown', onKeyDown, true)
    }
  }, [visible, prefersReduced])

  const notifyCompleteOnce = useCallback(() => {
    if (completedRef.current) return
    completedRef.current = true
    onCompleteRef.current?.()
  }, [])

  return (
    <AnimatePresence onExitComplete={notifyCompleteOnce}>
      {visible && (
        <motion.div
          key="workspace-boot-veil"
          data-testid="workspace-boot-sequence"
          role="dialog"
          aria-modal="true"
          aria-label="xbot launch sequence"
          initial={{ opacity: 1, scale: 1 }}
          animate={{ opacity: 1, scale: 1 }}
          exit={{ opacity: 0, scale: 1.035 }}
          transition={{ duration: 0.28, ease: [0.22, 1, 0.36, 1] }}
          onClick={dismiss}
          className="fixed inset-0 z-[80] flex cursor-pointer select-none flex-col items-center justify-center overflow-hidden bg-[#07080d] text-text-primary"
        >
          {/* Ambient obsidian coordinate dot grid */}
          <div aria-hidden="true" className="xbot-dot-grid pointer-events-none absolute inset-0 opacity-75" />

          {/* Static radial obsidian-aurora halo (never animating blur/filter) */}
          <div
            aria-hidden="true"
            className="pointer-events-none absolute h-[420px] w-[620px] max-w-[92vw] rounded-full opacity-80"
            style={{
              background:
                'radial-gradient(ellipse at center, color-mix(in srgb, var(--accent) 18%, transparent) 0%, rgba(129, 140, 248, 0.08) 42%, transparent 72%)',
            }}
          />

          {/* Razor-thin horizontal laser horizon sweep (compositor scaleX) */}
          <motion.div
            aria-hidden="true"
            initial={{ scaleX: 0, opacity: 0.2 }}
            animate={{ scaleX: 1, opacity: 0.9 }}
            transition={{ duration: 0.56, ease: [0.22, 1, 0.36, 1] }}
            className="pointer-events-none absolute left-1/2 top-1/2 h-px w-[min(560px,84vw)] -translate-x-1/2"
            style={{
              background:
                'linear-gradient(90deg, transparent 0%, color-mix(in srgb, var(--accent) 70%, transparent) 50%, transparent 100%)',
            }}
          />

          <div className="relative z-10 flex flex-col items-center">
            {/* 4K-ready 3D geometric point-cloud emblem pedestal */}
            <motion.div
              initial={{ opacity: 0, scale: 0.84, y: 10 }}
              animate={{ opacity: 1, scale: 1, y: 0 }}
              transition={{ type: 'spring', stiffness: 260, damping: 24 }}
              className="mb-5 flex size-32 items-center justify-center rounded-3xl border border-white/10 bg-[#0e111b]/90 shadow-[0_24px_64px_-12px_rgba(0,0,0,0.85),inset_0_1px_0_rgba(255,255,255,0.08)]"
            >
              <PointCloudLoader size="hero" animated />
            </motion.div>

            {/* Wordmark & telemetry subtitle */}
            <motion.div
              initial={{ opacity: 0, y: 8 }}
              animate={{ opacity: 1, y: 0 }}
              transition={{ delay: 0.16, duration: 0.36, ease: [0.22, 1, 0.36, 1] }}
              className="flex flex-col items-center gap-2 text-center"
            >
              <span className="text-2xl font-semibold tracking-[-0.03em] text-[#f1f3f9]">
                xbot
              </span>
              <span className="font-mono text-[10px] tracking-[0.22em] text-[#8f9ab2]">
                {t('palette.bootTagline')}
              </span>
            </motion.div>

            {/* 120px sleek optical filament progress bar */}
            <div className="mt-5 h-[2px] w-[120px] overflow-hidden rounded-full bg-white/10">
              <motion.div
                initial={{ scaleX: 0 }}
                animate={{ scaleX: 1 }}
                transition={{ delay: 0.14, duration: 0.68, ease: [0.22, 1, 0.36, 1] }}
                className="h-full w-full origin-left rounded-full"
                style={{
                  background: 'linear-gradient(90deg, var(--accent), #a78bfa)',
                }}
              />
            </div>
          </div>
        </motion.div>
      )}
    </AnimatePresence>
  )
}
