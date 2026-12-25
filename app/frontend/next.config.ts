import type { NextConfig } from "next";

const isTauriExport = process.env.NEXT_OUTPUT_EXPORT === "1";

// ── Content-Security-Policy ──────────────────────────────────────────────
// Defense-in-depth against XSS (the #1 threat once users hold private keys in
// the browser). ENFORCED by default in production. Set CSP_REPORT_ONLY=1 to
// downgrade it to Report-Only if a deploy needs to be debugged.
//
// Audited against what the app loads: fonts are self-hosted (next/font bundles
// Google fonts at build time), previews are blob: URLs (img/media/frame), the
// crypto + pdf.js workers are same-origin or blob:, the HTML preview is a
// sandboxed srcdoc iframe, avatars are inline data: URLs, and file chunks only
// travel through the API origin.
//
// Notes:
//  - 'unsafe-inline' in script-src is required because Next injects inline
//    hydration scripts and we can't use per-request nonces here (nonces need
//    middleware, which is incompatible with the Tauri static export). A
//    nonce + 'strict-dynamic' policy is the stronger web-only follow-up.
//  - 'wasm-unsafe-eval' is required by the zstd + sql.js WebAssembly modules.
//  - connect-src must include the cross-origin API + its WebSocket origin
//    (device-to-device transfer) + Cloudflare Web Analytics + the Telegram Bot API
//    (reachability check and direct uploads to the user's own bot) + the
//    Hugging Face LFS bucket that presigned direct uploads PUT to.
//    data: is for the zstd module, which fetches its embedded wasm first.
const apiUrl = process.env.NEXT_PUBLIC_API_URL || "";
const DEV_API_URL = "http://localhost:8080";
const apiWss = apiUrl.replace(/^https:/, "wss:").replace(/^http:/, "ws:");
// Direct chunk downloads: GitHub raw links, Hugging Face's signed CDN links, and
// the GitLab API read with the user's own token.
const PLATFORM_DOWNLOAD_HOSTS =
  "https://raw.githubusercontent.com https://*.hf.co https://*.huggingface.co https://gitlab.com";
const HF_LFS_HOSTS =
  "https://hf-hub-lfs-us-east-1.s3-accelerate.amazonaws.com https://hf-hub-lfs-us-east-1.s3.us-east-1.amazonaws.com";
const cspValue = [
  "default-src 'self'",
  "script-src 'self' 'unsafe-inline' 'wasm-unsafe-eval' https://static.cloudflareinsights.com https://challenges.cloudflare.com",
  "style-src 'self' 'unsafe-inline'",
  "img-src 'self' data: blob:",
  "font-src 'self' data:",
  `connect-src 'self' data: ${apiUrl} ${apiWss} https://api.telegram.org ${HF_LFS_HOSTS} ${PLATFORM_DOWNLOAD_HOSTS} https://cloudflareinsights.com`
    .replace(/\s+/g, " ")
    .trim(),
  "media-src 'self' blob:",
  "worker-src 'self' blob:",
  "frame-src 'self' blob: https://challenges.cloudflare.com",
  "object-src 'none'",
  "base-uri 'self'",
  "form-action 'self'",
  "frame-ancestors 'self'",
  "upgrade-insecure-requests",
].join("; ");
const cspHeaderKey =
  process.env.CSP_REPORT_ONLY === "1"
    ? "Content-Security-Policy-Report-Only"
    : "Content-Security-Policy";

const nextConfig: NextConfig = {
  env: {
    NEXT_PUBLIC_APP_VERSION: process.env.npm_package_version ?? "",
    NEXT_PUBLIC_NATIVE_BUILD: isTauriExport ? "1" : "",
  },
  reactCompiler: true,
  turbopack: {},
  pageExtensions: [
    ...(process.env.NODE_ENV === "production" ? [] : ["dev.tsx"]),
    isTauriExport ? "export.tsx" : "web.tsx",
    "tsx",
    "ts",
    "jsx",
    "js",
  ],
  // Zero-knowledge: every image the app renders is a client-side blob: object
  // URL or a canvas-generated data: URI holding DECRYPTED plaintext. A hosted
  // image optimizer can neither fetch those (they only exist in the browser) nor
  // be trusted with plaintext (it's a third-party server, routing previews
  // through it would break the zero-knowledge model). The Tauri static export
  // also has no optimizer. So all `next/image` usage runs unoptimized: it
  // renders a plain <img> under the hood while keeping one consistent image
  // component (and satisfying @next/next/no-img-element).
  images: { unoptimized: true },
  // Keep navigated page segments in the App Router client cache so going
  // back to a page (e.g. Dashboard -> Settings -> Dashboard) is instant and
  // doesn't re-render from the server. Next's default is 0s for dynamic
  // segments, which made revisits feel uncached.
  experimental: {
    staleTimes: { dynamic: 30, static: 180 },
  },
  ...(isTauriExport && { output: "export", distDir: ".next-export" }),
  // headers are ignored in static export mode but don't cause errors
  async headers() {
    return [
      {
        source: "/(.*)",
        headers: [
          {
            key: "X-Frame-Options",
            value: "SAMEORIGIN",
          },
          {
            key: "X-Content-Type-Options",
            value: "nosniff",
          },
          {
            key: "Referrer-Policy",
            value: "strict-origin-when-cross-origin",
          },
          {
            key: "Permissions-Policy",
            value: "camera=(), microphone=(), geolocation=()",
          },
          {
            key: "X-DNS-Prefetch-Control",
            value: "on",
          },
          {
            key: "Strict-Transport-Security",
            value: "max-age=63072000; includeSubDomains; preload",
          },
          // CSP only in production (dev needs eval/ws for HMR). Enforced by
          // default: set CSP_REPORT_ONLY=1 to downgrade to Report-Only.
          ...(process.env.NODE_ENV === "production"
            ? [{ key: cspHeaderKey, value: cspValue }]
            : []),
        ],
      },
      // Share links stay out of search results. A header rather than robots.txt,
      // so chat apps can still fetch them for previews.
      ...["/s/:path*", "/f/:path*", "/send/:path+", "/pad/:path+"].map((source) => ({
        source,
        headers: [{ key: "X-Robots-Tag", value: "noindex" }],
      })),
      // The one-line installers are piped into sh / iex, so they must arrive
      // as text and pick up a new release quickly.
      ...["/install.sh", "/install.ps1"].map((source) => ({
        source,
        headers: [
          { key: "Content-Type", value: "text/plain; charset=utf-8" },
          { key: "Cache-Control", value: "public, max-age=300" },
        ],
      })),
    ];
  },
  // rewrites are incompatible with static export
  ...(!isTauriExport && {
    async rewrites() {
      const rules: { source: string; destination: string }[] = [];
      // Short, stable installer URLs: /dl/macos-arm64 and friends. The backend
      // resolves each target to the current release asset and records the
      // download, so nothing on the site, in the docs, or in a shell snippet
      // has to know a version or a filename. Deliberately /dl, not /download:
      // that path is the marketing page.
      if (apiUrl || process.env.NODE_ENV === "development") {
        const dlUpstream = process.env.NODE_ENV === "development" ? apiUrl || DEV_API_URL : apiUrl;
        rules.push({
          source: "/dl/:target",
          destination: `${dlUpstream.replace(/\/$/, "")}/api/download/:target`,
        });
      }
      // Same-origin API proxy. In dev this points at the local backend. In
      // production it makes www.zcrypt.cloud/api/* a STABLE front for the
      // backend: native desktop/Android builds bake this hostname (which we
      // own) instead of a provider-generated one, so when the backend moves the
      // fix is a NEXT_PUBLIC_API_URL change + redeploy, never a rebuild of shipped
      // apps. (The web app itself keeps calling NEXT_PUBLIC_API_URL directly;
      // WebSocket upgrades are not proxied by rewrites, so the web transfer
      // tool also stays on the direct origin.)
      const upstream = process.env.NODE_ENV === "development" ? apiUrl || DEV_API_URL : apiUrl;
      if (upstream) {
        rules.push({
          source: "/api/:path*",
          destination: `${upstream.replace(/\/$/, "")}/api/:path*`,
        });
      }
      return rules;
    },
    // Every id is served by its route's one prerendered `/_` page (lib/route-shell).
    async redirects() {
      const noId = [{ type: "query" as const, key: "id" }];
      return [
        // Share links keep their #key fragment across the redirect.
        ...["s", "f", "send", "pad"].map((base) => ({
          source: `/${base}/:token((?!_$)[^/]+)`,
          missing: noId,
          destination: `/${base}/_?id=:token`,
          permanent: false,
        })),
        // An app that encodes the link's "#" as %23 turns a key containing "/"
        // into extra path segments. Fold them back into the id; the page
        // recovers the key from there (lib/share-link.ts).
        ...["s", "f", "send", "pad"].map((base) => ({
          source: `/${base}/:token((?!_$)[^/]+)/:rest(.+)`,
          missing: noId,
          destination: `/${base}/_?id=:token/:rest`,
          permanent: false,
        })),
        ...["", "/add", "/settings"].map((sub) => ({
          // Not the shell id `_` itself, nor the /spaces/new page.
          source: sub ? `/spaces/:id([^/_][^/]*|_[^/]+)${sub}` : "/spaces/:id((?!new$|_$)[^/]+)",
          missing: noId,
          destination: `/spaces/_${sub}?id=:id`,
          permanent: false,
        })),
        {
          source: "/admin/users/:id((?!_$)[^/]+)",
          missing: noId,
          destination: "/admin/users/_?id=:id",
          permanent: false,
        },
      ];
    },
  }),
};

export default nextConfig;
