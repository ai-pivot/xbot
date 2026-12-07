/**
 * PointCloudLoader — 4K/HiDPI-aware 3D geometric Fibonacci-sphere point cloud.
 *
 * Projects a rotating 3D point cloud with subtle geodesic neighbor filaments
 * onto a DPR-scaled <canvas>, giving a crisp mathematical presence even on 4K
 * monitors. Automatically falls back to a static geometric frame under
 * `prefers-reduced-motion` and degrades cleanly in jsdom test environments.
 */
import { memo, useEffect, useRef } from 'react'
import { cn } from '@/lib/utils'

export type PointCloudSize = 'sm' | 'md' | 'hero'

export interface PointCloudLoaderProps {
  size?: PointCloudSize
  className?: string
  animated?: boolean
}

const SIZE_PX: Record<PointCloudSize, number> = {
  sm: 26,
  md: 48,
  hero: 108,
}

const POINT_COUNT: Record<PointCloudSize, number> = {
  sm: 26,
  md: 38,
  hero: 56,
}

interface Vec3 {
  x: number
  y: number
  z: number
}

function buildFibonacciSphere(n: number): Vec3[] {
  const pts: Vec3[] = []
  const goldenAngle = Math.PI * (3 - Math.sqrt(5))
  for (let i = 0; i < n; i++) {
    const y = 1 - (i / (n - 1)) * 2
    const radius = Math.sqrt(Math.max(0, 1 - y * y))
    const theta = goldenAngle * i
    pts.push({
      x: Math.cos(theta) * radius,
      y,
      z: Math.sin(theta) * radius,
    })
  }
  return pts
}

function buildEdges(pts: Vec3[], threshold: number): Array<[number, number]> {
  const edges: Array<[number, number]> = []
  const t2 = threshold * threshold
  for (let i = 0; i < pts.length; i++) {
    for (let j = i + 1; j < pts.length; j++) {
      const dx = pts[i].x - pts[j].x
      const dy = pts[i].y - pts[j].y
      const dz = pts[i].z - pts[j].z
      if (dx * dx + dy * dy + dz * dz <= t2) {
        edges.push([i, j])
      }
    }
  }
  return edges
}

export const PointCloudLoader = memo(function PointCloudLoader({
  size = 'sm',
  className,
  animated = true,
}: PointCloudLoaderProps) {
  const canvasRef = useRef<HTMLCanvasElement>(null)
  const px = SIZE_PX[size]

  useEffect(() => {
    const canvas = canvasRef.current
    if (!canvas) return
    let ctx: CanvasRenderingContext2D | null = null
    try {
      ctx = canvas.getContext('2d')
    } catch {
      return
    }
    if (!ctx) return

    const dpr = Math.min(window.devicePixelRatio || 1, 3)
    canvas.width = Math.round(px * dpr)
    canvas.height = Math.round(px * dpr)
    ctx.setTransform(dpr, 0, 0, dpr, 0, 0)

    const pts = buildFibonacciSphere(POINT_COUNT[size])
    const edgeThreshold = size === 'hero' ? 0.64 : size === 'md' ? 0.74 : 0.88
    const edges = buildEdges(pts, edgeThreshold)

    const reducedMotion =
      typeof window !== 'undefined' &&
      typeof window.matchMedia === 'function' &&
      window.matchMedia('(prefers-reduced-motion: reduce)').matches

    const shouldAnimate = animated && !reducedMotion
    const cx = px / 2
    const cy = px / 2
    const radius = px * 0.37
    const dotBase = size === 'hero' ? 2.15 : size === 'md' ? 1.65 : 1.35

    let rafId = 0
    const start = performance.now()

    const renderFrame = (now: number) => {
      if (!ctx) return
      const t = shouldAnimate ? (now - start) * 0.001 : 0.6
      const rotY = t * 0.85
      const rotX = 0.42 + Math.sin(t * 0.55) * 0.22
      const breathe = 1 + Math.sin(t * 1.9) * 0.045

      const cosY = Math.cos(rotY)
      const sinY = Math.sin(rotY)
      const cosX = Math.cos(rotX)
      const sinX = Math.sin(rotX)

      ctx.clearRect(0, 0, px, px)

      const isDark = document.documentElement.classList.contains('dark')
      const projected: Array<{ x: number; y: number; z: number; scale: number }> = new Array(pts.length)

      for (let i = 0; i < pts.length; i++) {
        const p = pts[i]
        // Rotate Y then X
        const x1 = p.x * cosY - p.z * sinY
        const z1 = p.x * sinY + p.z * cosY
        const y2 = p.y * cosX - z1 * sinX
        const z2 = p.y * sinX + z1 * cosX

        const perspective = 2.65 / (2.65 - z2)
        projected[i] = {
          x: cx + x1 * radius * breathe * perspective,
          y: cy + y2 * radius * breathe * perspective,
          z: z2,
          scale: perspective,
        }
      }

      // Draw crisp geometric wireframe filaments on front hemisphere
      ctx.lineWidth = size === 'hero' ? 0.85 : 0.65
      for (let e = 0; e < edges.length; e++) {
        const [aIdx, bIdx] = edges[e]
        const a = projected[aIdx]
        const b = projected[bIdx]
        const avgZ = (a.z + b.z) * 0.5
        if (avgZ < -0.25) continue
        const alpha = Math.max(0, Math.min(0.42, (avgZ + 0.35) * 0.32))
        ctx.strokeStyle = isDark
          ? `rgba(96, 165, 250, ${alpha.toFixed(3)})`
          : `rgba(37, 99, 235, ${(alpha * 0.82).toFixed(3)})`
        ctx.beginPath()
        ctx.moveTo(a.x, a.y)
        ctx.lineTo(b.x, b.y)
        ctx.stroke()
      }

      // Depth-sort points back-to-front for luminous 3D layering
      const order = projected.map((p, idx) => ({ p, idx }))
      order.sort((u, v) => u.p.z - v.p.z)

      for (let k = 0; k < order.length; k++) {
        const { p } = order[k]
        const depth = (p.z + 1) * 0.5 // 0 (back) → 1 (front)
        const r = dotBase * (0.58 + depth * 0.72)
        const alpha = 0.22 + depth * 0.78
        if (depth > 0.72) {
          ctx.fillStyle = isDark
            ? `rgba(125, 211, 252, ${alpha.toFixed(3)})`
            : `rgba(37, 99, 235, ${alpha.toFixed(3)})`
        } else {
          ctx.fillStyle = isDark
            ? `rgba(96, 165, 250, ${(alpha * 0.88).toFixed(3)})`
            : `rgba(59, 130, 246, ${(alpha * 0.82).toFixed(3)})`
        }
        ctx.beginPath()
        ctx.arc(p.x, p.y, r, 0, Math.PI * 2)
        ctx.fill()
      }

      if (shouldAnimate) {
        rafId = window.requestAnimationFrame(renderFrame)
      }
    }

    renderFrame(start)
    return () => {
      if (rafId) window.cancelAnimationFrame(rafId)
    }
  }, [px, size, animated])

  return (
    <canvas
      ref={canvasRef}
      data-testid="point-cloud-loader"
      data-size={size}
      aria-hidden="true"
      style={{ width: `${px}px`, height: `${px}px` }}
      className={cn('block shrink-0', className)}
    />
  )
})
