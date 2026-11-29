"use client";

import { useEffect, useMemo, useState } from "react";
import dynamic from "next/dynamic";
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
import { listBugReplies, markBugRepliesSeen, type BugReply } from "@/lib/api";
import { showsAdmin } from "@/lib/build-target";
import { subscribeEvents } from "@/lib/event-stream";
import { qk } from "@/lib/query-keys";
import { useAuthStore } from "@/store/auth";
import { useNotificationStore } from "@/store/notifications";

// The app builds ship no admin code: the condition is inlined at build time,
// so the import below is dropped from them.
const AdminReportAlert =
  process.env.NEXT_PUBLIC_NATIVE_BUILD !== "1"
    ? dynamic(() => import("@/components/admin/report-alert").then((m) => m.AdminReportAlert), {
        ssr: false,
      })
    : null;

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
      {AdminReportAlert && showsAdmin(user.role) && <AdminReportAlert userId={user.id} />}
      <ReplyAlert />
    </>
  );
}
