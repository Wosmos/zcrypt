"use client";

import { useEffect, useState, useSyncExternalStore } from "react";
import { IntentLink as Link } from "@/components/ui/intent-link";
import { useTranslations } from "next-intl";
import { Download, ChevronDown, ArrowRight } from "@/lib/icons";
import {
  RELEASES_FALLBACK_URL,
  ANDROID_APK_URL,
  type PlatformId,
  type DetectedDevice,
  type DownloadOption,
  type ReleaseData,
} from "@/lib/releases";
import { cn } from "@/lib/utils";
import { PillLink, pillClass } from "@/components/marketing/ui/pill-link";
import { T } from "@/components/i18n/t";
import { OS_GLYPHS, MOBILE_GLYPHS } from "./os-glyphs";
import { WindowsInstall } from "./windows-install";

const OS_LABEL: Record<PlatformId, string> = {
  macos: "macOS",
  windows: "Windows",
  linux: "Linux",
};

export function detectDevice(): DetectedDevice | null {
  if (typeof navigator === "undefined") return null;
  const ua = navigator.userAgent.toLowerCase();
  const platform = (navigator.platform || "").toLowerCase();
  const touchPoints = navigator.maxTouchPoints || 0;

  // Android's UA also contains "linux", so it has to be checked before that
  // fallback below.
  if (/android/.test(ua)) return "android";
  // A phone/tablet always says so somewhere in its UA on older iOS/iPadOS.
  if (/iphone|ipod|ipad/.test(ua)) return "ios";
  // iPadOS 13+ defaults to a desktop-class UA that's byte-for-byte the same
  // as macOS Safari's ("Macintosh" / platform "MacIntel"), the only
  // remaining tell is that a real Mac reports zero touch points.
  if (platform === "macintel" && touchPoints > 1) return "ios";
  if (/mac/.test(ua) || platform.includes("mac")) return "macos";
  if (/win/.test(ua) || platform.includes("win")) return "windows";
  if (/linux|x11|cros/.test(ua) || platform.includes("linux")) return "linux";
  return null;
}

const noopSubscribe = () => () => {};

const PRIMARY_BTN = cn("group", pillClass("primary"));

function Note({ children }: { children: React.ReactNode }) {
  return <p className="pv2-micro w-full text-center">{children}</p>;
}

function WebApp() {
  const t = useTranslations("site");
  return (
    <PillLink href="/register" variant="secondary">
      {t("download.cta.webApp")}
    </PillLink>
  );
}

/**
 * Hero download button: auto-detects OS (and macOS arch where exposed) and
 * links to the matching asset from the latest release. Falls back to the
 * platform grid / releases page while loading or when detection fails.
 */
export function DownloadCta({ release }: { release: ReleaseData | null }) {
  const t = useTranslations("site");
  const device = useSyncExternalStore(noopSubscribe, detectDevice, () => null);
  const [macIntel, setMacIntel] = useState(false);

  useEffect(() => {
    if (device === "macos") {
      const uaData = (
        navigator as Navigator & {
          userAgentData?: {
            getHighEntropyValues?: (h: string[]) => Promise<{ architecture?: string }>;
          };
        }
      ).userAgentData;
      uaData
        ?.getHighEntropyValues?.(["architecture"])
        .then((v) => {
          if (v?.architecture === "x86") setMacIntel(true);
        })
        .catch(() => {});
    }
  }, [device]);

  // iOS/iPadOS: there's no native app yet: the web app is the real answer,
  // and a Mac installer would just fail silently with no explanation.
  if (device === "ios") {
    const IosGlyph = MOBILE_GLYPHS.ios;
    return (
      <>
        <Link href="/register" className={PRIMARY_BTN}>
          <IosGlyph className="h-4 w-4" />
          {t("download.cta.useWebApp")}
          <ArrowRight className="rtl:-scale-x-100 h-4 w-4 transition-transform group-hover:translate-x-0.5 rtl:group-hover:-translate-x-0.5" />
        </Link>
        <Note>{t("download.cta.noIos")}</Note>
      </>
    );
  }

  // Android: one universal APK, so (unlike Linux below) this is a
  // confident direct download rather than a guess.
  if (device === "android") {
    const AndroidGlyph = MOBILE_GLYPHS.android;
    return (
      <>
        <a href={ANDROID_APK_URL} className={PRIMARY_BTN}>
          <AndroidGlyph className="h-4 w-4" />
          {t("download.cta.apkAndroid")}
          <Download className="h-4 w-4 transition-transform group-hover:translate-y-0.5" />
        </a>
        <WebApp />
        <Note>
          {t("download.cta.sideloaded")}
          <span aria-hidden> · </span>
          <a
            href="#android"
            className="font-medium text-[var(--pv2-accent-ink)] underline-offset-2 hover:underline"
          >
            {t("download.cta.installSteps")}
          </a>
        </Note>
      </>
    );
  }

  // Linux: we can tell it's Linux but never which distro, so a single
  // confident download is exactly the wrong move, route to the picker
  // instead of guessing (that guess is what put AppImage in Android's and
  // iOS's hands too).
  if (device === "linux") {
    const LinuxGlyph = OS_GLYPHS.linux;
    return (
      <>
        <a href="#desktop" className={PRIMARY_BTN}>
          <LinuxGlyph className="h-4 w-4" />
          {t("download.cta.downloadFor", { os: OS_LABEL.linux })}
          <ChevronDown className="h-4 w-4 transition-transform group-hover:translate-y-0.5" />
        </a>
        <WebApp />
        <Note>
          {t.rich("download.cta.linuxNote", {
            install: (chunks) => (
              <a
                href="#install"
                className="font-medium text-[var(--pv2-accent-ink)] underline-offset-2 hover:underline"
              >
                {chunks}
              </a>
            ),
          })}
        </Note>
      </>
    );
  }

  if (device === "windows") {
    const installer = release?.desktop
      .find((p) => p.id === "windows")
      ?.options.find((o) => o.recommended);
    const href = installer?.href ?? (release === null ? RELEASES_FALLBACK_URL : "#desktop");
    return (
      <div className="flex w-full flex-col items-center gap-5">
        <WindowsInstall />
        <div className="flex flex-wrap items-center justify-center gap-3">
          <a href={href} className={cn("group", pillClass("secondary"))}>
            <Download className="h-4 w-4 transition-transform group-hover:translate-y-0.5" />
            {t("download.windows.downloadInstaller")}
          </a>
          <WebApp />
        </div>
        <p className="pv2-micro mx-auto w-full max-w-md text-balance text-center text-[var(--color-text-muted)]">
          <T k="site.download.windows.smartScreen" />{" "}
          <T
            k="site.download.windows.codeSigning"
            links={{ l1: "/code-signing" }}
            linkClassName="underline underline-offset-2 hover:text-[var(--color-text)]"
          />
        </p>
      </div>
    );
  }

  // macOS / undetected from here on.
  const platform = release && device ? release.desktop.find((p) => p.id === device) : null;
  let primary: DownloadOption | null = null;
  if (platform) {
    primary =
      device === "macos" && macIntel
        ? (platform.options.find((o) => o.label === "Intel") ?? platform.options[0])
        : (platform.options.find((o) => o.recommended) ?? platform.options[0]);
  }

  const Glyph = device ? OS_GLYPHS[device] : null;

  // Resolved: OS detected and a matching build exists in the latest release.
  if (primary && platform && Glyph) {
    return (
      <>
        <a href={primary.href} className={PRIMARY_BTN}>
          <Glyph className="h-4 w-4" />
          {t("download.cta.downloadFor", { os: OS_LABEL[platform.id] })}
          <Download className="h-4 w-4 transition-transform group-hover:translate-y-0.5" />
        </a>
        <WebApp />
        <Note>
          {primary.sublabel}
          <span aria-hidden> · </span>
          <a
            href="#desktop"
            className="font-medium text-[var(--pv2-accent-ink)] underline-offset-2 hover:underline"
          >
            {t("download.cta.otherOptions")}
          </a>
          <span aria-hidden> · </span>
          <a
            href="#install"
            className="font-medium text-[var(--pv2-accent-ink)] underline-offset-2 hover:underline"
          >
            {t("download.cta.installOneCommand")}
          </a>
        </Note>
      </>
    );
  }

  // Loading, unknown OS, or API unavailable → point at the grid (or releases).
  const href = release === null ? RELEASES_FALLBACK_URL : "#desktop";
  return (
    <>
      <a href={href} className={PRIMARY_BTN}>
        <Download className="h-4 w-4" />
        {t("download.cta.downloadZcrypt")}
        <ChevronDown className="h-4 w-4 transition-transform group-hover:translate-y-0.5" />
      </a>
      <WebApp />
      <Note>{t("download.cta.pickPlatform")}</Note>
    </>
  );
}
