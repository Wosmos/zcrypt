"use client";

import { useEffect, useMemo, useRef, useState } from "react";
import { usePathname, useRouter } from "next/navigation";
import { useTranslations } from "next-intl";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useTour } from "@/components/onboarding/tour-provider";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { adminListBugReports, listBugReplies, markBugRepliesSeen, type BugReply } from "@/lib/api";
import { showsAdmin } from "@/lib/build-target";
import { subscribeEvents } from "@/lib/event-stream";
import { qk } from "@/lib/query-keys";
import {
  ADMIN_REPORTS_ROUTE,
  REPORT_ALERTS_PAGE_SIZE,
  markReportsSeenAt,
  newestCreatedAt,
  readReportsSeenAt,
  unseenReports,
} from "@/lib/report-alerts";
import { formatRelativeTime } from "@/lib/utils";
import { useAuthStore } from "@/store/auth";
import { useNotificationStore } from "@/store/notifications";
import { toast } from "@/store/toast";
import { useWhatsNewStore } from "@/store/whats-new";

const FIRST_DELAY_MS = 2500;
const RETRY_MS = 1500;
const SHOWN_IN_DIALOG = 5;
const ALERT_QUERY_KEY = ["admin", "list", "bug-reports", "alert"] as const;

/** Runs `open` once the tour and the What's new dialog are out of the way. */
function useOpenWhenClear(wanted: boolean, open: () => void) {
  const { isActive } = useTour();
  const openRef = useRef(open);
  useEffect(() => {
    openRef.current = open;
  });
  useEffect(() => {
    if (!wanted) return;
    let timer: ReturnType<typeof setTimeout>;
    const attempt = () => {
      if (isActive() || useWhatsNewStore.getState().open) {
        timer = setTimeout(attempt, RETRY_MS);
        return;
      }
      openRef.current();
    };
    timer = setTimeout(attempt, FIRST_DELAY_MS);
    return () => clearTimeout(timer);
  }, [wanted, isActive]);
}

function AdminReportAlert({ userId }: { userId: string }) {
  const t = useTranslations("ui.reportAlerts");
  const router = useRouter();
  const pathname = usePathname();
  const queryClient = useQueryClient();
  const addNotification = useNotificationStore((s) => s.add);
  const onReportsPage = pathname.startsWith(ADMIN_REPORTS_ROUTE);
  const [seenAt, setSeenAt] = useState(() => readReportsSeenAt(userId));
  const [open, setOpen] = useState(false);
  const [announced, setAnnounced] = useState(false);

  const { data } = useQuery({
    queryKey: ALERT_QUERY_KEY,
    queryFn: () =>
      adminListBugReports("open", {
        limit: REPORT_ALERTS_PAGE_SIZE,
        offset: 0,
        sort: "created_at",
        order: "desc",
      }),
  });
  const fresh = useMemo(() => unseenReports(data?.reports ?? [], seenAt), [data, seenAt]);
  const newest = useMemo(() => newestCreatedAt(fresh), [fresh]);

  const markSeen = () => {
    if (!newest) return;
    markReportsSeenAt(userId, newest);
    setSeenAt(newest);
  };

  useEffect(() => {
    if (!onReportsPage || !newest) return;
    markReportsSeenAt(userId, newest);
    queueMicrotask(() => setSeenAt(newest));
  }, [onReportsPage, newest, userId]);

  const pending = fresh.length > 0 && !onReportsPage && !announced;
  useOpenWhenClear(pending, () => {
    setAnnounced(true);
    addNotification({
      type: "info",
      category: "report",
      title: t("adminTitle", { count: fresh.length }),
      message: fresh[0]?.description ?? "",
      href: ADMIN_REPORTS_ROUTE,
    });
    setOpen(true);
  });

  useEffect(
    () =>
      subscribeEvents({
        bugReported: () => {
          setAnnounced(true);
          addNotification({
            type: "info",
            category: "report",
            title: t("liveTitle"),
            message: t("liveBody"),
            href: ADMIN_REPORTS_ROUTE,
          });
          toast.info(t("liveTitle"), {
            label: t("review"),
            onClick: () => router.push(ADMIN_REPORTS_ROUTE),
          });
          void queryClient.invalidateQueries({ queryKey: ["admin", "list", "bug-reports"] });
        },
      }),
    [addNotification, queryClient, router, t],
  );

  const close = () => {
    setOpen(false);
    markSeen();
  };
  const shown = fresh.slice(0, SHOWN_IN_DIALOG);

  return (
    <Dialog open={open} onOpenChange={(next) => !next && close()}>
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>{t("adminTitle", { count: fresh.length })}</DialogTitle>
          <DialogDescription>{t("adminBody")}</DialogDescription>
        </DialogHeader>
        <ul className="max-h-[50vh] space-y-2 overflow-y-auto">
          {shown.map((r) => (
            <li
              key={r.id}
              className="rounded-xl border border-[var(--color-border)] bg-[var(--color-surface-1)] px-3.5 py-2.5"
            >
              <p className="line-clamp-2 break-words text-sm text-[var(--color-text)]">
                {r.description}
              </p>
              <p className="mt-1 truncate text-xs text-[var(--color-text-muted)]">
                {r.username || r.email || t("signedOut")} · {formatRelativeTime(r.created_at)}
              </p>
            </li>
          ))}
        </ul>
        {fresh.length > shown.length && (
          <p className="text-xs text-[var(--color-text-muted)]">
            {t("more", { count: fresh.length - shown.length })}
          </p>
        )}
        <DialogFooter className="gap-2 sm:space-x-0">
          <Button variant="ghost" onClick={close}>
            {t("later")}
          </Button>
          <Button
            onClick={() => {
              close();
              router.push(ADMIN_REPORTS_ROUTE);
            }}
          >
            {t("review")}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

const announcedReplies = new Set<string>();

function ReplyAlert() {
  const t = useTranslations("ui.reportAlerts");
  const queryClient = useQueryClient();
  const addNotification = useNotificationStore((s) => s.add);
  const [open, setOpen] = useState(false);

  const { data } = useQuery({ queryKey: qk.bugReplies, queryFn: listBugReplies });
  const unseen = useMemo(() => (data ?? []).filter((r) => !r.seen), [data]);

  useEffect(
    () =>
      subscribeEvents({
        bugReply: () => void queryClient.invalidateQueries({ queryKey: qk.bugReplies }),
      }),
    [queryClient],
  );

  useEffect(() => {
    for (const r of unseen) {
      const key = `${r.id}:${r.replied_at}`;
      if (announcedReplies.has(key)) continue;
      announcedReplies.add(key);
      addNotification({
        type: "info",
        category: "report",
        title: t("replyTitle"),
        message: r.reply,
      });
    }
  }, [unseen, addNotification, t]);

  useOpenWhenClear(unseen.length > 0 && !open, () => setOpen(true));

  const close = () => {
    setOpen(false);
    queryClient.setQueryData<BugReply[]>(qk.bugReplies, (prev) =>
      prev?.map((r) => ({ ...r, seen: true })),
    );
    void markBugRepliesSeen().catch(() => {
      void queryClient.invalidateQueries({ queryKey: qk.bugReplies });
    });
  };

  return (
    <Dialog open={open && unseen.length > 0} onOpenChange={(next) => !next && close()}>
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>{t("replyTitle")}</DialogTitle>
          <DialogDescription>{t("replyBody")}</DialogDescription>
        </DialogHeader>
        <ul className="max-h-[55vh] space-y-4 overflow-y-auto">
          {unseen.map((r) => (
            <li key={r.id} className="space-y-2">
              <div>
                <p className="text-xs text-[var(--color-text-muted)]">{t("youWrote")}</p>
                <p className="mt-0.5 line-clamp-3 whitespace-pre-wrap break-words text-sm text-[var(--color-text-secondary)]">
                  {r.description}
                </p>
              </div>
              <div className="rounded-xl border border-[var(--color-accent)]/25 bg-[var(--color-accent)]/[0.06] px-3.5 py-2.5">
                <p className="text-xs text-[var(--color-text-muted)]">{t("ourReply")}</p>
                <p className="mt-0.5 whitespace-pre-wrap break-words text-sm text-[var(--color-text)]">
                  {r.reply}
                </p>
              </div>
            </li>
          ))}
        </ul>
        <DialogFooter>
          <Button onClick={close}>{t("gotIt")}</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

/** Tells an admin about new reports, and a reporter about a reply, when the app opens and live. */
export function ReportAlerts() {
  const user = useAuthStore((s) => s.user);
  if (!user?.id) return null;
  return (
    <>
      {showsAdmin(user.role) && <AdminReportAlert userId={user.id} />}
      <ReplyAlert />
    </>
  );
}
