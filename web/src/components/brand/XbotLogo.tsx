/**
 * XbotLogo — precision geometric brand monogram (V4 Precision).
 *
 * Twin intersecting beveled blades inside a cobalt-indigo squircle with a
 * subtle specular rim and luminous center nexus. Scales crisply from 20px to 4K.
 */
import { useId } from 'react'

export interface XbotLogoProps {
  size?: number
  className?: string
}

export function XbotLogo({ size = 24, className }: XbotLogoProps) {
  const uid = useId().replace(/:/g, '')
  const bgId = `xbot-bg-${uid}`
  const bladeAId = `xbot-ba-${uid}`
  const bladeBId = `xbot-bb-${uid}`

  return (
    <svg
      width={size}
      height={size}
      viewBox="0 0 32 32"
      fill="none"
      xmlns="http://www.w3.org/2000/svg"
      aria-hidden="true"
      className={className}
    >
      <defs>
        <linearGradient id={bgId} x1="4" y1="2" x2="28" y2="30" gradientUnits="userSpaceOnUse">
          <stop offset="0%" stopColor="#3B82F6" />
          <stop offset="52%" stopColor="#2563EB" />
          <stop offset="100%" stopColor="#4338CA" />
        </linearGradient>
        <linearGradient id={bladeAId} x1="8" y1="8" x2="24" y2="24" gradientUnits="userSpaceOnUse">
          <stop offset="0%" stopColor="#FFFFFF" />
          <stop offset="100%" stopColor="#DBEAFE" />
        </linearGradient>
        <linearGradient id={bladeBId} x1="24" y1="8" x2="8" y2="24" gradientUnits="userSpaceOnUse">
          <stop offset="0%" stopColor="#E0F2FE" />
          <stop offset="100%" stopColor="#93C5FD" />
        </linearGradient>
      </defs>

      {/* Squircle pedestal with subtle specular rim */}
      <rect x="1" y="1" width="30" height="30" rx="9" fill={`url(#${bgId})`} />
      <rect
        x="1.5"
        y="1.5"
        width="29"
        height="29"
        rx="8.5"
        stroke="rgba(255,255,255,0.26)"
        strokeWidth="1"
      />

      {/* Precision twin-blade geometric X prism */}
      <path
        d="M9.5 8.5H13.4L22.5 23.5H18.6L9.5 8.5Z"
        fill={`url(#${bladeAId})`}
      />
      <path
        d="M22.5 8.5H18.8L15.8 13.4L17.8 16.5L22.5 8.5Z"
        fill={`url(#${bladeBId})`}
      />
      <path
        d="M9.5 23.5H13.2L16.2 18.6L14.2 15.5L9.5 23.5Z"
        fill={`url(#${bladeBId})`}
      />

      {/* Central luminous precision nexus */}
      <circle cx="16" cy="16" r="1.45" fill="#FFFFFF" />
    </svg>
  )
}
