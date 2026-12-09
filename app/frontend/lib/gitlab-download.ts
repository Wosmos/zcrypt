import { GITLAB_API } from "@/lib/config";
import { fetchIdleBody } from "@/lib/transport";

/** GitLab refused or failed a direct chunk read. */
export class GitlabDownloadError extends Error {
  status: number;
  constructor(status: number) {
    super(`GitLab download failed: ${status}`);
    this.name = "GitlabDownloadError";
    this.status = status;
  }
}

/** Reads one stored chunk from the user's own GitLab project with their own token. */
export async function downloadGitlabChunk(
  token: string,
  repo: string,
  remotePath: string,
  signal?: AbortSignal,
): Promise<Uint8Array> {
  const url = `${GITLAB_API}/projects/${encodeURIComponent(repo)}/repository/files/${encodeURIComponent(remotePath)}/raw?ref=main`;
  const { body } = await fetchIdleBody(
    (s) =>
      fetch(url, {
        signal: s,
        headers: { Authorization: `Bearer ${token}` },
        credentials: "omit",
        referrerPolicy: "no-referrer",
        cache: "no-store",
      }),
    async (res) => {
      throw new GitlabDownloadError(res.status);
    },
    { signal },
  );
  return new Uint8Array(body);
}
