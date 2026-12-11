/**
 * AntigravityGlyph — 品牌核心多面晶体与双轨星环矢量标识。
 *
 * 全部动效仅作用于 CSS `transform`（`antigravity-orbit-cw/ccw` 与 `antigravity-levitate`），
 * 不触发任何主线程重排或重绘。多实例同屏通过 `useId()` 隔离 SVG `<linearGradient>` ID。
 */
import { useId } from 'react'
import { cn } from '@/lib/utils'

export type GlyphSize = 'sm' | 'md' | 'lg' | 'hero'

export interface AntigravityGlyphProps {
  size?: GlyphSize
  animated?: boolean
  className?: string
}

const SIZE_PX: Record<GlyphSize, number> = {
  sm: 20,
  md: 32,
  lg: 44,
  hero: 76,
}

export function AntigravityGlyph({
  size = 'md',
  animated = true,
  className,
}: AntigravityGlyphProps) {
  const uid = useId().replace(/:/g, '')
  const px = SIZE_PX[size]
  const coreGradId = `ag-core-${uid}`
  const facetGradId = `ag-facet-${uid}`
  const ringGradId = `ag-ring-${uid}`

  return (
    <svg
      width={px}
      height={px}
      viewBox="0 0 64 64"
      fill="none"
      aria-hidden="true"
      className={cn('shrink-0 select-none', className)}
    >
      <defs>
        <linearGradient id={coreGradId} x1="18" y1="12" x2="46" y2="52" gradientUnits="userSpaceOnUse">
          <stop offset="0%" stopColor="#e2eeff" />
          <stop offset="42%" stopColor="var(--accent)" />
          <stop offset="100%" stopColor="#818cf8" />
        </linearGradient>
        <linearGradient id={facetGradId} x1="32" y1="12" x2="48" y2="48" gradientUnits="userSpaceOnUse">
          <stop offset="0%" stopColor="#38bdf8" stopOpacity="0.92" />
          <stop offset="100%" stopColor="#312e81" stopOpacity="0.85" />
        </linearGradient>
        <linearGradient id={ringGradId} x1="6" y1="20" x2="58" y2="44" gradientUnits="userSpaceOnUse">
          <stop offset="0%" stopColor="#38bdf8" stopOpacity="0.85" />
          <stop offset="50%" stopColor="var(--accent)" stopOpacity="0.25" />
          <stop offset="100%" stopColor="#a78bfa" stopOpacity="0.9" />
        </linearGradient>
      </defs>

      {/* Outer tilted orbital ring (clockwise) */}
      <g className={animated ? 'antigravity-orbit-cw' : undefined}>
        <ellipse
          cx="32"
          cy="32"
          rx="25"
          ry="9.5"
          transform="rotate(-24 32 32)"
          stroke={`url(#${ringGradId})`}
          strokeWidth="1.25"
          strokeLinecap="round"
        />
        <circle cx="53.5" cy="22.4" r="2.1" fill="#38bdf8" />
      </g>

      {/* Counter-tilted secondary telemetry ring */}
      <g className={animated ? 'antigravity-orbit-ccw' : undefined}>
        <ellipse
          cx="32"
          cy="32"
          rx="22"
          ry="7.5"
          transform="rotate(34 32 32)"
          stroke="var(--accent)"
          strokeOpacity="0.34"
          strokeWidth="1"
          strokeDasharray="3 4"
        />
        <circle cx="14.2" cy="20" r="1.4" fill="#a78bfa" fillOpacity="0.85" />
      </g>

      {/* Central levitating faceted prism / octahedron */}
      <g className={animated ? 'antigravity-levitate' : undefined}>
        {/* Left lit crystal plane */}
        <polygon
          points="32,12 19.5,32.5 32,51 32,31"
          fill={`url(#${coreGradId})`}
        />
        {/* Right crystalline bevel */}
        <polygon
          points="32,12 44.5,32.5 32,51 32,31"
          fill={`url(#${facetGradId})`}
        />
        {/* Specular equator */}
        <polyline
          points="19.5,32.5 32,27.5 44.5,32.5"
          stroke="#ffffff"
          strokeOpacity="0.48"
          strokeWidth="0.9"
          strokeLinejoin="round"
        />
        <polygon
          points="32,12 44.5,32.5 32,51 19.5,32.5"
          stroke="#ffffff"
          strokeOpacity="0.24"
          strokeWidth="0.85"
          strokeLinejoin="round"
          fill="none"
        />
      </g>
    </svg>
  )
}
