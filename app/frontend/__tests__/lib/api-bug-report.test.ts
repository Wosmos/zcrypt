import { describe, it, expect, beforeEach, vi } from "vitest";

const { getState } = vi.hoisted(() => ({
  getState: vi.fn<() => { accessToken: string | null }>(() => ({ accessToken: null })),
}));
vi.mock("@/store/auth", () => ({ useAuthStore: { getState } }));
const { refresh } = vi.hoisted(() => ({ refresh: vi.fn() }));
vi.mock("@/lib/auth-fetch", () => ({
  tryRefreshToken: refresh,
  shouldRefreshOn401: (token: string | null) => Boolean(token),
}));

import {
  adminReplyBugReport,
  listBugReplies,
  markBugRepliesSeen,
  submitBugReport,
} from "@/lib/api";

let fetchMock: ReturnType<typeof vi.fn>;
beforeEach(() => {
  fetchMock = vi.fn().mockResolvedValue({
    ok: true,
    status: 201,
    text: async () => '{"success":true}',
    json: async () => ({ success: true }),
  } as Response);
  vi.stubGlobal("fetch", fetchMock);
});

const input = {
  description: "d",
  kind: "idea" as const,
  contact_email: "a@b.co",
  website: "",
  elapsed_ms: 4200,
  app_version: "1",
  platform: "web",
  route: "/feedback",
  user_agent: "ua",
};

describe("submitBugReport", () => {
  it("posts the feedback fields without an Authorization header when signed out", async () => {
    getState.mockReturnValue({ accessToken: null });
    await expect(submitBugReport(input)).resolves.toEqual({ success: true });
    const [url, init] = fetchMock.mock.calls[0];
    expect(url).toContain("/api/feedback/bug");
    expect(init.method).toBe("POST");
    expect(init.headers.Authorization).toBeUndefined();
    expect(JSON.parse(init.body)).toEqual(input);
  });

  it("attaches the token when signed in", async () => {
    getState.mockReturnValue({ accessToken: "tok" });
    await submitBugReport(input);
    expect(fetchMock.mock.calls[0][1].headers.Authorization).toBe("Bearer tok");
  });

  it("does not refresh or loop on a 401 when signed out", async () => {
    getState.mockReturnValue({ accessToken: null });
    fetchMock.mockResolvedValue({
      ok: false,
      status: 401,
      text: async () => '{"error":"nope"}',
    } as Response);
    await expect(submitBugReport(input)).rejects.toThrow("nope");
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(refresh).not.toHaveBeenCalled();
  });
});

describe("bug report replies", () => {
  const ok = (body: unknown) =>
    ({
      ok: true,
      status: 200,
      text: async () => JSON.stringify(body),
      json: async () => body,
    }) as Response;

  beforeEach(() => {
    getState.mockReturnValue({ accessToken: "tok" });
  });

  it("posts the admin's reply to that report", async () => {
    fetchMock.mockResolvedValueOnce(ok({ id: "r1", in_app: true, emailed: false }));
    const res = await adminReplyBugReport("r1", "Fixed");
    expect(res).toEqual({ id: "r1", in_app: true, emailed: false });
    const [url, init] = fetchMock.mock.calls[0];
    expect(String(url)).toContain("/api/admin/bug-reports/r1/reply");
    expect(init.method).toBe("POST");
    expect(JSON.parse(init.body)).toEqual({ reply: "Fixed" });
  });

  it("lists the caller's replies, and treats a null list as empty", async () => {
    fetchMock.mockResolvedValueOnce(ok({ replies: [{ id: "r1", reply: "Fixed", seen: false }] }));
    expect(await listBugReplies()).toEqual([{ id: "r1", reply: "Fixed", seen: false }]);
    expect(String(fetchMock.mock.calls[0][0])).toContain("/api/feedback/replies");

    fetchMock.mockResolvedValueOnce(ok({ replies: null }));
    expect(await listBugReplies()).toEqual([]);
  });

  it("marks the caller's replies as seen", async () => {
    fetchMock.mockResolvedValueOnce(ok({ success: true }));
    await markBugRepliesSeen();
    const [url, init] = fetchMock.mock.calls[0];
    expect(String(url)).toContain("/api/feedback/replies/seen");
    expect(init.method).toBe("POST");
  });
});
