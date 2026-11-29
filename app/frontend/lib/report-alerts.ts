import type { AdminBugReport } from "@/lib/api";

/** Newest report the admin has already been told about, per account and browser. */
const seenKey = (userId: string) => `zcrypt-reports-seen:${userId}`;

export function readReportsSeenAt(userId: string): string | null {
  try {
    return localStorage.getItem(seenKey(userId));
  } catch {
    return null;
  }
}

export function markReportsSeenAt(userId: string, createdAt: string): void {
  try {
    const prev = localStorage.getItem(seenKey(userId));
    if (!prev || Date.parse(createdAt) > Date.parse(prev)) {
      localStorage.setItem(seenKey(userId), createdAt);
    }
  } catch {
    /* storage blocked: the alert shows again next time */
  }
}

/** Open reports filed after `seenAt`, newest first. Everything is new when nothing was seen. */
export function unseenReports(reports: AdminBugReport[], seenAt: string | null): AdminBugReport[] {
  const after = seenAt ? Date.parse(seenAt) : Number.NEGATIVE_INFINITY;
  return reports
    .filter((r) => r.status === "open" && Date.parse(r.created_at) > after)
    .sort((a, b) => Date.parse(b.created_at) - Date.parse(a.created_at));
}

export function newestCreatedAt(reports: AdminBugReport[]): string | null {
  let newest: string | null = null;
  for (const r of reports) {
    if (!newest || Date.parse(r.created_at) > Date.parse(newest)) newest = r.created_at;
  }
  return newest;
}

export const ADMIN_REPORTS_ROUTE = "/admin/reports";
export const REPORT_ALERTS_PAGE_SIZE = 20;
