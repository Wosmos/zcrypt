import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { PlatformStatus, RepoInfo } from "@/types";
import { PausedError } from "@/lib/transport";
import { TelegramApiError } from "@/lib/telegram-direct";

const m = vi.hoisted(() => ({
  getPlatformCredentials: vi.fn(),
  listRepos: vi.fn(),
  registerRepo: vi.fn(),
  deactivateRepo: vi.fn(),
  probeTelegram: vi.fn(),
  ensurePlatformStatus: vi.fn(),
  uploadTelegramChunk: vi.fn(),
}));

vi.mock("@/lib/api", () => ({
  getPlatformCredentials: m.getPlatformCredentials,
  listRepos: m.listRepos,
  registerRepo: m.registerRepo,
  deactivateRepo: m.deactivateRepo,
}));
vi.mock("@/lib/telegram-reach", () => ({ probeTelegram: m.probeTelegram }));
vi.mock("@/store/platform", () => ({ ensurePlatformStatus: m.ensurePlatformStatus }));
vi.mock("@/lib/telegram-direct", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/lib/telegram-direct")>()),
  uploadTelegramChunk: m.uploadTelegramChunk,
}));

async function load() {
  vi.resetModules();
  const direct = await import("@/lib/byos-direct");
  const cache = await import("@/lib/platform-credentials");
  return { ...direct, ...cache };
}

const OWN_TELEGRAM: PlatformStatus = {
  platform: "telegram",
  connected: true,
  username: "vault_bot",
  is_global: false,
};
const CREDS = { platform: "telegram", token: "123:SECRET|-100777", account: "vault_bot" };
const TARGET = {
  platform: "telegram",
  account: "vault_bot",
  telegram: { botToken: "123:SECRET", chatId: "-100777" },
};

beforeEach(() => {
  for (const fn of Object.values(m)) fn.mockReset();
  m.ensurePlatformStatus.mockResolvedValue([OWN_TELEGRAM]);
  m.probeTelegram.mockResolvedValue("ok");
  m.getPlatformCredentials.mockResolvedValue(CREDS);
  m.registerRepo.mockResolvedValue({ stored: true });
  m.deactivateRepo.mockResolvedValue({ deactivated: true });
});

afterEach(() => {
  vi.useRealTimers();
});

describe("resolveWebDirect", () => {
  it("goes direct when Telegram is chosen, owned, reachable and the token loads", async () => {
    const d = await load();
    expect(await d.resolveWebDirect("telegram")).toEqual(TARGET);
    expect(await d.resolveWebDirect(undefined)).toEqual(TARGET);
    expect(m.getPlatformCredentials).toHaveBeenCalledTimes(1);
    expect(m.getPlatformCredentials).toHaveBeenCalledWith("telegram");
  });

  it("relays when another platform is chosen", async () => {
    const d = await load();
    expect(await d.resolveWebDirect("github")).toBeNull();
    expect(m.ensurePlatformStatus).not.toHaveBeenCalled();
  });

  it("relays when the only Telegram is a shared or disconnected one", async () => {
    const d = await load();
    m.ensurePlatformStatus.mockResolvedValue([
      { ...OWN_TELEGRAM, is_global: true },
      { ...OWN_TELEGRAM, connected: false },
      { platform: "github", connected: true, is_global: false },
    ]);
    expect(await d.resolveWebDirect("telegram")).toBeNull();
    expect(m.probeTelegram).not.toHaveBeenCalled();
  });

  it("relays when this browser cannot reach Telegram", async () => {
    const d = await load();
    m.probeTelegram.mockResolvedValue("blocked");
    expect(await d.resolveWebDirect("telegram")).toBeNull();
    expect(m.getPlatformCredentials).not.toHaveBeenCalled();
  });

  it("relays when the token cannot be fetched or is malformed, and retries the fetch later", async () => {
    const d = await load();
    m.getPlatformCredentials.mockRejectedValueOnce(new Error("404"));
    expect(await d.resolveWebDirect("telegram")).toBeNull();
    m.getPlatformCredentials.mockResolvedValueOnce({ ...CREDS, token: "no-separator" });
    expect(await d.resolveWebDirect("telegram")).toBeNull();
    expect(m.getPlatformCredentials).toHaveBeenCalledTimes(2);
  });

  it("stays relay for the rest of the page session once switched off", async () => {
    const d = await load();
    expect(d.isWebDirectDisabled()).toBe(false);
    d.disableWebDirect();
    expect(d.isWebDirectDisabled()).toBe(true);
    expect(await d.resolveWebDirect("telegram")).toBeNull();
  });

  it("goes direct again once Telegram answered after an earlier fallback", async () => {
    const d = await load();
    d.disableWebDirect();
    expect(await d.resolveWebDirect("telegram")).toBeNull();
    d.enableWebDirect();
    expect(d.isWebDirectDisabled()).toBe(false);
    expect(await d.resolveWebDirect("telegram")).toEqual(TARGET);
  });

  it("refetches the token after sign-out cleared it", async () => {
    const d = await load();
    await d.resolveWebDirect("telegram");
    d.forgetPlatformCredentials();
    await d.resolveWebDirect("telegram");
    expect(m.getPlatformCredentials).toHaveBeenCalledTimes(2);
  });

  it("drops a token that arrives after sign-out", async () => {
    const d = await load();
    let finish: (v: unknown) => void = () => {};
    m.getPlatformCredentials.mockReturnValueOnce(new Promise((r) => (finish = r)));
    const pending = d.resolveWebDirect("telegram");
    await vi.waitFor(() => expect(m.getPlatformCredentials).toHaveBeenCalled());
    d.forgetPlatformCredentials();
    finish(CREDS);
    expect(await pending).toEqual(TARGET);
    expect(d.cachedPlatformCredentials("telegram")).toBeUndefined();
  });
});

describe("directPossible", () => {
  it("is true for Telegram or Auto with an owned Telegram and a loadable token, whatever the network does", async () => {
    const d = await load();
    m.probeTelegram.mockResolvedValue("blocked");
    expect(await d.directPossible("telegram")).toBe(true);
    expect(await d.directPossible(undefined)).toBe(true);
    expect(m.probeTelegram).not.toHaveBeenCalled();
  });

  it("is false for another platform without asking for the platform status", async () => {
    const d = await load();
    expect(await d.directPossible("github")).toBe(false);
    expect(m.ensurePlatformStatus).not.toHaveBeenCalled();
  });

  it("is false when the only Telegram is shared", async () => {
    const d = await load();
    m.ensurePlatformStatus.mockResolvedValue([{ ...OWN_TELEGRAM, is_global: true }]);
    expect(await d.directPossible("telegram")).toBe(false);
    expect(m.getPlatformCredentials).not.toHaveBeenCalled();
  });

  it("is false when the token cannot be fetched", async () => {
    const d = await load();
    m.getPlatformCredentials.mockRejectedValue(new Error("404"));
    expect(await d.directPossible("telegram")).toBe(false);
  });
});

describe("ReconnectTelegramError", () => {
  it("is a named Error carrying its message", async () => {
    const d = await load();
    const err = new d.ReconnectTelegramError("reconnect please");
    expect(err).toBeInstanceOf(Error);
    expect(err.name).toBe("ReconnectTelegramError");
    expect(err.message).toBe("reconnect please");
  });
});

describe("directTargetForResume", () => {
  it("continues a Telegram session without probing, and refuses other platforms", async () => {
    const d = await load();
    m.probeTelegram.mockResolvedValue("blocked");
    d.disableWebDirect();
    expect(await d.directTargetForResume("telegram")).toEqual(TARGET);
    expect(await d.directTargetForResume("github")).toBeNull();
    expect(m.probeTelegram).not.toHaveBeenCalled();
  });
});

describe("resolveDirectRepo", () => {
  const existing: RepoInfo = {
    id: "telegram_vault_bot_core-cache-v1_aaaaaaaaaaaa",
    platform: "telegram",
    account: "vault_bot",
    name: "core-cache-v1",
    url: "tg:-100777/core-cache-v1",
    used_bytes: 10,
    max_bytes: 0,
    active: true,
  };

  it("reuses the active repo of this account while it has room", async () => {
    const d = await load();
    m.listRepos.mockResolvedValue([
      { ...existing, id: "other-account", account: "someone" },
      { ...existing, id: "inactive", active: false },
      existing,
    ]);
    expect(await d.resolveDirectRepo(TARGET as never)).toBe(existing);
    expect(m.registerRepo).not.toHaveBeenCalled();
  });

  it("registers a disguised repo in the user's chat when there is none", async () => {
    const d = await load();
    m.listRepos.mockResolvedValue([]);
    const repo = await d.resolveDirectRepo(TARGET as never);
    expect(repo.name).toMatch(/^[a-z]+-[a-z]+-v1$/);
    expect(repo.url).toBe(`tg:-100777/${repo.name}`);
    expect(repo.id).toMatch(new RegExp(`^telegram_vault_bot_${repo.name}_[0-9a-f]{12}$`));
    expect(repo).toMatchObject({
      platform: "telegram",
      account: "vault_bot",
      used_bytes: 0,
      max_bytes: d.TELEGRAM_REPO_THRESHOLD,
      active: true,
    });
    expect(m.registerRepo).toHaveBeenCalledWith(repo);
  });

  it("retires a full repo and rotates to the next one", async () => {
    const d = await load();
    m.listRepos.mockResolvedValue([{ ...existing, used_bytes: d.TELEGRAM_REPO_THRESHOLD }]);
    const repo = await d.resolveDirectRepo(TARGET as never);
    expect(m.deactivateRepo).toHaveBeenCalledWith(existing.id);
    expect(repo.name).toMatch(/-v2$/);
  });

  it("shares one lookup between files resolving at the same time", async () => {
    const d = await load();
    m.listRepos.mockResolvedValue([]);
    const [a, b] = await Promise.all([
      d.resolveDirectRepo(TARGET as never),
      d.resolveDirectRepo(TARGET as never),
    ]);
    expect(a).toBe(b);
    expect(m.registerRepo).toHaveBeenCalledTimes(1);
    await d.resolveDirectRepo(TARGET as never);
    expect(m.listRepos).toHaveBeenCalledTimes(2);
  });
});

describe("pushDirectChunk", () => {
  const data = new Uint8Array([1, 2]);

  it("pushes with the user's own bot and returns the locator", async () => {
    const d = await load();
    m.uploadTelegramChunk.mockResolvedValue("5:F");
    const onProgress = vi.fn();
    const signal = new AbortController().signal;
    expect(await d.pushDirectChunk(TARGET as never, data, { onProgress, signal })).toBe("5:F");
    expect(m.uploadTelegramChunk).toHaveBeenCalledWith(TARGET.telegram, data, {
      onProgress,
      signal,
      failFastOnTransport: undefined,
    });
  });

  it("tries the whole push twice when a failure is transient", async () => {
    vi.useFakeTimers();
    const d = await load();
    m.uploadTelegramChunk
      .mockRejectedValueOnce(new TypeError("offline"))
      .mockResolvedValueOnce("6:G");
    const pending = d.pushDirectChunk(TARGET as never, data);
    await vi.advanceTimersByTimeAsync(1000);
    expect(await pending).toBe("6:G");

    m.uploadTelegramChunk.mockRejectedValue(new TypeError("still down"));
    const failing = d.pushDirectChunk(TARGET as never, data).catch((e: unknown) => e);
    await vi.advanceTimersByTimeAsync(1000);
    expect(((await failing) as Error).message).toBe("still down");
  });

  it("does not push again after a refusal that retrying cannot fix", async () => {
    const d = await load();
    m.uploadTelegramChunk.mockRejectedValue(new TelegramApiError("chat not found", 400, 0));
    await expect(d.pushDirectChunk(TARGET as never, data)).rejects.toThrow("chat not found");
    expect(m.uploadTelegramChunk).toHaveBeenCalledTimes(1);
  });

  it("checks shouldStop before pushing again", async () => {
    vi.useFakeTimers();
    const d = await load();
    let stop = false;
    m.uploadTelegramChunk.mockImplementation(async () => {
      stop = true;
      throw new TypeError("offline");
    });
    const pending = d.pushDirectChunk(TARGET as never, data, { shouldStop: () => stop });
    const settled = pending.catch((e: unknown) => e);
    await vi.advanceTimersByTimeAsync(1000);
    expect(await settled).toMatchObject({ name: "PausedError" });
    expect(m.uploadTelegramChunk).toHaveBeenCalledTimes(1);
  });

  it("deletes a pushed chunk's messages on request", async () => {
    const fetchMock = vi.fn().mockResolvedValue(new Response("{}"));
    vi.stubGlobal("fetch", fetchMock);
    const d = await load();
    await d.discardDirectChunk(TARGET as never, "8:F1,9:F2");
    expect(fetchMock).toHaveBeenCalledTimes(2);
    vi.unstubAllGlobals();
  });

  it("fails a first chunk fast when Telegram never answers", async () => {
    const d = await load();
    m.uploadTelegramChunk.mockRejectedValue(new TypeError("Network request failed"));
    const err = await d.pushDirectChunk(TARGET as never, data, { probe: true }).catch((e) => e);
    expect(d.isDirectUnreachable(err)).toBe(true);
    expect(m.uploadTelegramChunk).toHaveBeenCalledTimes(1);
    expect(m.uploadTelegramChunk.mock.calls[0][2]).toMatchObject({ failFastOnTransport: true });
  });

  it("never retries a pause", async () => {
    const d = await load();
    m.uploadTelegramChunk.mockRejectedValue(new PausedError());
    await expect(d.pushDirectChunk(TARGET as never, data)).rejects.toThrow("Upload paused");
    expect(m.uploadTelegramChunk).toHaveBeenCalledTimes(1);
    expect(d.isDirectUnreachable(new PausedError())).toBe(false);
  });
});

describe("resolveGitlabDirect", () => {
  const OWN_GITLAB: PlatformStatus = { platform: "gitlab", connected: true, username: "alice", is_global: false };
  const GITLAB_CREDS = { platform: "gitlab", token: "glpat-SECRET", account: "alice" };

  it("returns the user's own GitLab token", async () => {
    m.ensurePlatformStatus.mockResolvedValue([OWN_GITLAB]);
    m.getPlatformCredentials.mockResolvedValue(GITLAB_CREDS);
    const { resolveGitlabDirect } = await load();

    expect(await resolveGitlabDirect()).toEqual({ account: "alice", token: "glpat-SECRET" });
    expect(m.getPlatformCredentials).toHaveBeenCalledWith("gitlab");
  });

  it("still reads GitLab directly when this browser cannot reach Telegram", async () => {
    m.ensurePlatformStatus.mockResolvedValue([OWN_GITLAB]);
    m.getPlatformCredentials.mockResolvedValue(GITLAB_CREDS);
    const { resolveGitlabDirect, disableWebDirect } = await load();
    disableWebDirect();

    expect(await resolveGitlabDirect()).toEqual({ account: "alice", token: "glpat-SECRET" });
  });

  it("returns null when the token cannot be fetched", async () => {
    m.ensurePlatformStatus.mockResolvedValue([OWN_GITLAB]);
    m.getPlatformCredentials.mockRejectedValue(new Error("404"));
    const { resolveGitlabDirect } = await load();

    expect(await resolveGitlabDirect()).toBeNull();
  });

  it("never fetches a token for the shared pool's GitLab", async () => {
    m.ensurePlatformStatus.mockResolvedValue([{ ...OWN_GITLAB, is_global: true }]);
    m.getPlatformCredentials.mockResolvedValue(GITLAB_CREDS);
    const { resolveGitlabDirect } = await load();

    expect(await resolveGitlabDirect()).toBeNull();
    expect(m.getPlatformCredentials).not.toHaveBeenCalled();
  });
});
