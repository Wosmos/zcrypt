import type { Metadata, Viewport } from "next";
import localFont from "next/font/local";
import { Poppins, Manrope, Noto_Sans_Arabic } from "next/font/google";
import "./globals.css";
import { ToastContainer } from "@/components/ui/toast-container";
import { ThemeProvider } from "@/components/providers/theme-provider";
import { QueryProvider } from "@/components/providers/query-provider";
import { I18nProvider } from "@/components/providers/i18n-provider";
import { LocaleSuggestion } from "@/components/i18n/locale-suggestion";
import { LOCALE_INIT_SCRIPT } from "@/lib/i18n";
import { KeyboardAvoider } from "@/components/system/keyboard-avoider";
import { ExternalLinkHandler } from "@/components/providers/external-link-handler";
import { OrganizationJsonLd, WebSiteJsonLd } from "@/components/seo/json-ld";
import { SITE_URL } from "@/lib/site";
import { WebAnalytics } from "@/components/system/web-analytics";
import { OG_IMAGES, TWITTER_IMAGES } from "@/lib/og-images";

const satoshi = localFont({
  src: [
    {
      path: "../public/fonts/satoshi/Satoshi-Variable.woff2",
      style: "normal",
    },
  ],
  variable: "--font-heading",
  display: "swap",
  weight: "400 700",
});

const poppins = Poppins({
  subsets: ["latin"],
  weight: ["400", "500", "600", "700"],
  variable: "--font-body",
  display: "swap",
});

const manrope = Manrope({
  subsets: ["latin"],
  weight: ["700"],
  variable: "--font-logo",
  display: "swap",
  preload: false,
});

const notoArabic = Noto_Sans_Arabic({
  subsets: ["arabic"],
  weight: ["400", "500", "600", "700"],
  variable: "--font-arabic",
  display: "swap",
  preload: false,
});

export const viewport: Viewport = {
  width: "device-width",
  initialScale: 1,
  viewportFit: "cover",
  // Shrink the layout viewport (and dvh) when the on-screen keyboard opens, so
  // dvh shells + scroll containers keep the focused field visible on Android.
  interactiveWidget: "resizes-content",
  // Tints the Android status and navigation bars to the app background. Without
  // it the system draws its own grey scrim, so an edge-to-edge shell reads as a
  // mismatched band above and below the UI. Values track --color-bg on the
  // themed app shell (globals.css :620/:635).
  themeColor: [
    { media: "(prefers-color-scheme: light)", color: "#eceef2" },
    { media: "(prefers-color-scheme: dark)", color: "#090c16" },
  ],
};

export const metadata: Metadata = {
  metadataBase: new URL(SITE_URL),
  title: {
    default: "zcrypt. The Encrypted Cloud Drive You Actually Own | Zero-Knowledge",
    template: "%s | zcrypt",
  },
  description:
    "zcrypt is a zero-knowledge encrypted cloud drive: real folders, instant in-browser file previews, and per-folder passwords. Files are encrypted on your device with AES-256-GCM and stored in accounts you already own. Free, open source, no artificial limits. The private alternative to Dropbox, Google Drive, and Proton Drive.",
  keywords: [
    "encrypted cloud storage",
    "zero knowledge cloud storage",
    "private cloud storage",
    "secure file storage",
    "encrypted file sharing",
    "zero knowledge encryption",
    "end to end encrypted storage",
    "open source cloud storage",
    "AES-256 cloud storage",
    "free encrypted storage",
    "private file upload",
    "secure cloud backup",
    "dropbox alternative",
    "google drive alternative",
    "encrypted file hosting",
    "self hosted cloud storage",
    "privacy focused cloud storage",
    "zcrypt",
    "zcrypt cloud",
    "strong encryption storage",
    "BYOB cloud storage",
    "bring your own backend storage",
    "git based cloud storage",
    "cheap cloud storage",
    "affordable encrypted storage",
    "encrypted drive",
    "private cloud drive",
    "encrypted cloud drive",
    "encrypted file manager",
    "encrypted folders",
    "password protected folders",
    "encrypted file viewer",
    "preview encrypted files",
    "secure file organization",
    "online encrypted drive",
    "proton drive alternative",
    "tresorit alternative",
    "sync.com alternative",
  ],
  authors: [{ name: "zcrypt Team", url: SITE_URL }],
  creator: "zcrypt",
  publisher: "zcrypt",
  category: "technology",
  icons: {
    icon: [
      { url: "/favicon.svg", type: "image/svg+xml" },
      { url: "/brand/favicon-32.png", sizes: "32x32", type: "image/png" },
      { url: "/brand/favicon-48.png", sizes: "48x48", type: "image/png" },
    ],
    apple: [{ url: "/brand/apple-touch-icon.png", sizes: "180x180", type: "image/png" }],
  },
  appleWebApp: { capable: true, title: "zcrypt", statusBarStyle: "default" },
  alternates: {
    canonical: SITE_URL,
  },
  openGraph: {
    type: "website",
    locale: "en_US",
    url: SITE_URL,
    title: "zcrypt. The Encrypted Cloud Drive You Actually Own",
    description:
      "A zero-knowledge encrypted cloud drive with real folders and instant file previews. Encrypted on your device with AES-256-GCM, stored in accounts you already own. Free, open source, no artificial limits.",
    siteName: "zcrypt",
    images: OG_IMAGES,
  },
  twitter: {
    card: "summary_large_image",
    images: TWITTER_IMAGES,
    title: "zcrypt. The Encrypted Cloud Drive You Actually Own",
    description:
      "A zero-knowledge encrypted cloud drive: real folders, instant previews, AES-256-GCM, your own storage. Free and open source.",
  },
  robots: {
    index: true,
    follow: true,
    googleBot: {
      index: true,
      follow: true,
      "max-video-preview": -1,
      "max-image-preview": "large",
      "max-snippet": -1,
    },
  },
  verification: {
    // Add your Google Search Console verification code here
    // google: "your-verification-code",
  },
};

export default function RootLayout({ children }: { children: React.ReactNode }) {
  return (
    <html
      lang="en"
      className={`dark ${satoshi.variable} ${poppins.variable} ${manrope.variable} ${notoArabic.variable}`}
      suppressHydrationWarning
    >
      <head>
        <script
          dangerouslySetInnerHTML={{
            __html: `
              (function() {
                try {
                  var theme = localStorage.getItem('zcrypt-theme') || 'system';
                  var resolved = theme;
                  if (theme === 'system') {
                    resolved = window.matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light';
                  }
                  document.documentElement.classList.remove('light', 'dark');
                  document.documentElement.classList.add(resolved);
                  var colorTheme = localStorage.getItem('zcrypt-color-theme');
                  if (colorTheme && colorTheme !== 'default') {
                    document.documentElement.setAttribute('data-theme', colorTheme);
                  }
                  // Engine tag for CSS: Apple WebKit (macOS/iOS WKWebView) and
                  // WebKitGTK (Linux) render CSS 'corner-shape: squircle' badly or
                  // not at all, so those get a clean border-radius fallback. Only
                  // Chromium (web Chrome, Android WebView, Windows WebView2) keeps
                  // the true squircle. Chromium exposes window.chrome / a Chromium
                  // brand; WebKit-family engines do not.
                  var ua = navigator.userAgent || '';
                  var isChromium = !!window.chrome || /\\bChrome\\/|\\bChromium\\/|\\bEdg\\//.test(ua);
                  if (/AppleWebKit/.test(ua) && !isChromium) {
                    document.documentElement.setAttribute('data-engine', 'webkit');
                  }
                } catch(e) {}
              })();
            `,
          }}
        />
        <script dangerouslySetInnerHTML={{ __html: LOCALE_INIT_SCRIPT }} />
        <OrganizationJsonLd />
        <WebSiteJsonLd />
      </head>
      <body>
        <a
          href="#main-content"
          className="sr-only focus:not-sr-only focus:absolute focus:z-[100] focus:top-4 focus:left-4 focus:rounded-lg focus:bg-white focus:px-4 focus:py-2 focus:text-sm focus:font-medium focus:text-neutral-900 focus:shadow-lg"
        >
          Skip to content
        </a>
        <noscript>
          <div
            style={{
              padding: "2rem",
              maxWidth: "600px",
              margin: "0 auto",
              fontFamily: "system-ui, sans-serif",
              color: "#e4e4e7",
              backgroundColor: "#09090b",
              minHeight: "100vh",
            }}
          >
            <p style={{ fontSize: "1.5rem", fontWeight: 700, marginBottom: "1rem" }}>
              zcrypt. Private Cloud Storage
            </p>
            <p style={{ lineHeight: 1.6, color: "#a1a1aa" }}>
              zcrypt is a zero-knowledge encrypted cloud storage platform. Your files are encrypted
              with AES-256-GCM before they ever leave your device.
            </p>
            <p style={{ lineHeight: 1.6, color: "#a1a1aa", marginTop: "1rem" }}>
              JavaScript is required to use the zcrypt web app. The{" "}
              <a
                href={`${SITE_URL}/download`}
                style={{ color: "#00d5e4", textDecoration: "underline" }}
              >
                desktop app
              </a>{" "}
              is the alternative.
            </p>
          </div>
        </noscript>
        <I18nProvider>
          <ThemeProvider>
            <QueryProvider>
              <KeyboardAvoider />
              <ExternalLinkHandler />
              {children}
              <ToastContainer />
              <LocaleSuggestion />
              <WebAnalytics />
            </QueryProvider>
          </ThemeProvider>
        </I18nProvider>
      </body>
    </html>
  );
}
