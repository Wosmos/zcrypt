import { describe, it, expect, beforeEach, vi } from "vitest";
import type { AdminBugReport } from "@/lib/api";
import {
  markReportsSeenAt,
  newestCreatedAt,
  readReportsSeenAt,
  unseenReports,
} from "@/lib/report-alerts";

const report = (id: string, created_at: string, status = "open") =>
  ({ id, created_at, status }) as AdminBugReport;

beforeEach(() => {
  localStorage.clear();
  vi.restoreAllMocks();
});

describe("unseenReports", () => {
  const reports = [
    report("old", "2026-11-20T10:00:00Z"),
    report("new", "2026-11-25T10:00:00Z"),
    report("newest", "2026-11-26T10:00:00Z"),
  ];

  it("counts every open report as new when nothing was seen", () => {
    expect(unseenReports(reports, null).map((r) => r.id)).toEqual(["newest", "new", "old"]);
  });

  it("returns only reports filed after the seen mark, newest first", () => {
    expect(unseenReports(reports, "2026-11-20T10:00:00Z").map((r) => r.id)).toEqual([
      "newest",
      "new",
    ]);
  });

  it("returns nothing once the newest was seen", () => {
    expect(unseenReports(reports, "2026-11-26T10:00:00Z")).toEqual([]);
  });

  it("ignores reports that are no longer open", () => {
    const mixed = [report("done", "2026-11-27T10:00:00Z", "fixed"), ...reports];
    expect(unseenReports(mixed, "2026-11-25T10:00:00Z").map((r) => r.id)).toEqual(["newest"]);
  });
});

describe("newestCreatedAt", () => {
  it("picks the latest time whatever the order", () => {
    expect(
      newestCreatedAt([
        report("a", "2026-11-25T10:00:00Z"),
        report("b", "2026-11-26T10:00:00Z"),
        report("c", "2026-11-24T10:00:00Z"),
      ]),
    ).toBe("2026-11-26T10:00:00Z");
  });

  it("is null for no reports", () => {
    expect(newestCreatedAt([])).toBeNull();
  });
});

describe("the seen mark", () => {
  it("is kept per account", () => {
    markReportsSeenAt("u1", "2026-11-25T10:00:00Z");
    expect(readReportsSeenAt("u1")).toBe("2026-11-25T10:00:00Z");
    expect(readReportsSeenAt("u2")).toBeNull();
  });

  it("only moves forward", () => {
    markReportsSeenAt("u1", "2026-11-25T10:00:00Z");
    markReportsSeenAt("u1", "2026-11-20T10:00:00Z");
    expect(readReportsSeenAt("u1")).toBe("2026-11-25T10:00:00Z");
    markReportsSeenAt("u1", "2026-11-26T10:00:00Z");
    expect(readReportsSeenAt("u1")).toBe("2026-11-26T10:00:00Z");
  });

  it("reads as unseen and does not throw when storage is blocked", () => {
    vi.spyOn(Storage.prototype, "getItem").mockImplementation(() => {
      throw new Error("blocked");
    });
    expect(readReportsSeenAt("u1")).toBeNull();
    expect(() => markReportsSeenAt("u1", "2026-11-25T10:00:00Z")).not.toThrow();
  });
});
