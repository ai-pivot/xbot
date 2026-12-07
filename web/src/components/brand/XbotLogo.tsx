/**
 * XbotLogo — minimalist architectural brand mark (V4 Precision).
 *
 * Open geometric precision mark without heavy colored boxes: clean currentColor
 * intersecting vectors paired with a single cobalt orbital nexus point.
 * Adapts effortlessly to Warm Editorial Paper and Obsidian Specular Dark.
 */
export interface XbotLogoProps {
  size?: number
  className?: string
}

export function XbotLogo({ size = 22, className }: XbotLogoProps) {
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
      {/* Outer broken precision orbit */}
      <path
        d="M5.2 9.4A7.5 7.5 0 0 1 14.6 4.9M18.8 14.6A7.5 7.5 0 0 1 9.4 19.1"
        stroke="currentColor"
        strokeWidth="1.5"
        strokeLinecap="round"
        opacity="0.32"
      />
      {/* Primary architectural diagonal */}
      <path
        d="M6.2 6.2L17.8 17.8"
        stroke="currentColor"
        strokeWidth="2.1"
        strokeLinecap="round"
      />
      {/* Split counter-diagonal leaving open center nexus */}
      <path
        d="M17.8 6.2L14.3 9.7M9.7 14.3L6.2 17.8"
        stroke="currentColor"
        strokeWidth="2.1"
        strokeLinecap="round"
      />
      {/* Single cobalt precision nexus */}
      <circle cx="12" cy="12" r="2.15" fill="var(--accent, #2563eb)" />
    </svg>
  )
}
