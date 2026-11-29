import type {
  FileMetadata,
  Folder,
  FolderRequest,
  PlatformStatus,
  RepoInfo,
  AppConfig,
  AdminUser,
  SystemStats,
  AdminHealthDetails,
  PlatformTokenInfo,
  QuotaInfo,
  PlanConfigs,
  AdminUserDetail,
  ShareLink,
  ShareInfo,
  SendInitRequest,
  SendInitResponse,
  SendInfo,
  SendMeta,
  PadCreateRequest,
  PadInfo,
  ClipboardItem,
  ClipboardPushRequest,
  SyncFolder,
  SyncFolderRequest,
  DecoyStatus,
  DecoyFile,
  DeadManSwitch,
  DeadManSwitchRequest,
  ExpiringVault,
  ExpiringVaultRequest,
  IntegritySnapshot,
  VaultSnapshot,
  SharedVault,
  SharedVaultDetail,
  SharedVaultMember,
  SpaceRole,
  OfflinePin,
  PublicResourceInfo,
} from "@/types";
import { useAuthStore } from "@/store/auth";
import { sealText, openFields, userNameKey, requireNameKey } from "@/lib/sealed";
import { authedFetch, shouldRefreshOn401, tryRefreshToken } from "@/lib/auth-fetch";
import {
  apiErrorFrom,
  throwResponseError,
  parseErrorJson,
  parseErrorBody,
  ApiError,
} from "@/lib/http-error";
import { reportConnectivityFailure } from "@/store/connectivity";
import { useHumanCheck } from "@/store/human-check";
import { API_BASE } from "@/lib/config";
import { fetchIdleBody, readJsonControl, withControlTimeout } from "@/lib/transport";
import { retryTransient } from "@/lib/retry";
import { xhrPut } from "@/lib/upload-session";
import { webTransferLimitFrom } from "@/lib/web-transfer-limit";
import type { PlatformCredentials } from "@/lib/platform-credentials";

/** Build the chunk-download return payload from a response (body + chunk headers). */
function chunkFromResponse(
  res: Response,
  data: ArrayBuffer,
): { data: ArrayBuffer; sha256: string; compressed: boolean } {
  return {
    data,
    sha256: res.headers.get("X-Chunk-SHA256") || "",
    compressed: res.headers.get("X-Chunk-Compressed") === "true",
  };
}

const HUMAN_CHECK_HEADER = "X-Turnstile-Token";

/** Runs the step-up check when the server asks for one; undefined when it can't run or is closed. */
async function humanCheckToken(res: Response): Promise<string | undefined> {
  const body = (await res
    .clone()
    .json()
    .catch(() => null)) as { code?: string } | null;
  if (body?.code !== "challenge_required") return undefined;
  return useHumanCheck.getState().ask();
}

async function request<T>(path: string, options?: RequestInit): Promise<T> {
  const res = await requestResponse(path, options);
  return readJsonControl<T>(res, options?.signal ?? undefined);
}

/** The authenticated JSON request core, exported for tests. */
export { request as apiRequest };

async function requestResponse(
  path: string,
  options?: RequestInit,
  retries = 2,
): Promise<Response> {
  const { accessToken } = useAuthStore.getState();

  const headers: Record<string, string> = {
    ...(options?.headers as Record<string, string>),
  };
  if (accessToken) {
    headers["Authorization"] = `Bearer ${accessToken}`;
  }

  const send = (h: Record<string, string>) =>
    withControlTimeout(
      (signal) => fetch(`${API_BASE}${path}`, { ...options, headers: h, signal }),
      options?.signal ?? undefined,
    );

  let res: Response;
  try {
    res = await send(headers);
  } catch (err) {
    reportConnectivityFailure();
    throw err;
  }

  // On 401, try refreshing the token and retry once
  if (res.status === 401 && shouldRefreshOn401(accessToken)) {
    const newToken = await tryRefreshToken();
    if (newToken) {
      headers["Authorization"] = `Bearer ${newToken}`;
      res = await send(headers);
    }
  }

  if (res.status === 428 && !headers[HUMAN_CHECK_HEADER]) {
    const token = await humanCheckToken(res);
    if (token) res = await send({ ...headers, [HUMAN_CHECK_HEADER]: token });
  }

  // Retry on 5xx server errors with backoff
  if (res.status >= 500 && retries > 0) {
    await new Promise((r) => setTimeout(r, 1000 * (3 - retries)));
    return requestResponse(path, options, retries - 1);
  }

  if (res.status >= 500) reportConnectivityFailure();
  if (!res.ok) await throwResponseError(res);

  return res;
}

export async function getUserAvatarBlob(userId: string): Promise<Blob> {
  const res = await requestResponse(`/api/users/${encodeURIComponent(userId)}/avatar`);
  return res.blob();
}

// ─── Per-device UI preferences (color theme + light/dark mode) ───

export interface DevicePreference {
  device_id: string;
  color_theme: string;
  mode: string;
  /** The custom palette as JSON, "" when none was saved. */
  custom_theme: string;
  /** True when this device follows the account-wide theme. */
  sync: boolean;
  updated_at: string;
  /** False when no row exists yet on the server (fields are then defaults). */
  saved: boolean;
}

export function getDevicePreference(deviceId: string): Promise<DevicePreference> {
  return request<DevicePreference>(`/api/preferences?device_id=${encodeURIComponent(deviceId)}`);
}

export function saveDevicePreference(pref: {
  device_id: string;
  color_theme: string;
  mode: string;
  custom_theme?: string;
  /** Follow the account-wide theme. Defaults to true on the server. */
  sync?: boolean;
  /** Turning sync on: adopt the account theme if there is one instead of overwriting it. */
  join?: boolean;
}): Promise<DevicePreference> {
  return request<DevicePreference>(`/api/preferences`, {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(pref),
  });
}

// ─── Per-user keypairs (zero-knowledge sharing foundation) ───

export interface PublicKeyRecord {
  user_id: string;
  public_key: string;
  fingerprint: string;
}

// The caller's own record is exactly the public record plus the private-key
// material, so it extends PublicKeyRecord rather than restating the shared
// fields.
export interface UserKeyRecord extends PublicKeyRecord {
  wrapped_private_key: string;
  kdf_salt: string;
  updated_at: string;
  /** Account master key (mk1) wrapped under the account KEK; "" until set. */
  wrapped_master_key?: string;
  /** Admin rollout switch: clients may write mk1 envelopes only while true. */
  master_key_writes?: boolean;
  recovery_kit_set?: boolean;
  recovery_kit_created_at?: string | null;
}

/** The caller's own key record (incl. the wrapped private key), or null if
 *  they haven't published a keypair yet. */
export function getMyKey(): Promise<UserKeyRecord | null> {
  return request<UserKeyRecord | null>("/api/keys/me");
}

export interface RecoveryKitRecord {
  blob: string;
  created_at: string;
}

/** The caller's stored recovery blob, or null when none exists. */
export async function getRecoveryKit(): Promise<RecoveryKitRecord | null> {
  try {
    return await request<RecoveryKitRecord>("/api/keys/recovery");
  } catch (err) {
    if (err instanceof ApiError && err.status === 404) return null;
    throw err;
  }
}

/** Store (or replace) the recovery blob; it is opaque to the server. */
export function putRecoveryKit(blob: string): Promise<{ created_at: string }> {
  return request(`/api/keys/recovery`, {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ blob }),
  });
}

export function deleteRecoveryKit(): Promise<{ removed: boolean }> {
  return request(`/api/keys/recovery`, { method: "DELETE" });
}

/** Publish (or rotate) the caller's keypair. Every field is produced
 *  client-side; wrapped_private_key is opaque ciphertext to the server. */
export function publishKey(body: {
  public_key: string;
  wrapped_private_key: string;
  kdf_salt: string;
  fingerprint: string;
}): Promise<{ success: boolean }> {
  return request(`/api/keys`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
}

/** Store the account master key. Set-once: the server answers 409 (ApiError)
 *  when one already exists. */
export function putMasterKey(wrappedMasterKey: string): Promise<{ stored: boolean }> {
  return request(`/api/keys/master`, {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ wrapped_master_key: wrappedMasterKey }),
  });
}

/** Replace one file's salt + wrapped_cek (same CEK, new wrapping). */
export function rekeyFile(
  fileId: string,
  body: { salt: string; wrapped_cek: string },
): Promise<{ success: boolean }> {
  return request(`/api/files/${fileId}/rekey`, {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
}

/** Another user's PUBLIC key (for wrapping a shared-space key to them). */
export function getUserPublicKey(userId: string): Promise<PublicKeyRecord> {
  return request<PublicKeyRecord>(`/api/keys/user/${encodeURIComponent(userId)}`);
}

// ─── File Meta & Chunk Download (client-side decryption) ───

export interface FileMetaResponse {
  id: string;
  original_name: string;
  original_size: number;
  compressed_size: number;
  encrypted_size: number;
  chunk_count: number;
  sha256: string;
  sha256_scheme?: string; // 'hmac_v1' = per-user keyed MAC; 'plain'/undefined = legacy SHA-256
  encrypted_name?: string; // zero-knowledge file name (base64); '' for legacy files
  salt: string; // base64
  wrapped_cek?: string; // base64 envelope-wrapped Content Encryption Key (empty for legacy files)
  status: string;
  created_at: string;
  download_ticket?: string; // public links only: present it on chunk fetches and confirm it on completion
}

export function getFileMeta(fileId: string): Promise<FileMetaResponse> {
  return request<FileMetaResponse>(`/api/files/${fileId}/meta`);
}

const META_BATCH = 200;

/** Metadata for many files in 200-id requests (two at a time). Unknown ids are
 *  omitted by the server. */
export async function getFileMetas(ids: string[]): Promise<FileMetaResponse[]> {
  const groups: string[][] = [];
  for (let i = 0; i < ids.length; i += META_BATCH) groups.push(ids.slice(i, i + META_BATCH));
  const out: FileMetaResponse[][] = new Array(groups.length);
  let next = 0;
  const lane = async () => {
    for (let g = next++; g < groups.length; g = next++) {
      const res = await request<{ files: FileMetaResponse[] }>("/api/files/meta", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ ids: groups[g] }),
      });
      out[g] = res.files ?? [];
    }
  };
  await Promise.all(Array.from({ length: Math.min(2, groups.length) }, lane));
  return out.flat();
}

/** Sealed previews (base64, docs/CRYPTO_FORMAT.md 2.4) for up to 200 of the
 *  user's files. Files without one are left out. */
export async function getFileThumbs(ids: string[]): Promise<Record<string, string>> {
  const res = await request<{ thumbs?: Record<string, string> }>("/api/files/thumbs", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ ids }),
  });
  return res.thumbs ?? {};
}

/** Store a file's sealed preview. */
export async function putFileThumb(fileId: string, sealed: Uint8Array): Promise<void> {
  await requestResponse(`/api/files/${fileId}/thumb`, {
    method: "PUT",
    headers: { "Content-Type": "application/octet-stream" },
    body: sealed as BufferSource,
  });
}

/** Where one stored chunk lives, for a download straight from the user's own storage. */
export interface ChunkLocator {
  index: number;
  platform: string;
  account: string;
  repo: string;
  /** Telegram: "msgId:fileId" per part, joined by commas. */
  remote_path: string;
  size: number;
  /** SHA-256 of the stored (encrypted) chunk bytes. */
  sha256: string;
  compressed: boolean;
}

/** GET /api/files/{id}/locators. Owner only; anyone else gets an ApiError. */
export function getFileLocators(
  fileId: string,
): Promise<{ file_id: string; chunks: ChunkLocator[] }> {
  return request(`/api/files/${fileId}/locators`, { cache: "no-store" });
}

/** Download a single encrypted chunk. Returns raw bytes + metadata headers.
 *  Fails only after the idle limit with no bytes moving, never for taking long;
 *  the caller's cancel/pause stays an AbortError. authedFetch refreshes a stale
 *  access token on a 401, so a download outliving the token keeps going. */
export async function getFileChunk(
  fileId: string,
  index: number,
  signal?: AbortSignal,
): Promise<{
  data: ArrayBuffer;
  sha256: string;
  compressed: boolean;
}> {
  const { res, body } = await fetchIdleBody(
    (s) => authedFetch(`${API_BASE}/api/files/${fileId}/chunks/${index}`, { signal: s }),
    throwChunkError,
    { signal },
  );
  return chunkFromResponse(res, body);
}

export interface ChunkLink {
  url: string;
  expires_at: string;
  size: number;
  sha256: string;
  compressed: boolean;
}

/** A short-lived GitHub / Hugging Face URL for one chunk, so the browser reads it
 *  from the platform instead of through the server. null when the chunk has no
 *  direct link (the server answers 409); the caller then uses getFileChunk. */
export async function getChunkLink(
  fileId: string,
  index: number,
  signal?: AbortSignal,
): Promise<ChunkLink | null> {
  return withControlTimeout(async (s) => {
    const res = await authedFetch(`${API_BASE}/api/files/${fileId}/chunks/${index}/link`, {
      signal: s,
      cache: "no-store",
    });
    if (res.status === 409) return null;
    if (!res.ok) throw apiErrorFrom(res, await res.text());
    return (await res.json()) as ChunkLink;
  }, signal);
}

/** Read a chunk from a platform link: no cookies, no referrer, idle-timed like the relay. */
export async function downloadLinkedChunk(url: string, signal?: AbortSignal): Promise<ArrayBuffer> {
  const { body } = await fetchIdleBody(
    (s) =>
      fetch(url, {
        signal: s,
        credentials: "omit",
        referrerPolicy: "no-referrer",
        cache: "no-store",
      }),
    async (res) => {
      throw apiErrorFrom(res, "");
    },
    { signal },
  );
  return body;
}

/** A refused chunk read, as the friendly allowance error when that is why. */
async function throwChunkError(res: Response): Promise<never> {
  const body = await res.text();
  throw webTransferLimitFrom(body, res.status) ?? apiErrorFrom(res, body);
}

/** With a limit, the newest `limit` files. Without one, the whole library,
 *  following the server's X-Next-Cursor pages until the last one. */
export async function listFiles(limit?: number): Promise<FileMetadata[]> {
  if (limit) return request<FileMetadata[]>(`/api/files?limit=${limit}`);
  const files: FileMetadata[] = [];
  let cursor: string | null = null;
  do {
    const qs: string = cursor ? `?cursor=${encodeURIComponent(cursor)}` : "";
    const res = await requestResponse(`/api/files${qs}`);
    files.push(...(await readJsonControl<FileMetadata[]>(res)));
    cursor = res.headers.get("X-Next-Cursor");
  } while (cursor);
  return files;
}

// --- Insights / analytics (server-aggregated: see app/backend/cmd/analytics.go) ---

interface AnalyticsLargestFile {
  id: string;
  original_name: string;
  encrypted_name: string;
  original_size: number;
  created_at: string;
}

export interface AnalyticsSummary {
  file_count: number;
  prev_file_count: number;
  original_bytes: number;
  prev_original_bytes: number;
  encrypted_bytes: number;
  prev_encrypted_bytes: number;
  compressed_bytes: number;
  chunk_count: number;
  median_size: number;
  avg_chunks_per_file: number;
  oldest_upload?: string;
  newest_upload?: string;
  largest_file?: AnalyticsLargestFile;
}

export interface AnalyticsTimeseriesPoint {
  bucket: string;
  uploads: number;
  bytes: number;
}

export interface AnalyticsTimeseriesResponse {
  bucket: "hour" | "day" | "month";
  points: AnalyticsTimeseriesPoint[];
}

export interface AnalyticsGrowthPoint {
  bucket: string;
  cumulative_bytes: number;
}

/** Lean per-file shape for the client-side file-type/extension breakdown: the
 *  server can't GROUP BY extension itself since newer uploads' names are
 *  zero-knowledge encrypted. Bounded to a date range unless allTime. */
export interface AnalyticsFileTypeItem {
  id: string;
  original_name: string;
  encrypted_name: string;
  original_size: number;
  encrypted_size: number;
  created_at: string;
}

export interface AnalyticsRangeParams {
  start?: string;
  end?: string;
  allTime?: boolean;
}

function rangeQuery({ start, end, allTime }: AnalyticsRangeParams): string {
  const params = new URLSearchParams();
  if (allTime) {
    params.set("range", "all");
  } else {
    if (start) params.set("start", start);
    if (end) params.set("end", end);
  }
  return params.toString();
}

export function getAnalyticsSummary(range: AnalyticsRangeParams): Promise<AnalyticsSummary> {
  return request<AnalyticsSummary>(`/api/analytics/summary?${rangeQuery(range)}`);
}

export function getAnalyticsTimeseries(
  start: string,
  end: string,
  bucket: "hour" | "day" | "month",
): Promise<AnalyticsTimeseriesResponse> {
  const params = new URLSearchParams({ start, end, bucket });
  return request<AnalyticsTimeseriesResponse>(`/api/analytics/timeseries?${params.toString()}`);
}

export function getAnalyticsStorageGrowth(): Promise<AnalyticsGrowthPoint[]> {
  return request<AnalyticsGrowthPoint[]>(`/api/analytics/storage-growth`);
}

export function getAnalyticsFileTypes(
  range: AnalyticsRangeParams,
): Promise<AnalyticsFileTypeItem[]> {
  return request<AnalyticsFileTypeItem[]>(`/api/analytics/file-types?${rangeQuery(range)}`);
}

/** An upload that was started but never finished, the data behind the
 *  "unfinished uploads" UI. `platform` is the storage the user picked, so the
 *  section can show it even after they've forgotten. Auto-removed after 24h. */
export interface IncompleteUpload {
  session_id: string;
  file_id: string;
  filename: string; // '' for sealed sessions: the name is in encrypted_name
  encrypted_name?: string;
  original_size: number;
  platform: string;
  account: string;
  chunk_count: number;
  uploaded_chunks: number;
  created_at: string;
  expires_at: string;
}

export function getIncompleteUploads(): Promise<{ uploads: IncompleteUpload[] }> {
  return request<{ uploads: IncompleteUpload[] }>("/api/upload/incomplete");
}

export function deleteFile(id: string): Promise<{ success: boolean }> {
  return request<{ success: boolean }>(`/api/files/${id}`, { method: "DELETE" });
}

export function bulkDeleteFiles(ids: string[]): Promise<{ deleted: number; failed: number }> {
  return request<{ deleted: number; failed: number }>("/api/files/bulk-delete", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ ids }),
  });
}

// ─── Folders + Trash (authenticated) ───
// Folder/file names are encrypted client-side (see lib/name-crypto.ts); the
// server only ever sees opaque ciphertext in `encrypted_name`.

const JSON_HEADERS = { "Content-Type": "application/json" } as const;

export function listFolders(parentId?: string | null): Promise<Folder[]> {
  const params = parentId ? `?parent_id=${encodeURIComponent(parentId)}` : "";
  return request<Folder[]>(`/api/folders${params}`);
}

/** Every live folder whose name automatic backup sealed to the account public
 *  key and that no unlocked device has adopted yet (any depth). */
export function listPk1Folders(): Promise<Folder[]> {
  return request<Folder[]>("/api/folders?sealed=pk1");
}

/** A folder plus all of its live descendants (any depth) in one request. */
export function listFolderSubtree(rootId: string): Promise<Folder[]> {
  return request<Folder[]>(`/api/folders/tree?root=${encodeURIComponent(rootId)}`);
}

export function createFolder(data: FolderRequest): Promise<Folder> {
  return request<Folder>("/api/folders", {
    method: "POST",
    headers: JSON_HEADERS,
    body: JSON.stringify(data),
  });
}

export function renameFolder(id: string, encryptedName: string): Promise<{ success: boolean }> {
  return request<{ success: boolean }>(`/api/folders/${id}`, {
    method: "PATCH",
    headers: JSON_HEADERS,
    body: JSON.stringify({ encrypted_name: encryptedName }),
  });
}

/** Finish a legacy file's move to a zero-knowledge name: the server stores the
 *  sealed name and blanks every plaintext copy it held. */
export function setFileName(id: string, encryptedName: string): Promise<{ success: boolean }> {
  return request<{ success: boolean }>(`/api/files/${id}/name`, {
    method: "PATCH",
    headers: JSON_HEADERS,
    body: JSON.stringify({ encrypted_name: encryptedName }),
  });
}

export function moveFolder(id: string, parentId: string | null): Promise<{ success: boolean }> {
  return request<{ success: boolean }>(`/api/folders/${id}/move`, {
    method: "PATCH",
    headers: JSON_HEADERS,
    body: JSON.stringify({ parent_id: parentId }),
  });
}

/** Set/clear a folder's custom card style (icon + color). `encryptedStyle` is
 *  the opaque base64 blob from `encryptStyle`, or null to clear it. */
export function updateFolderStyle(
  id: string,
  encryptedStyle: string | null,
): Promise<{ success: boolean }> {
  return request<{ success: boolean }>(`/api/folders/${id}/style`, {
    method: "PATCH",
    headers: JSON_HEADERS,
    body: JSON.stringify({ encrypted_style: encryptedStyle }),
  });
}

export function deleteFolder(id: string): Promise<{ success: boolean }> {
  return request<{ success: boolean }>(`/api/folders/${id}`, { method: "DELETE" });
}

/** A file's re-wrapped envelope (base64 salt + wrapped_cek) for a protection-boundary change. */
export interface FileRekey {
  file_id: string;
  salt: string;
  wrapped_cek: string;
}

/** Move a file. `rekey`, when given, is the file's envelope for the destination
 *  zone: the server applies it in the same update as the move, so a failure can
 *  never leave the file keyed for one folder while sitting in another. */
export function moveFile(
  id: string,
  folderId: string | null,
  rekey?: Omit<FileRekey, "file_id">,
): Promise<{ success: boolean }> {
  return request<{ success: boolean }>(`/api/files/${id}/move`, {
    method: "PATCH",
    headers: JSON_HEADERS,
    body: JSON.stringify({ folder_id: folderId, ...rekey }),
  });
}

/** Give a degraded file's not-yet-durable chunks a fresh retry budget. */
export function retryFileSync(id: string): Promise<{ requeued: number }> {
  return request<{ requeued: number }>(`/api/files/${id}/retry-sync`, { method: "POST" });
}

export interface VerifyFilesReport {
  checked_files: number;
  damaged_files: string[];
  recovered_files: string[];
  unverified_repos: number;
}

/** Check every stored chunk against the platforms; marks lost files damaged. */
export function verifyFiles(): Promise<VerifyFilesReport> {
  return request<VerifyFilesReport>("/api/files/verify", { method: "POST" });
}

/** Set/clear a file's custom card style (icon + color). `encryptedStyle` is
 *  the opaque base64 blob from `encryptStyle`, or null to clear it. */
export function updateFileStyle(
  id: string,
  encryptedStyle: string | null,
): Promise<{ success: boolean }> {
  return request<{ success: boolean }>(`/api/files/${id}/style`, {
    method: "PATCH",
    headers: JSON_HEADERS,
    body: JSON.stringify({ encrypted_style: encryptedStyle }),
  });
}

// ─── Per-Folder Password Protection (zero-knowledge) ───
// The folder password never leaves the device. The client derives a salt +
// verifier (see lib/folder-crypto.ts) and sends only those opaque base64 blobs;
// the server stores them but can never recover the password.

/** Set/replace a folder's password protection. `pw_salt` + `pw_verifier` are base64.
 *  `rekeys` are the folder's files re-wrapped under the new password; the server
 *  applies them and the protection record in one transaction. */
export function setFolderPassword(
  id: string,
  pw_salt: string,
  pw_verifier: string,
  rekeys: FileRekey[] = [],
): Promise<{ success: boolean }> {
  return request<{ success: boolean }>(`/api/folders/${id}/password`, {
    method: "POST",
    headers: JSON_HEADERS,
    body: JSON.stringify({ pw_salt, pw_verifier, rekeys }),
  });
}

/** Remove a folder's password protection. `rekeys` are the folder's files
 *  re-wrapped back under the vault passphrase, applied in the same transaction. */
export function removeFolderPassword(
  id: string,
  rekeys: FileRekey[] = [],
): Promise<{ success: boolean }> {
  return request<{ success: boolean }>(`/api/folders/${id}/password`, {
    method: "DELETE",
    headers: JSON_HEADERS,
    body: JSON.stringify({ rekeys }),
  });
}

export function listTrash(): Promise<FileMetadata[]> {
  return request<FileMetadata[]>("/api/files/trash");
}

export function restoreFile(id: string): Promise<{ success: boolean }> {
  return request<{ success: boolean }>(`/api/files/${id}/restore`, { method: "POST" });
}

/** Permanently delete a file + remove its chunks from storage (irreversible). */
export function purgeFile(id: string): Promise<{ success: boolean }> {
  return request<{ success: boolean }>(`/api/files/${id}/purge`, { method: "DELETE" });
}

/** Permanently delete many files in ONE request (irreversible). Replaces firing
 *  a purgeFile per id in parallel, which flooded the rate limiter on big selects. */
export function bulkPurgeFiles(ids: string[]): Promise<{ deleted: number; failed: number }> {
  return request<{ deleted: number; failed: number }>("/api/files/bulk-purge", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ ids }),
  });
}

/** Restore many files from Trash in ONE request (replaces the per-file fan-out). */
export function bulkRestoreFiles(ids: string[]): Promise<{ restored: number; failed: number }> {
  return request<{ restored: number; failed: number }>("/api/files/bulk-restore", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ ids }),
  });
}

export function getPlatformStatus(): Promise<PlatformStatus[]> {
  return request<PlatformStatus[]>("/api/platforms/status");
}

export function connectPlatform(
  platform: string,
  token: string,
): Promise<{ success: boolean; username?: string }> {
  return request<{ success: boolean; username?: string }>("/api/platforms/connect", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ platform, token }),
  });
}

export interface TelegramDetectedChat {
  id: string;
  title: string;
  type: "channel" | "group" | "supergroup";
}

export interface TelegramProbeResult {
  bot_username: string;
  chats: TelegramDetectedChat[];
  /** Present when the token is valid but auto-detection couldn't run (e.g. the
   *  bot has a webhook set): the UI should suggest the manual fallback. */
  detect_error?: string;
}

/** Validate a Telegram bot token and detect channels/groups it was added to.
 *  Stores nothing: the guided connect flow polls this after the user adds the
 *  bot to a chat via a deep link, so the chat ID is auto-filled. */
export function telegramProbe(botToken: string): Promise<TelegramProbeResult> {
  return request<TelegramProbeResult>("/api/platforms/telegram/probe", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ bot_token: botToken }),
  });
}

export function disconnectPlatform(
  platform: string,
  username: string,
): Promise<{ success: boolean }> {
  return request<{ success: boolean }>("/api/platforms/disconnect", {
    method: "DELETE",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ platform, username }),
  });
}

export function toggleTokenScope(
  tokenId: string,
  isGlobal: boolean,
): Promise<{ success: boolean }> {
  return request<{ success: boolean }>(`/api/platforms/tokens/${tokenId}/scope`, {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ is_global: isGlobal }),
  });
}

export function listRepos(): Promise<RepoInfo[]> {
  return request<RepoInfo[]>("/api/repos");
}

/** The caller's own connected token for a platform. Rejects with a 404 ApiError when there is none. */
export function getPlatformCredentials(platform: string): Promise<PlatformCredentials> {
  return request<PlatformCredentials>(
    `/api/platforms/credentials?platform=${encodeURIComponent(platform)}`,
    { cache: "no-store" },
  );
}

/** Record a repo the client created on the user's own platform. */
export function registerRepo(repo: RepoInfo): Promise<{ repo_id: string; stored: boolean }> {
  return request<{ repo_id: string; stored: boolean }>("/api/repos/register", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(repo),
  });
}

/** Retire a full client-owned repo so the next upload rotates to a fresh one. */
export function deactivateRepo(id: string): Promise<{ repo_id: string; deactivated: boolean }> {
  return request<{ repo_id: string; deactivated: boolean }>(
    `/api/repos/${encodeURIComponent(id)}/deactivate`,
    { method: "POST" },
  );
}

export function getConfig(): Promise<AppConfig> {
  return request<AppConfig>("/api/config");
}

export function updateConfig(updates: Record<string, unknown>): Promise<{ success: boolean }> {
  return request<{ success: boolean }>("/api/config", {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(updates),
  });
}

export interface FileChange {
  file_id: string;
  rev: number;
  deleted: boolean;
  folder_id?: string;
}

export const CHANGES_PAGE_LIMIT = 1000;

export function getChanges(since: number): Promise<{ changes: FileChange[]; cursor: number }> {
  return request(`/api/changes?since=${since}`);
}

/** Opens /api/events with a single-use ticket, so the access token never
 *  rides in a URL (EventSource cannot send an Authorization header). */
export async function createEventSource(): Promise<EventSource> {
  const { ticket } = await request<{ ticket: string }>("/api/sse/ticket", { method: "POST" });
  return new EventSource(`${API_BASE}/api/events?ticket=${encodeURIComponent(ticket)}`);
}

// ─── Admin API ───

/** Shared admin list parameters. Empty values are left out of the query. */
export type AdminListParams = Record<string, string | number | undefined>;

/** One page of an admin list: `items` is keyed by the endpoint (users, events, ...). */
export type AdminPage<K extends string, T> = { [key in K]: T[] } & {
  total: number;
  limit: number;
  offset: number;
};

/** Query string for an admin list, with a leading "?" when not empty. */
export function adminListQuery(params: AdminListParams): string {
  const qs = new URLSearchParams();
  for (const [key, value] of Object.entries(params)) {
    if (value !== undefined && value !== "") qs.set(key, String(value));
  }
  const out = qs.toString();
  return out ? `?${out}` : "";
}

export function adminListUsers(
  params: AdminListParams = {},
): Promise<AdminPage<"users", AdminUser>> {
  return request(`/api/admin/users${adminListQuery(params)}`);
}

export interface CountryCount {
  /** ISO code; empty for users whose country is not known. */
  country: string;
  count: number;
}

export function adminListUserCountries(): Promise<{ countries: CountryCount[] }> {
  return request("/api/admin/users/countries");
}

export type JourneyFamily =
  | "auth"
  | "security"
  | "files"
  | "sharing"
  | "storage"
  | "admin"
  | "account";

export interface JourneyEvent {
  id: string;
  kind: string;
  family: JourneyFamily;
  created_at: string;
  ip_prefix: string;
  user_agent: string;
  device: string;
  metadata: Record<string, unknown>;
  /** The admin who acted, for admin actions on this user. */
  actor?: string;
  /** Daily upload rollups: files and bytes that day. */
  count?: number;
  bytes?: number;
}

export type AdminJourneyPage = AdminPage<"events", JourneyEvent> & {
  families: Record<JourneyFamily, number>;
};

export function adminGetUserJourney(
  userId: string,
  params: AdminListParams = {},
): Promise<AdminJourneyPage> {
  return request(`/api/admin/users/${userId}/journey${adminListQuery(params)}`);
}

export interface AdminSession {
  id: string;
  ip_prefix: string;
  user_agent: string;
  device: string;
  country: string;
  region: string;
  city: string;
  started_at: string;
  last_active: string;
  expires_at: string;
}

export interface RiskFlag {
  code:
    | "no_2fa"
    | "unverified_email"
    | "failed_sign_ins"
    | "many_countries"
    | "deletion_pending"
    | "dormant";
  severity: "high" | "medium" | "low";
  value?: number;
}

export interface LabelCount {
  label: string;
  count: number;
  bytes: number;
}

export interface AdminUserReport {
  user: AdminUser;
  used_bytes: number;
  quota_bytes: number;
  account_age_days: number;
  stats: {
    days_active: number;
    last_active_at: string | null;
    activity: { date: string; count: number }[];
    files_by_type: LabelCount[];
    platforms: LabelCount[];
    shares: number;
    spaces: number;
    failed_sign_ins_7d: number;
    countries_7d: string[];
    sign_ins_7d: number;
  };
  storage_growth: { bucket: string; cumulative_bytes: number }[];
  sessions: AdminSession[];
  risk_flags: RiskFlag[];
  generated_at: string;
}

export function adminGetUserReport(userId: string): Promise<AdminUserReport> {
  return request(`/api/admin/users/${userId}/report`);
}

export function adminRevokeUserSession(
  userId: string,
  sessionId: string,
): Promise<{ success: boolean }> {
  return request(`/api/admin/users/${userId}/sessions/${sessionId}`, { method: "DELETE" });
}

export interface AdminOverview {
  total_users: number;
  active_7d: number;
  active_30d: number;
  signups_this_week: number;
  signups_last_week: number;
  total_files: number;
  total_size: number;
  open_bug_reports: number;
  stale_bug_reports: number;
  pending_reviews: number;
  emails_sending: number;
  emails_queued: number;
  emails_failed_30d: number;
  pending_deletions: number;
  series: { date: string; signups: number; active: number }[];
  countries: CountryCount[];
  recent: {
    id: string;
    event_type: string;
    user_id: string | null;
    username: string;
    country: string;
    created_at: string;
  }[];
  stale_reports: { id: string; description: string; created_at: string }[];
}

export function adminGetOverview(days = 30): Promise<AdminOverview> {
  return request(`/api/admin/overview?days=${days}`);
}

export function adminGetStats(): Promise<SystemStats> {
  return request<SystemStats>("/api/admin/stats");
}

export function adminGetHealthDetails(): Promise<AdminHealthDetails> {
  return request<AdminHealthDetails>("/api/admin/health/details");
}

export async function adminRunReconcile(
  userId?: string,
): Promise<{ total_orphans: number; total_missing: number; note: string }> {
  const params = userId ? `?user_id=${userId}` : "";
  return request(`/api/admin/reconcile${params}`);
}

// ─── App installer downloads ─────────────────────────────────
// Downloads of the zcrypt app itself, recorded by the /dl/<target> redirect.
// Not to be confused with a user downloading a file from their vault.

export interface DownloadCount {
  key: string;
  count: number;
}

interface DownloadDay {
  date: string;
  count: number;
}

interface DownloadStats {
  /** Downloads by people: bots, scanners and repeat clicks are left out. */
  total: number;
  /** Recorded hits left out of every count here as bots, scanners or repeats. */
  filtered: number;
  last_30_days: number;
  platforms: DownloadCount[];
  targets: DownloadCount[];
  versions: DownloadCount[];
  countries: DownloadCount[];
  referrers: DownloadCount[];
  daily: DownloadDay[];
  /** How many downloads came from a visitor who happened to be signed in. */
  signed_in: number;
}

interface GithubAssetCount {
  name: string;
  tag: string;
  count: number;
  is_apk: boolean;
}

interface ReleaseAsset {
  target: string;
  platform: string;
  name: string;
  present: boolean;
  /** The version-less alias published, so the GitHub URL is stable on its own. */
  stable: boolean;
}

/** Read-only release state. Cutting a release stays a terminal `git tag`. */
export interface ReleaseInfo {
  tag: string;
  android_tag: string;
  /** False when latest.json is absent: the cause of "couldn't check for updates". */
  updater_manifest: boolean;
  assets: ReleaseAsset[];
  missing: number;
}

export interface AdminDownloadsResponse {
  stats: DownloadStats;
  /** GitHub's own per-asset counts: covers people who never hit our redirect. */
  github: GithubAssetCount[];
  /** Null when the GitHub API was unreachable. */
  release: ReleaseInfo | null;
}

/**
 * Stamp that the user has seen onboarding, so it is never shown again.
 *
 * Called from BOTH exits of the flow, finishing and skipping, because the
 * screen's job is to explain the product once rather than to force a storage
 * connection. Users who carry on with shared storage get the dashboard banner
 * instead. Fire and forget: a failure here must never trap someone on the
 * onboarding screen.
 */
export function markOnboarded(): Promise<{ success: boolean }> {
  return request<{ success: boolean }>("/api/onboarding/complete", { method: "POST" });
}

export function adminGetDownloads(days = 30): Promise<AdminDownloadsResponse> {
  return request<AdminDownloadsResponse>(`/api/admin/downloads?days=${days}`);
}

/** Public all-time installer total. No auth, counts only. */
export async function getDownloadTotal(): Promise<number> {
  const res = await fetch(`${API_BASE}/api/downloads/stats`);
  if (!res.ok) throw new Error("failed to load download total");
  const body = (await res.json()) as { total: number };
  return body.total;
}

/** The acting admin's own password, plus a fresh 2FA code when they have 2FA. */
export interface AdminReauth {
  password: string;
  code: string;
}

/** Whether the affected user is emailed about an admin change, and the admin's optional note. */
export interface AdminNotify {
  notify: boolean;
  note: string;
}

export function adminSetUserRole(
  userId: string,
  role: string,
  reauth: AdminReauth,
  notify?: AdminNotify,
): Promise<{ success: boolean }> {
  return request<{ success: boolean }>(`/api/admin/users/${userId}/role`, {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ role, ...reauth, ...notify }),
  });
}

export function adminDeleteUser(
  userId: string,
  reauth: AdminReauth,
  notify?: AdminNotify,
): Promise<{ success: boolean }> {
  return request<{ success: boolean }>(`/api/admin/users/${userId}`, {
    method: "DELETE",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ ...reauth, ...notify }),
  });
}

export function adminListTokens(
  params: AdminListParams = {},
): Promise<AdminPage<"tokens", PlatformTokenInfo> & { others_count: number }> {
  return request(`/api/admin/tokens${adminListQuery(params)}`);
}

export function adminCreateToken(
  data: {
    user_id?: string;
    platform: string;
    token: string;
    is_global: boolean;
  },
  reauth: AdminReauth,
): Promise<{ success: boolean; username: string }> {
  return request<{ success: boolean; username: string }>("/api/admin/tokens", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ ...data, ...reauth }),
  });
}

export function adminDeleteToken(
  tokenId: string,
  reauth: AdminReauth,
): Promise<{ success: boolean }> {
  return request<{ success: boolean }>(`/api/admin/tokens/${tokenId}`, {
    method: "DELETE",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(reauth),
  });
}

export function adminToggleTokenScope(
  tokenId: string,
  isGlobal: boolean,
  reauth: AdminReauth,
): Promise<{ success: boolean }> {
  return request<{ success: boolean }>(`/api/admin/tokens/${tokenId}/scope`, {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ is_global: isGlobal, ...reauth }),
  });
}

// ─── Send Storage Admin API ───

export interface AdminSendStorageOption {
  key: string;
  platform: string;
  account: string;
}

export interface AdminSendStorageUsage {
  transfers: number;
  chunks: number;
  bytes: number;
  oldest_expires_at: string | null;
  by_location: Array<{
    platform: string;
    account: string;
    repo: string;
    transfers: number;
    chunks: number;
    bytes: number;
  }>;
}

export interface AdminSendStorageLimits {
  max_file_bytes: number;
  anon_daily_bytes: number;
  user_daily_bytes: number;
}

export interface AdminSendStorageResponse {
  platform_setting: string;
  options: AdminSendStorageOption[];
  active: {
    platform: string;
    account: string;
    repo: string;
  };
  usage: AdminSendStorageUsage;
  limits: AdminSendStorageLimits;
}

export function adminGetSendStorage(): Promise<AdminSendStorageResponse> {
  return request<AdminSendStorageResponse>("/api/admin/send/storage");
}

export function adminSetSendPlatform(platform: string): Promise<{ success: boolean }> {
  return request<{ success: boolean }>("/api/admin/send/platform", {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ platform }),
  });
}

// ─── Quota API ───

export function getQuota(): Promise<QuotaInfo> {
  return request<QuotaInfo>("/api/quota");
}

export function adminGetDefaultQuota(): Promise<{ default_quota_bytes: number }> {
  return request<{ default_quota_bytes: number }>("/api/admin/quota");
}

export function adminSetDefaultQuota(bytes: number): Promise<{ success: boolean }> {
  return request<{ success: boolean }>("/api/admin/quota", {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ default_quota_bytes: bytes }),
  });
}

export function adminSetUserPlan(
  userId: string,
  plan: string,
  notify?: AdminNotify,
): Promise<{ success: boolean }> {
  return request<{ success: boolean }>(`/api/admin/users/${userId}/plan`, {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ plan, ...notify }),
  });
}

export function adminSetUserQuota(
  userId: string,
  quotaBytes: number | null,
  notify?: AdminNotify,
): Promise<{ success: boolean }> {
  return request<{ success: boolean }>(`/api/admin/users/${userId}/quota`, {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ quota_bytes: quotaBytes, ...notify }),
  });
}

export type AdminBulkAction = "set_plan" | "set_quota" | "set_role" | "delete";

export interface AdminBulkResult {
  id: string;
  ok: boolean;
  error?: string;
}

/** One action across many users. Role changes and deletes also need the admin's re-auth. */
export function adminBulkUsers(
  ids: string[],
  action: AdminBulkAction,
  value: string | number | null,
  notify: AdminNotify,
  reauth?: AdminReauth,
): Promise<{ results: AdminBulkResult[] }> {
  return request<{ results: AdminBulkResult[] }>("/api/admin/users/bulk", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ ids, action, value, ...notify, ...reauth }),
  });
}

// ─── Admin announcements ───

export interface AdminEmailDraft {
  subject: string;
  body: string;
  /** "all", "plan:<id>" or "ids" (with `ids`). */
  audience: string;
  ids?: string[];
}

export interface AdminEmailCampaign {
  id: string;
  subject: string;
  body: string;
  audience: string;
  recipient_count: number;
  sent_count: number;
  failed_count: number;
  created_at: string;
  finished_at?: string | null;
}

function postEmail<T>(payload: object): Promise<T> {
  return request<T>("/api/admin/emails", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(payload),
  });
}

export function adminCountEmailRecipients(
  draft: AdminEmailDraft,
): Promise<{ recipient_count: number }> {
  return postEmail({ ...draft, dry_run: true });
}

export function adminSendTestEmail(draft: AdminEmailDraft): Promise<{ sent: number; to: string }> {
  return postEmail({ ...draft, test: true });
}

export function adminSendEmail(
  draft: AdminEmailDraft,
): Promise<{ id: string; recipient_count: number }> {
  return postEmail(draft);
}

export function adminListEmails(
  params: AdminListParams = {},
): Promise<AdminPage<"campaigns", AdminEmailCampaign>> {
  return request(`/api/admin/emails${adminListQuery(params)}`);
}

export function adminGetEmail(id: string): Promise<AdminEmailCampaign> {
  return request<AdminEmailCampaign>(`/api/admin/emails/${id}`);
}

// ─── Announcement email preference (the signed-in user's own) ───

export function getEmailPrefs(): Promise<{ email_opt_out: boolean }> {
  return request<{ email_opt_out: boolean }>("/api/email/preferences");
}

export function setEmailPrefs(optOut: boolean): Promise<{ email_opt_out: boolean }> {
  return request<{ email_opt_out: boolean }>("/api/email/preferences", {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ email_opt_out: optOut }),
  });
}

// ─── Bug reports ───

export type BugReportStatus = "open" | "triaged" | "fixed" | "wontfix";

export type FeedbackKind = "bug" | "idea" | "left" | "other";

export interface BugReportInput {
  description: string;
  screenshot?: string;
  kind?: FeedbackKind;
  contact_email?: string;
  website?: string;
  elapsed_ms?: number;
  app_version: string;
  platform: string;
  route: string;
  user_agent: string;
}

/** Works signed in (the token is attached by `request`) and signed out. */
export function submitBugReport(data: BugReportInput): Promise<{ success: boolean; id: string }> {
  return request<{ success: boolean; id: string }>("/api/feedback/bug", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(data),
  });
}

export interface AdminBugReport {
  id: string;
  user_id: string | null;
  email: string;
  username: string;
  description: string;
  has_screenshot: boolean;
  app_version: string;
  platform: string;
  route: string;
  user_agent: string;
  status: BugReportStatus;
  kind: FeedbackKind;
  contact_email: string;
  admin_reply: string;
  replied_at: string | null;
  created_at: string;
}

export function adminListBugReports(
  status: BugReportStatus | "",
  params: AdminListParams = {},
): Promise<AdminPage<"reports", AdminBugReport>> {
  return request(`/api/admin/bug-reports${adminListQuery({ ...params, status })}`);
}

export function adminUpdateBugReport(
  id: string,
  status: BugReportStatus,
): Promise<{ id: string; status: BugReportStatus }> {
  return request<{ id: string; status: BugReportStatus }>(`/api/admin/bug-reports/${id}`, {
    method: "PATCH",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ status }),
  });
}

/** Stores the reply and tells the reporter: in the app, and by email when one is on file. */
export function adminReplyBugReport(
  id: string,
  reply: string,
): Promise<{ id: string; in_app: boolean; emailed: boolean }> {
  return request(`/api/admin/bug-reports/${id}/reply`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ reply }),
  });
}

/** A report of the signed-in user's that the team answered. */
export interface BugReply {
  id: string;
  kind: FeedbackKind;
  description: string;
  reply: string;
  status: BugReportStatus;
  seen: boolean;
  created_at: string;
  replied_at: string;
}

export async function listBugReplies(): Promise<BugReply[]> {
  const res = await request<{ replies: BugReply[] | null }>("/api/feedback/replies");
  return res.replies ?? [];
}

export function markBugRepliesSeen(): Promise<{ success: boolean }> {
  return request("/api/feedback/replies/seen", { method: "POST" });
}

export async function adminGetBugReportScreenshot(id: string): Promise<Blob> {
  const res = await authedFetch(`${API_BASE}/api/admin/bug-reports/${id}/screenshot`);
  if (!res.ok) await throwResponseError(res);
  return res.blob();
}

// ─── Reviews ───

export type ReviewStatus = "pending" | "approved" | "rejected";

export interface ReviewInput {
  rating: number;
  quote: string;
  display_name: string;
  public_ok: boolean;
}

export interface Review extends ReviewInput {
  id: string;
  status: ReviewStatus;
  created_at: string;
  updated_at: string;
}

export interface AdminReview extends Review {
  user_id: string;
  email: string;
  username: string;
}

export function submitReview(data: ReviewInput): Promise<Review> {
  return request<Review>("/api/reviews", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(data),
  });
}

export async function getMyReview(): Promise<Review | null> {
  const res = await request<{ review: Review | null }>("/api/reviews/me");
  return res.review;
}

export function adminListReviews(
  status: ReviewStatus | "",
  params: AdminListParams = {},
): Promise<AdminPage<"reviews", AdminReview>> {
  return request(`/api/admin/reviews${adminListQuery({ ...params, status })}`);
}

export function adminUpdateReview(
  id: string,
  status: ReviewStatus,
): Promise<{ id: string; status: ReviewStatus }> {
  return request<{ id: string; status: ReviewStatus }>(`/api/admin/reviews/${id}`, {
    method: "PATCH",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ status }),
  });
}

// ─── Admin Audit API ───

export type AdminAuditResponse = AdminPage<
  "events",
  {
    id: string;
    user_id?: string;
    /** The acting user's name, when they still exist. */
    username?: string;
    /** The name of the user an admin action targeted. */
    target_username?: string;
    event_type: string;
    ip: string;
    user_agent: string;
    metadata: Record<string, unknown>;
    created_at: string;
  }
>;

// ─── Feedback API ───

export function submitFeedback(data: {
  rating: number;
  message: string;
  context: string;
}): Promise<{ success: boolean }> {
  return request<{ success: boolean }>("/api/feedback", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(data),
  });
}

export function getFeedbackStatus(): Promise<{ submitted: boolean }> {
  return request<{ submitted: boolean }>("/api/feedback/status");
}

export type AdminFeedbackResponse = AdminPage<
  "feedback",
  {
    id: string;
    user_id: string;
    rating: number;
    message: string;
    context: string;
    created_at: string;
    email: string;
    username: string;
  }
> & { average_rating: number };

export function adminListFeedback(params: AdminListParams = {}): Promise<AdminFeedbackResponse> {
  return request(`/api/admin/feedback${adminListQuery(params)}`);
}

// ─── Admin Audit API ───

export function adminGetAuditLog(params: AdminListParams): Promise<AdminAuditResponse> {
  return request(`/api/admin/audit${adminListQuery(params)}`);
}

// ─── Plans API ───

/** Public, no auth required. Fetches plan configs for landing/pricing pages. */
/** A public control call: same as fetch, cut off after CONTROL_TIMEOUT_MS. */
function timedFetch(url: string, init: RequestInit = {}, signal?: AbortSignal): Promise<Response> {
  return withControlTimeout((s) => fetch(url, { ...init, signal: s }), signal);
}

export async function getPlans(): Promise<PlanConfigs> {
  const res = await timedFetch(`${API_BASE}/api/plans`);
  if (!res.ok) throw new Error("Failed to fetch plans");
  return res.json();
}

export function adminGetPlans(): Promise<PlanConfigs> {
  return request<PlanConfigs>("/api/admin/plans");
}

export function adminSetPlans(plans: PlanConfigs): Promise<{ success: boolean }> {
  return request<{ success: boolean }>("/api/admin/plans", {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(plans),
  });
}

// ─── Admin User Detail ───

export function adminGetUser(userId: string): Promise<AdminUserDetail> {
  return request<AdminUserDetail>(`/api/admin/users/${userId}`);
}

// ─── Shares API (authenticated) ───

export function createShare(data: {
  file_id: string;
  wrapped_cek?: string;
  /** File name sealed (enc1:) under the link key; opaque to the server. */
  name?: string;
  password?: string;
  expires_in_hours?: number;
  max_downloads?: number;
}): Promise<{ id: string; token: string }> {
  return request<{ id: string; token: string }>("/api/shares", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(data),
  });
}

export function listShares(fileId?: string): Promise<ShareLink[]> {
  const params = fileId ? `?file_id=${fileId}` : "";
  return request<ShareLink[]>(`/api/shares${params}`);
}

export function revokeShare(shareId: string): Promise<{ success: boolean }> {
  return request<{ success: boolean }>(`/api/shares/${shareId}`, { method: "DELETE" });
}

// ─── Public Share Access (no auth) ───

export async function getShareInfo(token: string): Promise<ShareInfo> {
  const res = await timedFetch(`${API_BASE}/api/share/${token}`);
  if (!res.ok) throw new Error("Share not found");
  return res.json();
}

export async function getShareFileMeta(
  token: string,
  password?: string,
  signal?: AbortSignal,
): Promise<FileMetaResponse> {
  const res = await linkFetch(
    `${API_BASE}/api/share/${token}/meta`,
    publicLinkHeaders(password),
    {},
    signal,
  );
  return res.json();
}

function publicLinkHeaders(password?: string, ticket?: string): Record<string, string> {
  const headers: Record<string, string> = {};
  if (password) headers["X-Share-Password"] = password;
  if (ticket) headers["X-Download-Ticket"] = ticket;
  return headers;
}

async function postLinkComplete(
  url: string,
  ticket: string,
  password?: string,
  signal?: AbortSignal,
): Promise<void> {
  await linkFetch(
    url,
    { ...publicLinkHeaders(password), "Content-Type": "application/json" },
    { method: "POST", body: JSON.stringify({ ticket }) },
    signal,
  );
}

/** Confirm a finished public-link download so it counts once against max_downloads. */
export function completeShareDownload(
  token: string,
  ticket: string,
  password?: string,
  signal?: AbortSignal,
) {
  return postLinkComplete(`${API_BASE}/api/share/${token}/complete`, ticket, password, signal);
}

export async function getShareChunk(
  token: string,
  index: number,
  password?: string,
  ticket?: string,
  signal?: AbortSignal,
): Promise<{
  data: ArrayBuffer;
  sha256: string;
  compressed: boolean;
}> {
  const headers = publicLinkHeaders(password, ticket);
  const { res, body } = await fetchIdleBody(
    (s) => fetch(`${API_BASE}/api/share/${token}/chunks/${index}`, { headers, signal: s }),
    throwResponseError,
    { signal },
  );
  return chunkFromResponse(res, body);
}

// ─── Folder Shares (public folder links) ───

export interface FolderShareFileEntry {
  file_id: string;
  wrapped_cek?: string;
  name?: string;
  size?: number;
  chunk_count?: number;
}

export interface FolderShareInfo extends PublicResourceInfo {
  has_password: boolean;
  name: string;
  files?: FolderShareFileEntry[];
}

export interface FolderShareLink {
  id: string;
  folder_id?: string;
  name: string;
  token: string;
  has_password: boolean;
  expires_at?: string;
  max_downloads: number;
  download_count: number;
  revoked: boolean;
  created_at: string;
  file_count: number;
}

/** Create a public folder link (authenticated). The folder-share key never
 *  leaves the browser: only the per-file wrapped CEKs are sent. */
export function createFolderShare(body: {
  folder_id?: string;
  name: string;
  files: { file_id: string; wrapped_cek: string; name?: string }[];
  password?: string;
  expires_in_hours?: number;
  max_downloads?: number;
}): Promise<{ id: string; token: string }> {
  return request(`/api/folder-shares`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
}

export function listFolderShares(folderId?: string): Promise<FolderShareLink[]> {
  const params = folderId ? `?folder_id=${folderId}` : "";
  return request<FolderShareLink[]>(`/api/folder-shares${params}`);
}

export function revokeFolderShare(id: string): Promise<{ success: boolean }> {
  return request<{ success: boolean }>(`/api/folder-shares/${id}`, { method: "DELETE" });
}

/**
 * Fetch a public link endpoint (no auth) under the shared transfer rule: a
 * control-call time limit per attempt, then the one retry helper (network
 * failure, 408, 429 with Retry-After, 5xx). Anything else, like a 403 or 404,
 * throws an ApiError at once so the caller can skip it.
 */
async function linkFetch(
  url: string,
  headers: Record<string, string>,
  init: RequestInit = {},
  signal?: AbortSignal,
): Promise<Response> {
  return retryTransient(
    async () => {
      const res = await withControlTimeout(
        (s) => fetch(url, { ...init, headers, signal: s }),
        signal,
      );
      if (!res.ok) await throwResponseError(res);
      return res;
    },
    { signal },
  );
}

// Public folder-link access (no auth, rate-limited). The optional password
// unlocks the file listing for a password-protected link.
export async function getFolderShareInfo(
  token: string,
  password?: string,
): Promise<FolderShareInfo> {
  const headers: Record<string, string> = {};
  if (password) headers["X-Share-Password"] = password;
  const res = await timedFetch(`${API_BASE}/api/folder-share/${token}`, { headers });
  if (!res.ok) throw new Error("Folder link not found");
  return res.json();
}

export async function getFolderShareFileMeta(
  token: string,
  fileId: string,
  password?: string,
  signal?: AbortSignal,
): Promise<FileMetaResponse> {
  const res = await linkFetch(
    `${API_BASE}/api/folder-share/${token}/files/${fileId}/meta`,
    publicLinkHeaders(password),
    {},
    signal,
  );
  return res.json();
}

/** Confirm one finished folder-link file download so it counts once. */
export function completeFolderShareDownload(
  token: string,
  fileId: string,
  ticket: string,
  password?: string,
  signal?: AbortSignal,
) {
  return postLinkComplete(
    `${API_BASE}/api/folder-share/${token}/files/${fileId}/complete`,
    ticket,
    password,
    signal,
  );
}

export async function getFolderShareChunk(
  token: string,
  fileId: string,
  index: number,
  password?: string,
  ticket?: string,
  signal?: AbortSignal,
): Promise<{ data: ArrayBuffer; sha256: string; compressed: boolean }> {
  const headers = publicLinkHeaders(password, ticket);
  const { res, body } = await fetchIdleBody(
    (s) =>
      fetch(`${API_BASE}/api/folder-share/${token}/files/${fileId}/chunks/${index}`, {
        headers,
        signal: s,
      }),
    throwResponseError,
    { signal },
  );
  return chunkFromResponse(res, body);
}

// ─── Anonymous Send API (no auth) ───

export class SendInitError extends ApiError {
  loginRequired?: boolean;
  constructor(message: string, status: number, code?: string, loginRequired?: boolean) {
    super(message, status, 0, "", code ?? "");
    this.name = "SendInitError";
    this.loginRequired = loginRequired;
  }
}

export async function sendInit(
  data: SendInitRequest,
  signal?: AbortSignal,
): Promise<SendInitResponse> {
  const res = await timedFetch(
    `${API_BASE}/api/send/init`,
    {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(data),
    },
    signal,
  );
  if (!res.ok) {
    const body = (await res.json().catch(() => ({}) as unknown)) as {
      error?: string;
      code?: string;
      login_required?: boolean;
    };
    const message =
      body.error ||
      (res.status === 503 ? "Send is temporarily unavailable." : "Failed to start send");
    const err = new SendInitError(message, res.status, body.code, body.login_required ?? false);
    throw err;
  }
  return res.json();
}

/** Upload one send chunk over XHR (per-chunk progress, 60s stall watchdog), retried
 *  by the shared helper. `signal` aborts the in-flight PUT and any backoff. */
export async function sendChunkUpload(
  sessionId: string,
  idx: number,
  chunk: Uint8Array,
  sha256: string,
  compressed: boolean,
  opts: { signal?: AbortSignal; onProgress?: (sentBytes: number) => void } = {},
): Promise<void> {
  const headers: Record<string, string> = { "X-Chunk-SHA256": sha256 };
  if (compressed) headers["X-Chunk-Compressed"] = "true";

  await retryTransient(
    async () => {
      const res = await xhrPut(
        `${API_BASE}/api/send/${sessionId}/chunk/${idx}`,
        headers,
        chunk,
        opts.onProgress,
        opts.signal,
      );
      if (res.status < 200 || res.status >= 300) {
        throw new ApiError(
          parseErrorBody(res.body) || "Failed to upload chunk",
          res.status,
          res.retryAfter,
        );
      }
    },
    { signal: opts.signal },
  );
}

/** Finish a send. Network failures and 5xx retry; the server answers a
 *  repeat of a finished send with the same token, so a lost reply is safe. */
export async function sendComplete(
  sessionId: string,
  signal?: AbortSignal,
): Promise<{ token: string }> {
  return retryTransient(
    async () => {
      const res = await withControlTimeout(
        (s) =>
          fetch(`${API_BASE}/api/send/${sessionId}/complete`, {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: "{}",
            signal: s,
          }),
        signal,
      );
      if (!res.ok) {
        throw new ApiError(await parseErrorJson(res, "Failed to complete send"), res.status);
      }
      return (await res.json()) as { token: string };
    },
    { signal },
  );
}

/** Abandon an unfinished send so the server drops its stored chunks. Best effort: the session expires anyway. */
export async function sendCancel(sessionId: string): Promise<void> {
  try {
    await withControlTimeout(
      (s) => fetch(`${API_BASE}/api/send/${sessionId}`, { method: "DELETE", signal: s }),
      undefined,
    );
  } catch {
    // The half-uploaded session expires on its own.
  }
}

export async function getSendInfo(token: string): Promise<SendInfo> {
  const res = await timedFetch(`${API_BASE}/api/send/${token}`);
  if (!res.ok) throw new Error("Transfer not found");
  return res.json();
}

export async function getSendMeta(token: string, signal?: AbortSignal): Promise<SendMeta> {
  const res = await linkFetch(`${API_BASE}/api/send/${token}/meta`, {}, {}, signal);
  return res.json();
}

export async function getSendChunk(
  token: string,
  idx: number,
  signal?: AbortSignal,
): Promise<{
  data: ArrayBuffer;
  sha256: string;
  compressed: boolean;
}> {
  const { res, body } = await fetchIdleBody(
    (s) => fetch(`${API_BASE}/api/send/${token}/chunks/${idx}`, { signal: s }),
    throwResponseError,
    { signal },
  );
  return chunkFromResponse(res, body);
}

// ─── Pad (anonymous encrypted text sharing) ─────────────────────────────────

export async function createPad(data: PadCreateRequest): Promise<{ token: string }> {
  const res = await timedFetch(`${API_BASE}/api/pad`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(data),
  });
  if (!res.ok) throw new Error(await parseErrorJson(res, "Failed to create pad"));
  return res.json();
}

export async function getPadInfo(token: string): Promise<PadInfo> {
  const res = await timedFetch(`${API_BASE}/api/pad/${token}`);
  if (!res.ok) throw new Error("Pad not found");
  return res.json();
}

export async function getPadContent(token: string): Promise<ArrayBuffer> {
  const res = await timedFetch(`${API_BASE}/api/pad/${token}/content`);
  if (!res.ok) throw new Error(await parseErrorJson(res, "Failed to get pad content"));
  return res.arrayBuffer();
}

// ─── Clipboard Sync (authenticated) ──────────────────────────────────────────

export function pushClipboard(
  data: ClipboardPushRequest,
): Promise<{ id: string; created_at: string }> {
  return request<{ id: string; created_at: string }>("/api/clipboard", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(data),
  });
}

export function listClipboard(): Promise<ClipboardItem[]> {
  return request<ClipboardItem[]>("/api/clipboard");
}

export async function getClipboardContent(
  id: string,
): Promise<{ data: ArrayBuffer; contentType: string }> {
  const res = await withControlTimeout((signal) =>
    authedFetch(`${API_BASE}/api/clipboard/${id}`, { signal }),
  );
  if (!res.ok) await throwResponseError(res);
  return {
    data: await res.arrayBuffer(),
    contentType: res.headers.get("X-Content-Type") || "text",
  };
}

export function deleteClipboardItem(id: string): Promise<{ success: boolean }> {
  return request<{ success: boolean }>(`/api/clipboard/${id}`, { method: "DELETE" });
}

// ─── Selective Folder Sync (authenticated) ───────────────────────────────────

// Sync-folder paths, labels and device names are sealed under the user's name
// key (lib/sealed): a local filesystem path is as identifying as a filename.
const SYNC_FOLDER_SEALED = ["folder_path", "label", "device_name"] as const;

export async function listSyncFolders(): Promise<SyncFolder[]> {
  const items = await request<SyncFolder[]>("/api/sync/folders");
  return openFields(items, [...SYNC_FOLDER_SEALED], await userNameKey());
}

export async function createSyncFolder(data: SyncFolderRequest): Promise<SyncFolder> {
  const key = await requireNameKey();
  const created = await request<SyncFolder>("/api/sync/folders", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({
      ...data,
      folder_path: await sealText(data.folder_path, key),
      label: data.label ? await sealText(data.label, key) : data.label,
      device_name: data.device_name ? await sealText(data.device_name, key) : data.device_name,
    }),
  });
  return (await openFields([created], [...SYNC_FOLDER_SEALED], key))[0];
}

export async function updateSyncFolder(
  id: string,
  data: { enabled?: boolean; label?: string },
): Promise<{ success: boolean }> {
  const body = data.label
    ? { ...data, label: await sealText(data.label, await requireNameKey()) }
    : data;
  return request<{ success: boolean }>(`/api/sync/folders/${id}`, {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
}

export function deleteSyncFolder(id: string): Promise<{ success: boolean }> {
  return request<{ success: boolean }>(`/api/sync/folders/${id}`, { method: "DELETE" });
}

// ─── Decoy Vault (Plausible Deniability) ─────────────────────────────────────

export function getDecoyStatus(): Promise<DecoyStatus> {
  return request<DecoyStatus>("/api/decoy");
}

export function setupDecoy(data: {
  decoy_password: string;
  enabled?: boolean;
  /** The account's current password, re-confirming the owner. */
  password: string;
  /** A fresh 2FA code when 2FA is on. */
  code?: string;
}): Promise<{ success: boolean }> {
  return request<{ success: boolean }>("/api/decoy/setup", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(data),
  });
}

export function deleteDecoy(): Promise<{ success: boolean }> {
  return request<{ success: boolean }>("/api/decoy", { method: "DELETE" });
}

// Decoy filenames are sealed under a key derived from the DECOY password (not the
// real passphrase): that is the only secret the decoy session has, and the
// database must not reveal which files are the fake ones. Pass `null` to read
// the raw (sealed) values and open them yourself.
export async function listDecoyFiles(key: CryptoKey | null): Promise<DecoyFile[]> {
  const items = await request<DecoyFile[]>("/api/decoy/files");
  return openFields(items, ["original_name"], key);
}

export async function addDecoyFile(
  data: { name: string; size: number },
  key: CryptoKey,
): Promise<DecoyFile> {
  const created = await request<DecoyFile>("/api/decoy/files", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ ...data, name: await sealText(data.name, key) }),
  });
  return { ...created, original_name: data.name };
}

/** Re-store an already-sealed decoy name (legacy plaintext → enc1:). */
export function renameDecoyFile(id: string, sealedName: string): Promise<{ success: boolean }> {
  return request<{ success: boolean }>(`/api/decoy/files/${id}`, {
    method: "PATCH",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ name: sealedName }),
  });
}

export function deleteDecoyFile(id: string): Promise<{ success: boolean }> {
  return request<{ success: boolean }>(`/api/decoy/files/${id}`, { method: "DELETE" });
}

// ─── Dead Man's Switch ──────────────────────────────────────────────────────

export function getDeadManSwitch(): Promise<DeadManSwitch | null> {
  return request<DeadManSwitch | null>("/api/deadman");
}

export function setupDeadManSwitch(data: DeadManSwitchRequest): Promise<DeadManSwitch> {
  return request<DeadManSwitch>("/api/deadman", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(data),
  });
}

export function checkinDeadManSwitch(): Promise<{ success: boolean }> {
  return request<{ success: boolean }>("/api/deadman/checkin", { method: "POST" });
}

export function deleteDeadManSwitch(): Promise<{ success: boolean }> {
  return request<{ success: boolean }>("/api/deadman", { method: "DELETE" });
}

// ─── Expiring Vaults ────────────────────────────────────────────────────────

export async function listExpiringVaults(): Promise<ExpiringVault[]> {
  const items = await request<ExpiringVault[]>("/api/vaults");
  return openFields(items, ["name", "description"], await userNameKey());
}

export async function createExpiringVault(data: ExpiringVaultRequest): Promise<ExpiringVault> {
  const key = await requireNameKey();
  const created = await request<ExpiringVault>("/api/vaults", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({
      ...data,
      name: await sealText(data.name, key),
      description: data.description ? await sealText(data.description, key) : data.description,
    }),
  });
  return (await openFields([created], ["name", "description"], key))[0];
}

export function getExpiringVault(id: string): Promise<ExpiringVault> {
  return request<ExpiringVault>(`/api/vaults/${id}`);
}

export function deleteExpiringVault(id: string): Promise<{ success: boolean }> {
  return request<{ success: boolean }>(`/api/vaults/${id}`, { method: "DELETE" });
}

// ─── File Integrity Monitor ─────────────────────────────────────────────────

export function listIntegritySnapshots(): Promise<IntegritySnapshot[]> {
  return request<IntegritySnapshot[]>("/api/integrity");
}

export function createIntegritySnapshot(fileId: string): Promise<IntegritySnapshot> {
  return request<IntegritySnapshot>("/api/integrity", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ file_id: fileId }),
  });
}

export function checkFileIntegrity(fileId: string): Promise<IntegritySnapshot> {
  return request<IntegritySnapshot>("/api/integrity/check", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ file_id: fileId }),
  });
}

export function getChangedFiles(): Promise<IntegritySnapshot[]> {
  return request<IntegritySnapshot[]>("/api/integrity/changes");
}

// ─── Vault Snapshots ────────────────────────────────────────────────────────

export async function listVaultSnapshots(): Promise<VaultSnapshot[]> {
  const items = await request<VaultSnapshot[]>("/api/snapshots");
  return openFields(items, ["label"], await userNameKey());
}

export async function createVaultSnapshot(label: string): Promise<VaultSnapshot> {
  const key = await requireNameKey();
  const created = await request<VaultSnapshot>("/api/snapshots", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ label: await sealText(label, key) }),
  });
  return (await openFields([created], ["label"], key))[0];
}

export function getVaultSnapshot(id: string): Promise<VaultSnapshot> {
  return request<VaultSnapshot>(`/api/snapshots/${id}`);
}

export function deleteVaultSnapshot(id: string): Promise<{ success: boolean }> {
  return request<{ success: boolean }>(`/api/snapshots/${id}`, { method: "DELETE" });
}

// ─── Shared Vaults ──────────────────────────────────────────────────────────

export function listSharedVaults(): Promise<SharedVault[]> {
  return request<SharedVault[]>("/api/shared-vaults");
}

export function createSharedVault(data: {
  name: string;
  description: string;
  file_ids: string[];
  wrapped_space_key?: string;
  size_limit_bytes?: number;
}): Promise<SharedVault> {
  return request<SharedVault>("/api/shared-vaults", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(data),
  });
}

export function getSharedVault(id: string): Promise<SharedVaultDetail> {
  return request<SharedVaultDetail>(`/api/shared-vaults/${id}`);
}

/** The invite answer: the active member when a key came with it, else a pending marker. */
export type InviteResult = SharedVaultMember | { status: "pending" };

/** Invite by email. With a sealed space key the member is active at once; without
 *  one the invite is pending until an owner or admin hands the key over. */
export function addSharedVaultMember(
  vaultId: string,
  email: string,
  role: string,
  wrappedSpaceKey?: string,
  keyGeneration?: number,
): Promise<InviteResult> {
  return request<InviteResult>(`/api/shared-vaults/${vaultId}/members`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(
      wrappedSpaceKey
        ? { email, role, wrapped_space_key: wrappedSpaceKey, key_generation: keyGeneration }
        : { email, role },
    ),
  });
}

/** Finish a pending member: the owner or an admin sends the space key sealed to their public key. */
export function completeSharedVaultMember(
  vaultId: string,
  userId: string,
  wrappedSpaceKey: string,
  keyGeneration?: number,
): Promise<SharedVaultMember> {
  return request<SharedVaultMember>(`/api/shared-vaults/${vaultId}/members/${userId}/key`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ wrapped_space_key: wrappedSpaceKey, key_generation: keyGeneration }),
  });
}

/** Resolve a user's PUBLIC key by email/username (to seal a space key before
 *  inviting). Rejects with an ApiError whose code says why: no_key (an account
 *  that has not unlocked its vault yet), not_found, or rate_limited. */
export function lookupUserKey(identifier: string): Promise<PublicKeyRecord> {
  return request<PublicKeyRecord>(`/api/keys/lookup?identifier=${encodeURIComponent(identifier)}`);
}

export function removeSharedVaultMember(
  vaultId: string,
  userId: string,
): Promise<{ success: boolean }> {
  return request<{ success: boolean }>(`/api/shared-vaults/${vaultId}/members/${userId}`, {
    method: "DELETE",
  });
}

/** Rename / re-limit a space (owner or admin). Omitted fields are unchanged. */
export function updateSharedVault(
  id: string,
  patch: { name?: string; description?: string; size_limit_bytes?: number },
): Promise<{ success: boolean }> {
  return request<{ success: boolean }>(`/api/shared-vaults/${id}`, {
    method: "PATCH",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(patch),
  });
}

/** Change a member's role (owner or admin; only the owner may touch admins). */
export function updateSharedVaultMemberRole(
  vaultId: string,
  userId: string,
  role: SpaceRole,
): Promise<{ success: boolean }> {
  return request<{ success: boolean }>(`/api/shared-vaults/${vaultId}/members/${userId}`, {
    method: "PATCH",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ role }),
  });
}

export function deleteSharedVault(id: string): Promise<{ success: boolean }> {
  return request<{ success: boolean }>(`/api/shared-vaults/${id}`, { method: "DELETE" });
}

/** Share a file into a space. wrappedCek is the file's CEK re-wrapped under the
 *  space key (opaque to the server). Caller must be an editor/admin and own the
 *  file. */
export function addFileToSpace(
  vaultId: string,
  fileId: string,
  wrappedCek: string,
  wrappedName: string,
  keyGeneration?: number,
): Promise<{ success: boolean }> {
  return request<{ success: boolean }>(`/api/shared-vaults/${vaultId}/files`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({
      file_id: fileId,
      wrapped_cek: wrappedCek,
      wrapped_name: wrappedName,
      key_generation: keyGeneration,
    }),
  });
}

export interface SpaceBatchFile {
  file_id: string;
  wrapped_cek: string;
  wrapped_name: string;
}

export interface SpaceBatchResult {
  added: number;
  skipped: string[];
  rejected: { file_id: string; reason: string }[];
}

/** Share many files into a space in one request (same per-file fields as the
 *  single add). A 403 rejects the whole batch. */
export function addFilesToSpaceBatch(
  vaultId: string,
  files: SpaceBatchFile[],
  keyGeneration?: number,
): Promise<SpaceBatchResult> {
  return request<SpaceBatchResult>(`/api/shared-vaults/${vaultId}/files/batch`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ files, key_generation: keyGeneration }),
  });
}

/** Unshare a file from a space (editor/admin only). */
export function removeFileFromSpace(
  vaultId: string,
  fileId: string,
): Promise<{ success: boolean }> {
  return request<{ success: boolean }>(`/api/shared-vaults/${vaultId}/files/${fileId}`, {
    method: "DELETE",
  });
}

/** Rotate a space's key (owner or admin): new key sealed to each remaining member,
 *  every file's CEK re-wrapped under it. All values are opaque to the server. */
export function rotateSpace(
  vaultId: string,
  members: { user_id: string; wrapped_space_key: string }[],
  files: { file_id: string; wrapped_cek: string; wrapped_name: string }[],
  meta?: { name: string; description: string },
  keyGeneration?: number,
): Promise<{ success: boolean }> {
  return request<{ success: boolean }>(`/api/shared-vaults/${vaultId}/rotate`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ members, files, ...meta, key_generation: keyGeneration }),
  });
}

// ─── Offline Pins ───────────────────────────────────────────────────────────

export function listOfflinePins(deviceId?: string): Promise<OfflinePin[]> {
  const params = deviceId ? `?device_id=${deviceId}` : "";
  return request<OfflinePin[]>(`/api/offline${params}`);
}

export function pinFileOffline(fileId: string, deviceId: string): Promise<OfflinePin> {
  return request<OfflinePin>("/api/offline", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ file_id: fileId, device_id: deviceId }),
  });
}

export function unpinFileOffline(fileId: string, deviceId?: string): Promise<{ success: boolean }> {
  const params = deviceId ? `?device_id=${deviceId}` : "";
  return request<{ success: boolean }>(`/api/offline/${fileId}${params}`, { method: "DELETE" });
}
