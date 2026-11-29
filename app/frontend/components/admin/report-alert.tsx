"use client";

import { useEffect, useMemo, useState } from "react";
import { usePathname, useRouter } from "next/navigation";
import { useTranslations } from "next-intl";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { useOpenWhenClear } from "@/hooks/useOpenWhenClear";
import { adminListBugReports } from "@/lib/api";
import { subscribeEvents } from "@/lib/event-stream";
import {
  ADMIN_REPORTS_ROUTE,
  REPORT_ALERTS_PAGE_SIZE,
  markReportsSeenAt,
  newestCreatedAt,
  readReportsSeenAt,
  unseenReports,
} from "@/lib/report-alerts";
import { formatRelativeTime } from "@/lib/utils";
import { useNotificationStore } from "@/store/notifications";
import { toast } from "@/store/toast";

const SHOWN_IN_DIALOG = 5;
const ALERT_QUERY_KEY = ["admin", "list", "bug-reports", "alert"] as const;

/** Tells an admin about reports filed since they last looked. Web build only. */
export function AdminReportAlert({ userId }: { userId: string }) {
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
