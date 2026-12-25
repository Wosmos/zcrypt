import { describe, it, expect, beforeEach, afterEach, vi } from "vitest";
import { render, screen, waitFor, fireEvent, cleanup } from "@testing-library/react";
import { ApiError } from "@/lib/http-error";

const api = vi.hoisted(() => ({
  getShareInfo: vi.fn(),
  getShareFileMeta: vi.fn(),
  getShareChunk: vi.fn(),
  completeShareDownload: vi.fn(),
  getSendInfo: vi.fn(),
  getSendMeta: vi.fn(),
  getSendChunk: vi.fn(),
  getFolderShareInfo: vi.fn(),
  getFolderShareFileMeta: vi.fn(),
  getFolderShareChunk: vi.fn(),
  completeFolderShareDownload: vi.fn(),
}));

vi.mock("next-intl", async () => {
  const actual = await vi.importActual<typeof import("next-intl")>("next-intl");
  const { mergeMessages } = await import("@/lib/i18n");
  const { APP_SECTIONS_EN } = await import("@/messages/app-sections");
  const base = (await import("@/messages/en.json")).default as Record<string, unknown>;
  const messages = APP_SECTIONS_EN.reduce((acc, sec) => mergeMessages(acc, sec), base);
  const cache = new Map<string, unknown>();
  return {
    ...actual,
    useTranslations: (ns?: string) => {
      const key = ns ?? "";
      if (!cache.has(key)) {
        cache.set(key, actual.createTranslator({ locale: "en", messages, namespace: ns } as never));
      }
      return cache.get(key);
    },
  };
});
vi.mock("next/navigation", () => ({
  useParams: () => ({ token: "tok" }),
  useSearchParams: () => new URLSearchParams(),
}));
vi.mock("@/lib/api", () => api);
vi.mock("@/lib/share-link", () => ({
  keyFromFragment: () => "AAAA",
  pathManifestFromFragment: async () => ({}),
}));
vi.mock("@/lib/crypto", async (orig) => ({
  ...(await orig<typeof import("@/lib/crypto")>()),
  fromBase64: () => new Uint8Array(32),
  unwrapKey: async () => new Uint8Array(32),
  decryptChunk: async (_k: unknown, d: Uint8Array) => d,
}));
vi.mock("@/lib/sealed", async (orig) => ({
  ...(await orig<typeof import("@/lib/sealed")>()),
  keyFromBytes: async () => ({}) as CryptoKey,
}));
const zstd = vi.hoisted(() => ({ decompress: vi.fn() }));
vi.mock("@/lib/zstd", () => ({
  getZstdCodec: async () => ({ ZstdStream: { decompress: zstd.decompress } }),
}));
vi.mock("@/lib/send-hash", () => ({ openSendHash: async (h: string) => h }));
vi.mock("@/lib/device-profile", () => ({ getDeviceProfile: () => ({ maxConcurrentDownloads: 4 }) }));

import SharePage from "@/app/s/[token]/page";
import FolderSharePage from "@/app/f/[token]/page";
import SendDownloadPage from "@/app/send/[token]/page";
import { sha256Hex } from "@/lib/crypto";

const meta = (chunks: number) => ({
  wrapped_cek: "w",
  chunk_count: chunks,
  sha256: "x",
  sha256_scheme: "hmac_v1",
  download_ticket: "ticket",
  original_name: "a.bin",
});

const hangUntilAbort = (signal?: AbortSignal) =>
  new Promise<never>((_r, reject) =>
    signal?.addEventListener("abort", () => reject(new DOMException("aborted", "AbortError"))),
  );

beforeEach(() => {
  vi.clearAllMocks();
  api.completeShareDownload.mockResolvedValue(undefined);
  api.completeFolderShareDownload.mockResolvedValue(undefined);
  URL.createObjectURL = vi.fn(() => "blob:x");
  URL.revokeObjectURL = vi.fn();
});
afterEach(() => {
  cleanup();
  delete (window as { showSaveFilePicker?: unknown }).showSaveFilePicker;
});

describe("share page", () => {
  const info = (size: number) => ({
    valid: true,
    has_password: false,
    file_name: "a.bin",
    file_size: size,
  });

  it("cancel aborts the in-flight chunk requests and returns to the start", async () => {
    api.getShareInfo.mockResolvedValue(info(10));
    api.getShareFileMeta.mockResolvedValue(meta(2));
    const signals: AbortSignal[] = [];
    api.getShareChunk.mockImplementation((_t, _i, _p, _tk, signal: AbortSignal) => {
      signals.push(signal);
      return hangUntilAbort(signal);
    });
    render(<SharePage />);
    fireEvent.click(await screen.findByRole("button", { name: /Download/ }));
    await waitFor(() => expect(signals.length).toBe(2));
    fireEvent.click(await screen.findByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(signals.every((s) => s.aborted)).toBe(true));
    expect(await screen.findByRole("button", { name: /Download/ })).toBeInTheDocument();
    expect(api.completeShareDownload).not.toHaveBeenCalled();
  });

  it("refuses a large file in a browser that cannot stream to disk, before fetching anything", async () => {
    api.getShareInfo.mockResolvedValue(info(2 * 1024 ** 3));
    render(<SharePage />);
    fireEvent.click(await screen.findByRole("button", { name: /Download/ }));
    expect(await screen.findByText(/too large to download in this browser/)).toBeInTheDocument();
    expect(api.getShareFileMeta).not.toHaveBeenCalled();
  });

  it("streams a large file to disk in order and confirms the download", async () => {
    api.getShareInfo.mockResolvedValue(info(2 * 1024 ** 3));
    api.getShareFileMeta.mockResolvedValue(meta(3));
    const written: number[] = [];
    const writable = {
      write: vi.fn(async (d: Uint8Array) => void written.push(d[0])),
      close: vi.fn(async () => {}),
      abort: vi.fn(async () => {}),
    };
    const picker = vi.fn(async () => ({ createWritable: async () => writable }));
    (window as { showSaveFilePicker?: unknown }).showSaveFilePicker = picker;
    api.getShareChunk.mockImplementation(async (_t, i: number) => {
      if (i === 0) await new Promise((r) => setTimeout(r, 30));
      return { data: new Uint8Array([i]).buffer, sha256: "", compressed: false };
    });
    render(<SharePage />);
    fireEvent.click(await screen.findByRole("button", { name: /Download/ }));
    await waitFor(() => expect(writable.close).toHaveBeenCalled());
    expect(picker).toHaveBeenCalledWith({ suggestedName: "a.bin" });
    expect(written).toEqual([0, 1, 2]);
    expect(api.completeShareDownload).toHaveBeenCalledWith("tok", "ticket", undefined, expect.anything());
  });

  it("aborts the disk file when a chunk fails for good", async () => {
    api.getShareInfo.mockResolvedValue(info(2 * 1024 ** 3));
    api.getShareFileMeta.mockResolvedValue(meta(2));
    const writable = { write: vi.fn(), close: vi.fn(), abort: vi.fn(async () => {}) };
    (window as { showSaveFilePicker?: unknown }).showSaveFilePicker = async () => ({
      createWritable: async () => writable,
    });
    api.getShareChunk.mockRejectedValue(new ApiError("gone", 403));
    render(<SharePage />);
    fireEvent.click(await screen.findByRole("button", { name: /Download/ }));
    await waitFor(() => expect(writable.abort).toHaveBeenCalled());
    expect(writable.close).not.toHaveBeenCalled();
  });

  it("says the link is no longer valid when its download limit runs out", async () => {
    api.getShareInfo.mockResolvedValue(info(10));
    api.getShareFileMeta.mockRejectedValue(new ApiError("this link is no longer available", 403));
    render(<SharePage />);
    fireEvent.click(await screen.findByRole("button", { name: /Download/ }));
    expect(await screen.findByText("This share link is no longer valid")).toBeInTheDocument();
    expect(screen.queryByText("Incorrect share password.")).toBeNull();
  });

  it("asks for the password again when it was wrong", async () => {
    api.getShareInfo.mockResolvedValue(info(10));
    api.getShareFileMeta.mockRejectedValue(new ApiError("password required", 401));
    render(<SharePage />);
    fireEvent.click(await screen.findByRole("button", { name: /Download/ }));
    expect(await screen.findByText("Incorrect share password.")).toBeInTheDocument();
  });
});

describe("share page key check", () => {
  // The mocked link key can't open a real sealed name, as with a mistyped key.
  it("says the key doesn't match when the sealed file name won't open", async () => {
    api.getShareInfo.mockResolvedValue({
      valid: true,
      has_password: false,
      file_name: "enc1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
      file_size: 1,
    });
    render(<SharePage />);
    expect(await screen.findByText(/This link's key doesn't match the file/)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /Download/ })).toBeNull();
  });
});

describe("folder page", () => {
  const files = (n: number, size = 10) =>
    Array.from({ length: n }, (_, i) => ({ file_id: `f${i}`, name: `n${i}.bin`, size }));
  const folder = (n: number) => ({ valid: true, has_password: false, name: "dir", files: files(n) });

  it("refuses a ZIP over 4 GiB without fetching", async () => {
    api.getFolderShareInfo.mockResolvedValue({ ...folder(5), files: files(5, 900 * 1024 ** 2) });
    render(<FolderSharePage />);
    fireEvent.click(await screen.findByRole("button", { name: /Download all/i }));
    expect(await screen.findByText(/limited to 4 GB/)).toBeInTheDocument();
    expect(api.getFolderShareFileMeta).not.toHaveBeenCalled();
  });

  it("one chunk failing for good aborts the other in-flight chunks", async () => {
    api.getFolderShareInfo.mockResolvedValue(folder(2));
    api.getFolderShareFileMeta.mockResolvedValue(meta(4));
    const signals: AbortSignal[] = [];
    api.getFolderShareChunk.mockImplementation(
      (_t, _f, i: number, _p, _tk, signal: AbortSignal) => {
        signals.push(signal);
        return i === 1 ? Promise.reject(new ApiError("forbidden", 403)) : hangUntilAbort(signal);
      },
    );
    render(<FolderSharePage />);
    fireEvent.click((await screen.findAllByRole("button", { name: "Download" }))[0]);
    await waitFor(() => expect(signals.length).toBe(4));
    await waitFor(() => expect(signals.every((s) => s.aborted)).toBe(true));
    expect(api.completeFolderShareDownload).not.toHaveBeenCalled();
  });

  it("cancel stops a running ZIP and aborts its requests", async () => {
    api.getFolderShareInfo.mockResolvedValue(folder(2));
    api.getFolderShareFileMeta.mockResolvedValue(meta(1));
    const signals: AbortSignal[] = [];
    api.getFolderShareChunk.mockImplementation(
      (_t, _f, _i, _p, _tk, signal: AbortSignal) => {
        signals.push(signal);
        return hangUntilAbort(signal);
      },
    );
    render(<FolderSharePage />);
    fireEvent.click(await screen.findByRole("button", { name: /Download all/i }));
    await waitFor(() => expect(signals.length).toBeGreaterThan(0));
    fireEvent.click(await screen.findByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(signals.every((s) => s.aborted)).toBe(true));
    expect(await screen.findByRole("button", { name: /Download all/i })).toBeEnabled();
  });
});

describe("send download page", () => {
  // An unknown link's info carries no file name; the page used to crash on it.
  it("shows the server's reason for a link that doesn't exist", async () => {
    api.getSendInfo.mockResolvedValue({ valid: false, reason: "transfer not found" });
    render(<SendDownloadPage />);
    expect(await screen.findByText("transfer not found")).toBeInTheDocument();
  });

  it("retries a 503 chunk and decompresses a chunk the server marks compressed", async () => {
    const plain = new Uint8Array([9, 9]);
    zstd.decompress.mockReturnValue(plain);
    api.getSendInfo.mockResolvedValue({
      valid: true,
      file_name: "a.bin",
      file_size: 2,
      expires_at: new Date(Date.now() + 3_600_000).toISOString(),
      burn_after_read: false,
    });
    api.getSendMeta.mockResolvedValue({ salt: "s", chunk_count: 1, sha256: await sha256Hex(plain) });
    api.getSendChunk
      .mockRejectedValueOnce(new ApiError("busy", 503))
      .mockResolvedValue({ data: new Uint8Array([1]).buffer, sha256: "", compressed: true });
    const created: Blob[] = [];
    URL.createObjectURL = vi.fn((b: Blob) => (created.push(b), "blob:x"));
    vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {});
    render(<SendDownloadPage />);
    fireEvent.click(await screen.findByRole("button", { name: /Download/ }));
    await waitFor(() => expect(created.length).toBe(1), { timeout: 5000 });
    expect(api.getSendChunk).toHaveBeenCalledTimes(2);
    expect(zstd.decompress).toHaveBeenCalled();
    expect(new Uint8Array(await created[0].arrayBuffer())).toEqual(plain);
  });
});
