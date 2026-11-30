"use client";

import Link from "next/link";
import { type ComponentProps, useState } from "react";

/**
 * A `Link` that prefetches once the user shows intent (hover, focus or touch)
 * instead of when it scrolls into view. On the Worker every prefetch is a
 * billed request, and the marketing nav and footer link to ~20 pages.
 */
export function IntentLink({
  prefetch,
  onMouseEnter,
  onFocus,
  onTouchStart,
  ...rest
}: ComponentProps<typeof Link>) {
  const [intent, setIntent] = useState(false);
  return (
    <Link
      {...rest}
      prefetch={intent ? (prefetch ?? null) : false}
      onMouseEnter={(e) => {
        setIntent(true);
        onMouseEnter?.(e);
      }}
      onFocus={(e) => {
        setIntent(true);
        onFocus?.(e);
      }}
      onTouchStart={(e) => {
        setIntent(true);
        onTouchStart?.(e);
      }}
    />
  );
}
