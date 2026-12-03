import { IntentLink as Link } from "@/components/ui/intent-link";
import { useTranslations } from "next-intl";
import { Github, Heart } from "@/lib/icons";

import { GITHUB_REPO, SPONSOR_URL } from "@/lib/config";

/**
 * The docs section's own footer: deliberately smaller than the marketing
 * site's footer (no sitemap columns, no newsletter). Docs are a reference
 * you're scanning, not a landing page you're browsing.
 */
export function DocsFooter() {
  const t = useTranslations();
  return (
    <footer className="border-t border-[var(--color-border)]">
      <div className="mx-auto flex w-full max-w-6xl flex-col items-center justify-between gap-3 px-6 py-6 sm:flex-row md:px-10">
        <p className="text-[12px] text-[var(--color-text-muted)]">© zcrypt</p>
        <div className="flex items-center gap-5 text-[12px] text-[var(--color-text-muted)]">
          <a
            href={GITHUB_REPO}
            target="_blank"
            rel="noopener noreferrer"
            className="flex items-center gap-1.5 transition-colors hover:text-[var(--color-text)]"
          >
            <Github className="h-3.5 w-3.5" />
            GitHub
          </a>
          <Link href="/docs/license" className="transition-colors hover:text-[var(--color-text)]">
            {t("docs.ui.footer.license")}
          </Link>
          <Link href="/privacy" className="transition-colors hover:text-[var(--color-text)]">
            {t("docs.ui.footer.privacy")}
          </Link>
          <Link href="/terms" className="transition-colors hover:text-[var(--color-text)]">
            {t("docs.ui.footer.terms")}
          </Link>
          <a
            href={SPONSOR_URL}
            target="_blank"
            rel="noopener noreferrer"
            className="flex items-center gap-1.5 transition-colors hover:text-cyan-600 dark:hover:text-cyan-400"
          >
            <Heart className="h-3.5 w-3.5" />
            {t("docs.ui.sponsor")}
          </a>
        </div>
      </div>
    </footer>
  );
}
