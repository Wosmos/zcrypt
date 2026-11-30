// Renders the link-preview cards to public/og/. Run after changing
// lib/og-brand.tsx: bun scripts/render-og.tsx
// They are static files because rendering them in the Worker goes over the
// free plan's 10 ms CPU limit (error 1102).
import { writeFile } from "node:fs/promises";
import { renderBrandOgCard } from "@/lib/og-brand";

for (const variant of ["opengraph", "twitter"] as const) {
  const png = Buffer.from(await renderBrandOgCard({ variant }).arrayBuffer());
  await writeFile(`public/og/${variant}.png`, png);
  console.log(`public/og/${variant}.png ${png.length} bytes`);
}
