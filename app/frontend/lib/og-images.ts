// Link-preview cards, pre-rendered to public/og/ by scripts/render-og.tsx.
export const OG_SIZE = { width: 1200, height: 630 };
export const OG_ALT = "zcrypt. Private Encrypted Cloud Storage";

export const OG_IMAGES = [{ url: "/og/opengraph.png", ...OG_SIZE, alt: OG_ALT, type: "image/png" }];
export const TWITTER_IMAGES = [{ url: "/og/twitter.png", ...OG_SIZE, alt: OG_ALT }];
