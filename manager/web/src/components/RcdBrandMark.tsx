export interface RcdBrandMarkProps {
  size?: number;
  strokeWidth?: number;
  className?: string;
}

export function RcdBrandMark({
  size = 24,
  strokeWidth = 1.5,
  className,
}: RcdBrandMarkProps) {
  return (
    <svg
      className={className}
      viewBox="0 0 32 32"
      width={size}
      height={size}
      fill="none"
      aria-hidden="true"
      focusable="false"
    >
      <path
        d="M6 8h4l3 4M6 16h7M6 24h4l3-4"
        stroke="currentColor"
        strokeWidth={strokeWidth}
        strokeLinecap="round"
        strokeLinejoin="round"
      />
      <path
        d="M19 13.5L26 10.5M19 18.5L26 21.5"
        stroke="currentColor"
        strokeWidth={strokeWidth}
        strokeLinecap="round"
      />
      <rect
        x="13"
        y="11"
        width="6"
        height="10"
        rx="1.5"
        stroke="currentColor"
        strokeWidth={strokeWidth}
        fill="currentColor"
        fillOpacity="0.16"
      />
      <circle cx="5" cy="8" r="1.5" fill="currentColor" />
      <circle cx="5" cy="16" r="1.5" fill="currentColor" />
      <circle cx="5" cy="24" r="1.5" fill="currentColor" />
      <circle cx="27" cy="10.5" r="1.5" fill="currentColor" />
      <circle cx="27" cy="21.5" r="1.5" fill="currentColor" />
    </svg>
  );
}
