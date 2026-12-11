/**
 * XbotLogo — Swiss-geometric folded ribbon X mark.
 *
 * Pure negative-space precision: one continuous primary ink ribbon crossed by
 * two cleanly chamfered counter-facets with a crisp diagonal optical gap.
 * No outer box, no circle, no clutter — razor-sharp from 18px to 4K.
 */
export interface XbotLogoProps {
  size?: number
  className?: string
}

export function XbotLogo({ size = 20, className }: XbotLogoProps) {
  return (
    <svg
      width={size}
      height={size}
      viewBox="0 0 24 24"
      fill="none"
      xmlns="http://www.w3.org/2000/svg"
      aria-hidden="true"
      className={className}
    >
      {/* Primary bold diagonal ribbon */}
      <path
        d="M3.5 3.5H8.6L20.5 20.5H15.4L3.5 3.5Z"
        fill="currentColor"
      />
      {/* Upper-right chamfered wing (cobalt accent) */}
      <path
        d="M15.6 3.5H20.5L14.4 11.4L11.85 7.95L15.6 3.5Z"
        fill="var(--accent, #2563eb)"
      />
      {/* Lower-left counter wing (muted ink) */}
      <path
        d="M3.5 20.5H8.4L12.15 16.05L9.6 12.6L3.5 20.5Z"
        fill="currentColor"
        opacity="0.45"
      />
    </svg>
  )
}
