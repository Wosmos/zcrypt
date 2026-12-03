import { GITHUB_REPO } from "@/lib/config";
import { pageMetadata } from "@/lib/page-metadata";
import type { ComponentType } from "react";
import { IntentLink as Link } from "@/components/ui/intent-link";
import {
  ExternalLink,
  Rocket,
  FolderOpen,
  Shield,
  HardDrive,
  Share2,
  Send,
  Eye,
  Key,
  Smartphone,
  Code,
  FileText,
} from "@/lib/icons";
import { docsNav, type DocsNavGroup, type DocsNavLink } from "@/lib/data";
import { BreadcrumbJsonLd } from "@/components/seo/json-ld";
import { cn } from "@/lib/utils";
import { PageHero } from "@/components/marketing/ui/page-hero";
import { PillLink, pillClass } from "@/components/marketing/ui/pill-link";
import { cardSurface } from "@/components/marketing/ui/card";
import { SITE_URL, SUPPORT_EMAIL } from "@/lib/site";
import { T } from "@/components/i18n/t";
import { groupSlug, navSlug } from "@/components/docs/nav-keys";

export const metadata = pageMetadata({
  title: "Documentation",
  description:
    "Learn how to use zcrypt: the zero-knowledge encrypted cloud drive. Guides for folders, file previews, per-folder encryption, sharing, storage backends, the API, and self-hosting.",
  path: "/docs",
  ogDescription:
    "Guides for the zcrypt encrypted cloud drive: folders, previews, per-folder encryption, sharing, storage backends, API, and self-hosting.",
});

const BADGE_STYLES: Record<NonNullable<DocsNavLink["badge"]>, string> = {
  Beta: "border-amber-500/30 bg-amber-500/10 text-amber-600 dark:text-amber-400",
  Roadmap: "border-violet-500/30 bg-violet-500/10 text-violet-600 dark:text-violet-400",
  New: "border-cyan-500/30 bg-cyan-500/10 text-cyan-600 dark:text-cyan-400",
};

// Each group reads like a folder in the vault: a themed icon tile keyed to the
// docs section color map, then the group's pages as a tidy list of rows.
type GroupMeta = { icon: ComponentType<{ className?: string }>; tile: string; text: string };
const GROUP_META: Record<string, GroupMeta> = {
  "Getting Started": {
    icon: Rocket,
    tile: "bg-cyan-500/10",
    text: "text-cyan-600 dark:text-cyan-400",
  },
  "Organizing files": {
    icon: FolderOpen,
    tile: "bg-cyan-500/10",
    text: "text-cyan-600 dark:text-cyan-400",
  },
  Security: {
    icon: Shield,
    tile: "bg-violet-500/10",
    text: "text-violet-600 dark:text-violet-400",
  },
  "Storage backends": {
    icon: HardDrive,
    tile: "bg-amber-500/10",
    text: "text-amber-600 dark:text-amber-400",
  },
  "Sharing & sending": {
    icon: Share2,
    tile: "bg-rose-500/10",
    text: "text-rose-600 dark:text-rose-400",
  },
  Transfers: { icon: Send, tile: "bg-blue-500/10", text: "text-blue-600 dark:text-blue-400" },
  "Privacy tools": {
    icon: Eye,
    tile: "bg-violet-500/10",
    text: "text-violet-600 dark:text-violet-400",
  },
  Account: { icon: Key, tile: "bg-emerald-500/10", text: "text-emerald-600 dark:text-emerald-400" },
  Apps: { icon: Smartphone, tile: "bg-cyan-500/10", text: "text-cyan-600 dark:text-cyan-400" },
  Developers: { icon: Code, tile: "bg-blue-500/10", text: "text-blue-600 dark:text-blue-400" },
  Reference: {
    icon: FileText,
    tile: "bg-[var(--color-surface-1)]",
    text: "text-[var(--color-text-muted)]",
  },
};

const FALLBACK_META: GroupMeta = {
  icon: FileText,
  tile: "bg-[var(--color-surface-1)]",
  text: "text-[var(--color-text-muted)]",
};

function GroupLinkRow({ link }: { link: DocsNavLink }) {
  const inner = (
    <>
      <span className="min-w-0 truncate">
        <T k={`docs.nav.${navSlug(link.href)}.title`} />
      </span>
      {link.badge && (
        <span
          className={cn(
            "flex-shrink-0 rounded-full border px-1.5 py-px text-[9px] font-bold uppercase tracking-wide",
            BADGE_STYLES[link.badge],
          )}
        >
          <T k={`docs.ui.badge.${link.badge.toLowerCase()}`} />
        </span>
      )}
      {link.external && (
        <ExternalLink className="h-3 w-3 flex-shrink-0 text-[var(--color-text-muted)]" />
      )}
    </>
  );

  const className =
    "flex items-center gap-2 py-1.5 text-[13px] text-[var(--color-text-secondary)] transition-colors hover:text-cyan-600 dark:hover:text-cyan-400";

  return link.external ? (
    <a href={link.href} target="_blank" rel="noopener noreferrer" className={className}>
      {inner}
    </a>
  ) : (
    <Link href={link.href} className={className}>
      {inner}
    </Link>
  );
}

// A documentation-index section: an icon + title header, then the group's
// pages as a plain indented list hanging off a guide line, the same tree
// language as the sidebar, laid out in balanced columns so uneven page
// counts never leave empty boxes.
function GroupBlock({ group }: { group: DocsNavGroup }) {
  const meta = GROUP_META[group.title] ?? FALLBACK_META;
  const Icon = meta.icon;

  return (
    <section className="mb-9 break-inside-avoid">
      <div className="mb-1 flex items-center gap-2.5">
        <div
          className={cn(
            "flex h-7 w-7 flex-shrink-0 items-center justify-center rounded-lg",
            meta.tile,
          )}
        >
          <Icon className={cn("h-4 w-4", meta.text)} />
        </div>
        <h2 className="font-heading text-sm font-bold uppercase tracking-wide">
          <T k={`docs.navGroup.${groupSlug(group.title)}.title`} />
        </h2>
      </div>
      <p className="mb-2 ps-[38px] text-[12px] leading-relaxed text-[var(--color-text-muted)]">
        <T k={`docs.navGroup.${groupSlug(group.title)}.summary`} />
      </p>
      <ul className="ms-[13px] flex list-none flex-col border-s border-[var(--color-border)] ps-3">
        {group.links.map((link) => (
          <li key={link.href + link.title}>
            <GroupLinkRow link={link} />
          </li>
        ))}
      </ul>
    </section>
  );
}

export default function DocsPage() {
  return (
    <div className="pv2">
      <BreadcrumbJsonLd
        items={[
          { name: "Home", url: SITE_URL },
          { name: "Documentation", url: `${SITE_URL}/docs` },
        ]}
      />

      {/* Intro */}
      <PageHero
        align="left"
        className="mb-12 pt-0! pb-0! [--pv2-container:100%] [--pv2-gutter:0px] before:hidden!"
        eyebrow={<T k="docs.home.p1" />}
        title={<T k="docs.home.h1" />}
        highlight={<T k="docs.home.highlight" />}
        highlightBreak={false}
        lede={<T k="docs.home.p2" />}
        actions={
          <>
            <PillLink href="/docs/getting-started">
              <T k="docs.home.p3" />
            </PillLink>
            <PillLink href="/register" variant="secondary">
              <T k="docs.home.p4" />
            </PillLink>
          </>
        }
      />

      {/* Continuous table of contents: every group stacked top to bottom,
          its pages nested underneath, as one flowing outline */}
      <div className="max-w-2xl">
        {docsNav.map((group) => (
          <GroupBlock key={group.title} group={group} />
        ))}
      </div>

      {/* Help CTA */}
      <section className={cn(cardSurface, "mt-14 p-8 text-center sm:p-10")}>
        <h2 className="pv2-h3 text-2xl">
          <T k="docs.home.p5" />
        </h2>
        <p className="pv2-body mx-auto mt-2 max-w-md">
          <T k="docs.home.p6" />
        </p>
        <div className="pv2-ctas">
          <a
            href={GITHUB_REPO}
            target="_blank"
            rel="noopener noreferrer"
            className={pillClass("secondary")}
          >
            GitHub
            <ExternalLink className="h-3.5 w-3.5" />
          </a>
          <a href={`mailto:${SUPPORT_EMAIL}`} className={pillClass("secondary")}>
            <T k="docs.home.p7" />
          </a>
        </div>
      </section>
    </div>
  );
}
