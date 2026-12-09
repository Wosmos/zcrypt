import { afterEach, describe, expect, it, vi } from "vitest";
import { downloadGitlabChunk, GitlabDownloadError } from "@/lib/gitlab-download";

afterEach(() => vi.unstubAllGlobals());

describe("downloadGitlabChunk", () => {
  it("reads the raw file from the project on main with the token as a bearer header, sending no cookies", async () => {
    const fetchMock = vi.fn(async () => new Response(new Uint8Array([1, 2, 3])));
    vi.stubGlobal("fetch", fetchMock);

    const out = await downloadGitlabChunk("glpat-SECRET", "alice/vault-1", "ab/c0.bin");

    expect(out).toEqual(new Uint8Array([1, 2, 3]));
    const [url, init] = fetchMock.mock.calls[0] as unknown as [string, RequestInit];
    expect(url).toBe("https://gitlab.com/api/v4/projects/alice%2Fvault-1/repository/files/ab%2Fc0.bin/raw?ref=main");
    expect(init.headers).toEqual({ Authorization: "Bearer glpat-SECRET" });
    expect(init.credentials).toBe("omit");
  });

  it("throws with GitLab's status when it refuses the read", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => new Response("", { status: 404 })));

    await expect(downloadGitlabChunk("t", "a/b", "c")).rejects.toMatchObject({ status: 404 });
    await expect(downloadGitlabChunk("t", "a/b", "c")).rejects.toBeInstanceOf(GitlabDownloadError);
  });
});
