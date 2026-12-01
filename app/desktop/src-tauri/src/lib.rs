mod backup_agent;
mod backup_notify;
mod paths;
mod photo_backup;
mod secrets;

use std::collections::HashMap;
use std::path::{Path, PathBuf};
use std::sync::{Arc, Mutex as StdMutex, OnceLock};
use std::time::{Duration, Instant};

// Tray + menu APIs exist only on desktop Tauri (gated as #[cfg(desktop)] /
// #[cfg(all(desktop, feature = "tray-icon"))] upstream), so these imports and
// their uses must be desktop-only or the mobile (android/ios) target won't compile.
#[cfg(desktop)]
use tauri::menu::{MenuBuilder, MenuItemBuilder};
#[cfg(desktop)]
use tauri::tray::TrayIconBuilder;
use tauri::{Emitter, Listener, Manager};
use tauri_plugin_deep_link::DeepLinkExt;
use tokio::sync::{RwLock, mpsc, watch};

use zcrypt_core::api::Client;
use zcrypt_core::engines::{self, CancelToken, CredProvider, EngineContext, PlatformCreds};
use zcrypt_core::localdb::LocalDb;
use zcrypt_core::profiles;
use zcrypt_core::types::{Progress, ProgressFn};
use zeroize::Zeroize;

/// Keychain key under which the vault passphrase is cached.
const KEYCHAIN_VAULT_PASSPHRASE: &str = "vault.passphrase";
/// Prefix of the per-platform credential keys (`platform.<id>.token`).
const KEYCHAIN_PLATFORM_PREFIX: &str = "platform.";
/// Field suffix of a platform's token key.
const KEYCHAIN_TOKEN_FIELD: &str = "token";
/// Field suffix of a platform's account key.
const KEYCHAIN_ACCOUNT_FIELD: &str = "account";
/// Tauri event carrying `zcrypt_core::types::Progress` payloads.
const PROGRESS_EVENT: &str = "zcrypt://progress";
/// Emitted when the inactivity auto-lock clears the cached passphrase, so the
/// frontend CAN react (e.g. re-prompt) if it wants to, nothing currently
/// listens for it; this just leaves the hook in place.
const AUTO_LOCK_EVENT: &str = "zcrypt://auto-locked";
/// How long the cached vault passphrase (and the core's warm key cache) may
/// sit idle before auto-lock forgets them. Convenience-only, mirroring a
/// password manager's idle timeout: it stops the folder-watch agent (and
/// anything that would reuse the cached warm keys) from running forever on a
/// machine the user walked away from. The frontend's OWN vault-lock state is
/// separate and unaffected.
const INACTIVITY_TIMEOUT: Duration = Duration::from_secs(300);
/// How often the auto-lock task checks for inactivity. A simple periodic poll
/// comparing timestamps (not a per-call reset-and-cancel timer) so there's
/// no cancellation race to get wrong; this only needs to be tighter than the
/// multi-minute timeout above, not tight to the second.
const INACTIVITY_POLL_INTERVAL: Duration = Duration::from_secs(30);

/// Token-rotation callback shape expected by `Client::with_rotate_hook`
/// (the core keeps its own alias private).
type RotateHook = Arc<dyn Fn(&str, &str) + Send + Sync>;

/// Managed engine state: replaces the old Go sidecar process.
///
/// - `client` is built on `start_sync` (needs base URL + tokens).
/// - `db` is opened lazily on first use.
/// - `sync_cancel` flips the watch channel the sync worker listens on.
struct EngineState {
    client: RwLock<Option<Arc<Client>>>,
    db: StdMutex<Option<Arc<LocalDb>>>,
    sync_cancel: StdMutex<Option<watch::Sender<bool>>>,
    /// Cancellation tokens for in-flight foreground transfers, keyed by the
    /// caller-supplied transfer id. `cancel_transfer` flips one; the driving
    /// engine polls it and aborts. Entries are removed when the transfer ends.
    transfers: StdMutex<std::collections::HashMap<String, CancelToken>>,
    profile: profiles::Profile,
    /// Vault passphrase cached after unlock so the background folder-watch agent
    /// can encrypt new files without prompting. Cleared on lock/logout, or by
    /// the inactivity auto-lock (see INACTIVITY_TIMEOUT).
    passphrase: StdMutex<Option<String>>,
    /// Active folder-watch watcher: dropping it stops watching (and ends the
    /// processor task, whose channel sender lives inside the watcher callback).
    watcher: StdMutex<Option<notify::RecommendedWatcher>>,
    /// Updated by `touch_activity()` on every passphrase-bearing command; the
    /// auto-lock task compares this against `INACTIVITY_TIMEOUT`.
    last_activity: StdMutex<Instant>,
    saves: paths::SaveApprovals,
    /// Wakes the folder-backup loop (see backup_agent) after a change.
    backup_nudge: StdMutex<Option<mpsc::UnboundedSender<backup_agent::Nudge>>>,
    /// Stops the backup pass in flight (sign-out, end of session, folder removed).
    backup_control: backup_agent::PassControl,
    /// Watches the backed-up folders; dropping it stops watching.
    backup_watcher: StdMutex<Option<notify::RecommendedWatcher>>,
    /// Folders the user picked in the native dialog for backup. Only these can
    /// be added, so script in the webview can't pick a folder for the user.
    backup_picks: StdMutex<std::collections::HashSet<PathBuf>>,
}

impl Default for EngineState {
    fn default() -> Self {
        EngineState {
            client: RwLock::new(None),
            db: StdMutex::new(None),
            sync_cancel: StdMutex::new(None),
            transfers: StdMutex::new(std::collections::HashMap::new()),
            profile: profiles::detect(),
            passphrase: StdMutex::new(None),
            watcher: StdMutex::new(None),
            last_activity: StdMutex::new(Instant::now()),
            saves: paths::SaveApprovals::default(),
            backup_nudge: StdMutex::new(None),
            backup_control: backup_agent::PassControl::default(),
            backup_watcher: StdMutex::new(None),
            backup_picks: StdMutex::new(std::collections::HashSet::new()),
        }
    }
}

impl EngineState {
    /// Mark the vault as just-used, resetting the inactivity clock. Called by
    /// every command that sets or relies on the cached passphrase.
    fn touch_activity(&self) {
        *self.last_activity.lock().unwrap() = Instant::now();
    }

    /// Lazily open the local SQLite ledger.
    fn db(&self) -> Result<Arc<LocalDb>, String> {
        let mut guard = self.db.lock().unwrap();
        if let Some(db) = guard.as_ref() {
            return Ok(db.clone());
        }
        let db = Arc::new(LocalDb::open().map_err(|e| format!("open local db: {}", e))?);
        *guard = Some(db.clone());
        Ok(db)
    }

    async fn client(&self) -> Result<Arc<Client>, String> {
        self.client
            .read()
            .await
            .clone()
            .ok_or_else(|| "engine not connected. Call start_sync first".to_string())
    }

    /// Build an engine context that forwards progress to the webview. The
    /// `cancel` token defaults to never-cancelled; transfer commands replace it
    /// with a registered token (see [`register_transfer`]) so they're abortable.
    async fn context(&self, app: &tauri::AppHandle) -> Result<EngineContext, String> {
        Ok(EngineContext {
            client: self.client().await?,
            db: self.db()?,
            profile: self.profile,
            progress: progress_emitter(app),
            creds: keychain_creds(),
            cancel: CancelToken::new(),
            vault_passphrase: self.passphrase.lock().unwrap().clone(),
        })
    }

    /// Register a cancellation token for `id` and return it. The frontend passes
    /// a stable transfer id; `cancel_transfer(id)` flips this exact token.
    fn register_transfer(&self, id: &str) -> CancelToken {
        let token = CancelToken::new();
        self.transfers
            .lock()
            .unwrap()
            .insert(id.to_string(), token.clone());
        token
    }

    /// Drop a finished transfer's token: called on every exit path so the map
    /// doesn't leak entries for completed/failed transfers.
    fn finish_transfer(&self, id: &str) {
        self.transfers.lock().unwrap().remove(id);
    }

    /// Flip a live transfer's token. Returns false if the id is unknown or the
    /// transfer already finished (a benign race, not an error).
    fn request_cancel(&self, id: &str) -> bool {
        match self.transfers.lock().unwrap().get(id) {
            Some(t) => {
                t.cancel();
                true
            }
            None => false,
        }
    }
}

/// ProgressFn closure that emits `zcrypt://progress` window events.
fn progress_emitter(app: &tauri::AppHandle) -> ProgressFn {
    let app = app.clone();
    Arc::new(move |p: Progress| {
        let _ = app.emit(PROGRESS_EVENT, &p);
    })
}

/// Runs for the lifetime of the app: every INACTIVITY_POLL_INTERVAL, forgets
/// the cached passphrase (and the core's warm key cache) if nothing has
/// touched it for INACTIVITY_TIMEOUT. A periodic poll comparing timestamps:
/// not a per-call reset-and-cancel timer, so there's no cancellation race:
/// every passphrase-bearing command just updates a timestamp via
/// `touch_activity()`, and this task alone decides when to act on it.
fn spawn_inactivity_autolock(app: tauri::AppHandle) {
    tauri::async_runtime::spawn(async move {
        let mut tick = tokio::time::interval(INACTIVITY_POLL_INTERVAL);
        tick.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Skip);
        loop {
            tick.tick().await;
            let state = app.state::<EngineState>();
            let idle = state.last_activity.lock().unwrap().elapsed();
            if idle < INACTIVITY_TIMEOUT {
                continue;
            }
            // .take() both checks and clears in one lock acquisition, a race
            // with an explicit clear_passphrase() just means both agree the
            // end state is None, never a corrupt/partial state.
            let cleared = state.passphrase.lock().unwrap().take();
            let had_passphrase = cleared.is_some();
            if let Some(mut old) = cleared {
                old.zeroize();
            }
            if had_passphrase {
                zcrypt_core::crypto::clear_key_cache();
                let _ = app.emit(AUTO_LOCK_EVENT, ());
            }
        }
    });
}

fn keychain_platform_key(platform: &str, field: &str) -> String {
    format!("{KEYCHAIN_PLATFORM_PREFIX}{platform}.{field}")
}

fn keychain_key_allowed(key: &str) -> bool {
    if key == KEYCHAIN_VAULT_PASSPHRASE {
        return true;
    }
    let Some(rest) = key.strip_prefix(KEYCHAIN_PLATFORM_PREFIX) else {
        return false;
    };
    let Some((id, field)) = rest.rsplit_once('.') else {
        return false;
    };
    matches!(field, KEYCHAIN_TOKEN_FIELD | KEYCHAIN_ACCOUNT_FIELD)
        && !id.is_empty()
        && id.len() <= 32
        && id
            .chars()
            .all(|c| c.is_ascii_alphanumeric() || c == '_' || c == '-')
}

fn permitted_key(key: &str) -> Result<&str, String> {
    if keychain_key_allowed(key) {
        Ok(key)
    } else {
        Err("keychain: key not permitted".to_string())
    }
}

/// Read a keychain secret, returning None for a missing/unreadable entry.
fn keychain_read(key: &str) -> Option<String> {
    off_worker(|| secrets::get(key).ok().flatten())
}

/// Runs a blocking keychain call without stalling a tokio worker (the first
/// read on macOS can wait on the password prompt).
fn off_worker<T>(f: impl FnOnce() -> T) -> T {
    match tokio::runtime::Handle::try_current() {
        Ok(h) if h.runtime_flavor() == tokio::runtime::RuntimeFlavor::MultiThread => {
            tokio::task::block_in_place(f)
        }
        _ => f(),
    }
}

/// CredProvider backed by the OS keychain: the user's own platform tokens are
/// stored by the frontend via `keychain_set` under `platform.<id>.token` /
/// `platform.<id>.account`. Returns None when a platform isn't connected, so
/// the engine falls back to the server-managed relay path. These tokens are the
/// user's OWN: the managed-pool token never lives on the client.
fn keychain_creds() -> CredProvider {
    Arc::new(|platform: &str| {
        let generation = {
            let cache = creds_cache().lock().unwrap();
            if let Some(hit) = cache.entries.get(platform) {
                return hit.clone();
            }
            cache.generation
        };
        let creds =
            keychain_read(&keychain_platform_key(platform, KEYCHAIN_TOKEN_FIELD)).map(|token| {
                let account =
                    keychain_read(&keychain_platform_key(platform, KEYCHAIN_ACCOUNT_FIELD))
                        .unwrap_or_default();
                PlatformCreds { token, account }
            });
        let mut cache = creds_cache().lock().unwrap();
        if cache.generation == generation {
            cache.entries.insert(platform.to_string(), creds.clone());
        }
        creds
    })
}

#[derive(Default)]
struct CredsCache {
    generation: u64,
    entries: HashMap<String, Option<PlatformCreds>>,
}

/// Memoized keychain reads for `keychain_creds`: every open and upload used to
/// hit the OS keychain twice per platform. `keychain_set` / `keychain_delete`
/// drop it once the keychain has changed, and bump the generation so a read
/// that raced the change can't put the old value back.
fn creds_cache() -> &'static StdMutex<CredsCache> {
    static CACHE: OnceLock<StdMutex<CredsCache>> = OnceLock::new();
    CACHE.get_or_init(|| StdMutex::new(CredsCache::default()))
}

fn invalidate_creds() {
    let mut cache = creds_cache().lock().unwrap();
    cache.generation += 1;
    cache.entries.clear();
}

// ---------------------------------------------------------------------------
// Transfer commands
// ---------------------------------------------------------------------------

/// Encrypt + chunk a file into the local ledger only (sync worker pushes it
/// later). Returns the local file id.
#[tauri::command]
async fn local_upload(
    app: tauri::AppHandle,
    state: tauri::State<'_, EngineState>,
    reads: tauri::State<'_, paths::ReadApprovals>,
    file_path: String,
    passphrase: String,
    profile: Option<String>,
) -> Result<String, String> {
    reads.check(&file_path)?;
    state.touch_activity();
    let mut ctx = state.context(&app).await?;
    if let Some(name) = profile.as_deref() {
        ctx.profile = profiles::get_profile(name);
    }
    let id = engines::local_upload(&ctx, Path::new(&file_path), &passphrase)
        .await
        .map_err(|e| e.to_string())?;
    reads.release(&file_path);
    Ok(id)
}

/// Full pipeline upload straight to the backend/platforms.
#[tauri::command]
async fn upload_file(
    app: tauri::AppHandle,
    state: tauri::State<'_, EngineState>,
    file_path: String,
    passphrase: String,
    platform: Option<String>,
    // Optional stable id the frontend can later pass to `cancel_transfer` to
    // abort this upload. Omit it and the upload runs exactly as before.
    transfer_id: Option<String>,
    // Vault folder to file the upload into; None = Root.
    folder_id: Option<String>,
) -> Result<(), String> {
    let reads = app.state::<paths::ReadApprovals>();
    reads.check(&file_path)?;
    state.touch_activity();
    let mut ctx = state.context(&app).await?;
    if let Some(id) = &transfer_id {
        ctx.cancel = state.register_transfer(id);
    }
    let res = engines::upload(
        &ctx,
        Path::new(&file_path),
        &passphrase,
        platform,
        folder_id,
    )
    .await;
    if let Some(id) = &transfer_id {
        state.finish_transfer(id);
    }
    res.map_err(|e| e.to_string())?;
    reads.release(&file_path);
    Ok(())
}

/// Await a file already saved via `local_upload` reaching genuine sync
/// completion. The frontend calls this right after `local_upload` so the
/// upload row can show "Saved locally" -> "Syncing..." -> a TRUE "Done" only
/// once the file is actually confirmed on the backend/platform, instead of
/// treating local_upload's fast local-encrypt return as "Done".
#[tauri::command]
async fn sync_uploaded_file(
    app: tauri::AppHandle,
    state: tauri::State<'_, EngineState>,
    file_id: String,
    platform: Option<String>,
) -> Result<(), String> {
    let ctx = state.context(&app).await?;
    engines::sync_uploaded_file(&ctx, &file_id, platform)
        .await
        .map_err(|e| e.to_string())
}

#[tauri::command]
async fn download_file(
    app: tauri::AppHandle,
    state: tauri::State<'_, EngineState>,
    file_id: String,
    passphrase: String,
    user_id: String,
    save_path: String,
    transfer_id: Option<String>,
) -> Result<(), String> {
    state.saves.check(&save_path)?;
    state.touch_activity();
    let mut ctx = state.context(&app).await?;
    if let Some(id) = &transfer_id {
        ctx.cancel = state.register_transfer(id);
    }
    let res = engines::download(
        &ctx,
        &file_id,
        &passphrase,
        &user_id,
        None,
        Path::new(&save_path),
    )
    .await;
    if let Some(id) = &transfer_id {
        state.finish_transfer(id);
    }
    res.map_err(|e| e.to_string())
}

/// One entry of a bulk-download request, mirrors the frontend's
/// `BulkDownloadFile` (its `fileSize` is browser-only queue bookkeeping, not
/// needed here).
#[derive(serde::Deserialize)]
#[serde(rename_all = "camelCase")]
struct BulkFileArg {
    file_id: String,
    filename: String,
    /// This file's OWN resolved passphrase (vault passphrase, or the relevant
    /// folder password), NOT one shared passphrase for the whole batch. A
    /// bulk selection can span files from different password-protected
    /// folders; the frontend already resolves this per file for the web
    /// bulk-ZIP path, so this mirrors it exactly. See `engines::BulkFile`.
    passphrase: String,
}

/// Bulk download: N files packed into ONE ZIP via the in-process core:
/// memory/disk use bounded by the single largest file, not the sum of the
/// whole batch (unlike the in-browser path, which holds every file's full
/// decrypted bytes in memory simultaneously and caps total selection size at
/// 2GB for exactly that reason). Any single file's failure aborts the whole
/// batch and cleans up the partial zip, and duplicate filenames get the same
/// " (1)", " (2)", ... suffix, both matching lib/bulk-download.ts exactly.
#[tauri::command]
async fn bulk_download_zip(
    app: tauri::AppHandle,
    state: tauri::State<'_, EngineState>,
    files: Vec<BulkFileArg>,
    user_id: String,
    save_path: String,
    transfer_id: Option<String>,
) -> Result<(), String> {
    state.saves.check(&save_path)?;
    state.touch_activity();
    let mut ctx = state.context(&app).await?;
    if let Some(id) = &transfer_id {
        ctx.cancel = state.register_transfer(id);
    }
    let files: Vec<engines::BulkFile> = files
        .into_iter()
        .map(|f| engines::BulkFile {
            file_id: f.file_id,
            filename: f.filename,
            passphrase: f.passphrase,
        })
        .collect();
    let res = engines::bulk_download(&ctx, &files, &user_id, Path::new(&save_path)).await;
    if let Some(id) = &transfer_id {
        state.finish_transfer(id);
    }
    res.map_err(|e| e.to_string())
}

/// Byte sizes for picked paths (0 when unreadable or never approved for
/// reading), so the upload queue can size its file concurrency the same way the
/// web path does without probing paths the user never handed over.
#[tauri::command]
fn file_sizes(reads: tauri::State<'_, paths::ReadApprovals>, paths: Vec<String>) -> Vec<u64> {
    paths
        .iter()
        .map(|p| {
            if reads.check(p).is_err() {
                return 0;
            }
            std::fs::metadata(p).map(|m| m.len()).unwrap_or(0)
        })
        .collect()
}

/// Cancel an in-flight transfer by the `transfer_id` the caller passed to
/// `upload_file` / `download_file` / `bulk_download_zip`. Returns true if a
/// matching live transfer was signalled, false if the id is unknown or already
/// finished (a benign race: the UI can ignore the result).
#[tauri::command]
fn cancel_transfer(state: tauri::State<'_, EngineState>, transfer_id: String) -> bool {
    state.request_cancel(&transfer_id)
}

/// "Try again" on a waiting transfer: forgets the cached reachability answer
/// and wakes every transfer paused on `telegram_blocked` / `allowance_used_up`
/// to re-check at once.
#[tauri::command]
fn transfer_retry_now() {
    zcrypt_core::reach::retry_now();
}

/// In-memory decrypt for thumbnails / preview / the in-app viewer: fetch →
/// verify → decrypt → decompress → return the plaintext bytes (no disk write).
/// Returns a raw byte IPC response (not base64) so large previews don't inflate
/// the bridge. Capped in the core at 512 MiB: callers fall back to a streamed
/// download above that.
#[tauri::command]
async fn decrypt_to_memory(
    app: tauri::AppHandle,
    state: tauri::State<'_, EngineState>,
    file_id: String,
    passphrase: String,
    user_id: String,
    transfer_id: Option<String>,
) -> Result<tauri::ipc::Response, String> {
    state.touch_activity();
    let mut ctx = state.context(&app).await?;
    if let Some(id) = &transfer_id {
        ctx.cancel = state.register_transfer(id);
    }
    let res = engines::decrypt_to_memory(&ctx, &file_id, &passphrase, &user_id, None).await;
    if let Some(id) = &transfer_id {
        state.finish_transfer(id);
    }
    Ok(tauri::ipc::Response::new(res.map_err(|e| e.to_string())?))
}

/// Download a shared-space file via the in-process core, works for the owner
/// and any member alike. `space_key_b64` is base64 for the file's
/// ALREADY-RESOLVED content key, not the space's raw symmetric key: the
/// frontend (`lib/spaces.ts`'s `spaceFileKey()`) unwraps the space-wrapped CEK
/// client-side against the `SharedVaultFile` record it holds (the file's
/// generic metadata carries a DIFFERENT ciphertext, the owner's
/// passphrase-wrapped envelope: which the space key can't unwrap) and passes
/// us the result directly, mirroring the web client's `resolveKey` override.
/// `passphrase`/`user_id` are empty: this bypasses passphrase-derived key
/// resolution entirely, and hmac_v1 whole-file verification is skipped rather
/// than attempted with no passphrase. See `crypto::can_verify_whole_file_hash`.
#[tauri::command]
async fn download_space_file(
    app: tauri::AppHandle,
    state: tauri::State<'_, EngineState>,
    file_id: String,
    space_key_b64: String,
    save_path: String,
) -> Result<(), String> {
    state.saves.check(&save_path)?;
    // Doesn't touch the cached passphrase, but the user is clearly at the app
    // actively using it: counts as activity same as any passphrase-bearing
    // command, so it doesn't get auto-locked out from under them mid-session.
    state.touch_activity();
    let ctx = state.context(&app).await?;
    let space_key = base64_decode(&space_key_b64)?;
    engines::download(
        &ctx,
        &file_id,
        "",
        "",
        Some(space_key),
        Path::new(&save_path),
    )
    .await
    .map_err(|e| e.to_string())
}

/// In-memory decrypt of a shared-space file (thumbnails / preview / viewer):
/// the space-key sibling of `decrypt_to_memory`. See `download_space_file` for
/// why `passphrase`/`user_id` are empty.
#[tauri::command]
async fn decrypt_space_to_memory(
    app: tauri::AppHandle,
    state: tauri::State<'_, EngineState>,
    file_id: String,
    space_key_b64: String,
    transfer_id: Option<String>,
) -> Result<tauri::ipc::Response, String> {
    state.touch_activity(); // see download_space_file
    let mut ctx = state.context(&app).await?;
    if let Some(id) = &transfer_id {
        ctx.cancel = state.register_transfer(id);
    }
    let space_key = base64_decode(&space_key_b64)?;
    let res = engines::decrypt_to_memory(&ctx, &file_id, "", "", Some(space_key)).await;
    if let Some(id) = &transfer_id {
        state.finish_transfer(id);
    }
    Ok(tauri::ipc::Response::new(res.map_err(|e| e.to_string())?))
}

fn base64_decode(s: &str) -> Result<Vec<u8>, String> {
    use base64::Engine as _;
    base64::engine::general_purpose::STANDARD
        .decode(s)
        .map_err(|e| format!("space key b64: {e}"))
}

/// byos-direct delete: remove the file's ciphertext directly from the user's own
/// storage (device holds the token) and drop the backend metadata, no server
/// deletion-worker load. Falls back to a server purge for chunks on platforms
/// the device has no credentials for.
#[tauri::command]
async fn delete_file(
    app: tauri::AppHandle,
    state: tauri::State<'_, EngineState>,
    file_id: String,
) -> Result<(), String> {
    let ctx = state.context(&app).await?;
    engines::delete(&ctx, &file_id)
        .await
        .map_err(|e| e.to_string())
}

// ---------------------------------------------------------------------------
// Sync worker
// ---------------------------------------------------------------------------

/// The API origin baked in at build time (`ZCRYPT_API_URL`, the same
/// DESKTOP_API_URL the frontend export is built with). Unset builds (dev) only
/// accept a loopback backend.
fn api_origin_allowed(base_url: &str) -> bool {
    api_origin_matches(base_url, option_env!("ZCRYPT_API_URL"))
}

fn api_origin_matches(base_url: &str, pinned: Option<&str>) -> bool {
    let Ok(url) = url::Url::parse(base_url) else {
        return false;
    };
    if !matches!(url.path(), "" | "/") || url.query().is_some() || !url.username().is_empty() {
        return false;
    }
    match pinned.filter(|p| !p.is_empty()) {
        Some(p) => url::Url::parse(p).is_ok_and(|p| p.origin() == url.origin()),
        None => matches!(url.host_str(), Some("localhost" | "127.0.0.1" | "[::1]")),
    }
}

const SESSION_ACCESS: &str = "auth.access";
const SESSION_REFRESH: &str = "auth.refresh";

/// Keeps the session in the OS keychain so the app can back up after a
/// restart without the window ever opening.
fn save_session(access: &str, refresh: &str) {
    for (key, value) in [(SESSION_ACCESS, access), (SESSION_REFRESH, refresh)] {
        if let Err(e) = secrets::set(key, value) {
            eprintln!("keychain: save {key}: {e}");
        }
    }
}

fn stored_session() -> Option<(String, String)> {
    let read = |key| keychain_read(key).filter(|v| !v.is_empty());
    Some((read(SESSION_ACCESS)?, read(SESSION_REFRESH)?))
}

fn forget_session() {
    for key in [SESSION_ACCESS, SESSION_REFRESH] {
        let _ = secrets::delete(key);
    }
}

/// Starts the engine from the session the keychain kept, so backups and sync
/// run at login even though the window stays hidden and nobody signs in.
#[cfg(desktop)]
fn resume_in_background(app: &tauri::AppHandle) {
    let Some(base_url) = option_env!("ZCRYPT_API_URL").filter(|u| !u.is_empty()) else {
        return;
    };
    let app = app.clone();
    tauri::async_runtime::spawn(async move {
        let Some((access, refresh)) = tauri::async_runtime::spawn_blocking(stored_session)
            .await
            .ok()
            .flatten()
        else {
            return;
        };
        if app.state::<EngineState>().client.read().await.is_some() {
            return;
        }
        if let Err(e) = start_engine(app, base_url.to_string(), access, refresh).await {
            eprintln!("zcrypt: background start: {e}");
        }
    });
}

/// Build the API client (persisting rotated tokens back to the OS keychain)
/// and (re)start the background sync worker. Returns the pair the engine
/// holds, which is newer than the webview's when the engine rotated while the
/// window was closed; the webview adopts it.
#[tauri::command]
async fn start_sync(
    app: tauri::AppHandle,
    base_url: String,
    access_token: String,
    refresh_token: String,
) -> Result<serde_json::Value, String> {
    let client = start_engine(app, base_url, access_token, refresh_token).await?;
    let (access, refresh) = client.tokens().await;
    Ok(serde_json::json!({ "access_token": access, "refresh_token": refresh }))
}

/// Signing out: stops sync and backups, drops the client and forgets the
/// session the keychain kept, so nothing keeps running for that account.
#[tauri::command]
async fn end_session(state: tauri::State<'_, EngineState>) -> Result<(), String> {
    if cfg!(target_os = "android")
        && let Ok((client, user_id)) = backup_client(&state).await
        && let Ok(db) = state.db()
    {
        photo_backup::disable(
            &db,
            &user_id,
            Path::new(photo_backup::SHARED_STORAGE),
            &client.base_url,
        )
        .await;
    }
    if let Some(cancel) = state.sync_cancel.lock().unwrap().take() {
        let _ = cancel.send(true);
    }
    state.backup_control.stop();
    *state.backup_watcher.lock().unwrap() = None;
    *state.backup_nudge.lock().unwrap() = None;
    *state.client.write().await = None;
    tauri::async_runtime::spawn_blocking(forget_session)
        .await
        .map_err(|e| e.to_string())
}

async fn start_engine(
    app: tauri::AppHandle,
    base_url: String,
    access_token: String,
    refresh_token: String,
) -> Result<Arc<Client>, String> {
    if !api_origin_allowed(&base_url) {
        return Err("base_url is not the zcrypt API origin".to_string());
    }
    let state = app.state::<EngineState>();
    // One client for the life of the app: every transfer shares its token
    // state, so a new pair from the webview (a fresh login) reaches uploads
    // already in flight instead of stranding them on a dead refresh token.
    let existing = state.client.read().await.clone();
    let client = match existing {
        Some(c) if c.base_url == base_url.trim_end_matches('/') => {
            if c.offer_tokens(&access_token, &refresh_token).await {
                save_session(&access_token, &refresh_token);
            }
            if state.sync_cancel.lock().unwrap().is_some() {
                return Ok(c);
            }
            c
        }
        _ => {
            let app_for_hook = app.clone();
            let rotate_hook: RotateHook = Arc::new(move |access, refresh| {
                save_session(access, refresh);
                // The engine owns rotation on desktop: hand the new pair to the
                // webview so it never refreshes with a token we just retired.
                let _ = app_for_hook.emit(
                    "zcrypt://tokens",
                    serde_json::json!({ "access_token": access, "refresh_token": refresh }),
                );
            });
            // The keychain holds the engine's last rotation, which can be newer
            // than the pair the window saved before it closed.
            let (access, refresh) = tauri::async_runtime::spawn_blocking(stored_session)
                .await
                .ok()
                .flatten()
                .unwrap_or_else(|| (access_token.clone(), refresh_token.clone()));
            let c =
                Arc::new(Client::new(&base_url, &access, &refresh).with_rotate_hook(rotate_hook));
            c.offer_tokens(&access_token, &refresh_token).await;
            let (access, refresh) = c.tokens().await;
            save_session(&access, &refresh);
            *state.client.write().await = Some(c.clone());
            c
        }
    };

    let db = state.db()?;

    // Cancel any previous sync worker, then install a fresh cancel channel.
    let (cancel_tx, cancel_rx) = watch::channel(false);
    {
        let mut guard = state.sync_cancel.lock().unwrap();
        if let Some(old) = guard.take() {
            let _ = old.send(true);
        }
        *guard = Some(cancel_tx);
    }

    let ctx = EngineContext {
        client,
        db,
        profile: state.profile,
        progress: progress_emitter(&app),
        creds: keychain_creds(),
        // The background sync loop is cancelled via its own watch channel
        // (`cancel_rx`), not the per-transfer token. Leave it never-cancelled.
        cancel: CancelToken::new(),
        // Sync only replays what local_upload already sealed; it derives no keys.
        vault_passphrase: None,
    };
    let client = ctx.client.clone();
    let backup_ctx = ctx.clone();
    let backup_cancel = cancel_rx.clone();
    tauri::async_runtime::spawn(async move {
        engines::run_sync(ctx, cancel_rx).await;
    });
    #[cfg(desktop)]
    {
        let (nudge_tx, nudge_rx) = mpsc::unbounded_channel();
        *state.backup_nudge.lock().unwrap() = Some(nudge_tx);
        refresh_backup_watcher(&state, &backup_ctx).await;
        tauri::async_runtime::spawn(backup_agent::run_loop(
            app.clone(),
            backup_ctx,
            state.backup_control.clone(),
            nudge_rx,
            backup_cancel,
        ));
    }
    #[cfg(mobile)]
    let _ = (backup_ctx, backup_cancel);
    Ok(client)
}

/// Rotate the session through the engine and return the new pair. The webview
/// calls this instead of POSTing /api/auth/refresh itself, so the engine and
/// the webview never spend the same refresh token twice.
#[tauri::command]
async fn refresh_session(
    state: tauri::State<'_, EngineState>,
) -> Result<serde_json::Value, String> {
    let client = state.client().await?;
    let (access, refresh) = client.force_refresh().await.map_err(|e| e.to_string())?;
    Ok(serde_json::json!({ "access_token": access, "refresh_token": refresh }))
}

#[tauri::command]
async fn stop_sync(state: tauri::State<'_, EngineState>) -> Result<(), String> {
    if let Some(cancel) = state.sync_cancel.lock().unwrap().take() {
        let _ = cancel.send(true);
    }
    state.backup_control.stop();
    Ok(())
}

#[tauri::command]
async fn sync_status(state: tauri::State<'_, EngineState>) -> Result<serde_json::Value, String> {
    let db = state.db()?;
    let stats = engines::sync_status(&db).map_err(|e| e.to_string())?;
    serde_json::to_value(stats).map_err(|e| e.to_string())
}

#[tauri::command]
async fn get_engine_status() -> Result<serde_json::Value, String> {
    Ok(serde_json::json!({
        "ready": true,
        "version": env!("CARGO_PKG_VERSION"),
    }))
}

/// Enable/disable launch-at-login (desktop only; mobile lifecycle is OS-managed
/// so this is a no-op there). The desktop backup agent wants to start with the
/// OS so folder-watch resumes without the user relaunching.
#[tauri::command]
async fn set_autostart(app: tauri::AppHandle, enabled: bool) -> Result<(), String> {
    #[cfg(desktop)]
    let result = {
        use tauri_plugin_autostart::ManagerExt;
        let m = app.autolaunch();
        (if enabled { m.enable() } else { m.disable() }).map_err(|e| format!("autostart: {}", e))
    };
    #[cfg(not(desktop))]
    let result = {
        let _ = (app, enabled);
        Ok(())
    };
    result
}

/// Whether launch-at-login is currently enabled (false on mobile / on error).
#[tauri::command]
async fn is_autostart_enabled(app: tauri::AppHandle) -> Result<bool, String> {
    #[cfg(desktop)]
    let result = {
        use tauri_plugin_autostart::ManagerExt;
        app.autolaunch()
            .is_enabled()
            .map_err(|e| format!("autostart: {}", e))
    };
    #[cfg(not(desktop))]
    let result = {
        let _ = app;
        Ok(false)
    };
    result
}

// ---------------------------------------------------------------------------
// Folder-watch backup agent
// ---------------------------------------------------------------------------

/// Cache the vault passphrase after unlock so the background folder-watch agent
/// can encrypt new files without a prompt. Kept in memory only.
#[tauri::command]
async fn set_passphrase(
    state: tauri::State<'_, EngineState>,
    passphrase: String,
) -> Result<(), String> {
    let previous = state.passphrase.lock().unwrap().replace(passphrase);
    if let Some(mut old) = previous {
        old.zeroize();
    }
    state.touch_activity();
    Ok(())
}

/// Forget the cached passphrase (on lock / logout). The folder-watch agent then
/// skips new files until the vault is unlocked again. Also forgets the core's
/// warm file-key cache (see `crypto::resolve_file_key_cached`) so a resolved
/// key can't outlive the passphrase it was derived from.
#[tauri::command]
async fn clear_passphrase(state: tauri::State<'_, EngineState>) -> Result<(), String> {
    if let Some(mut old) = state.passphrase.lock().unwrap().take() {
        old.zeroize();
    }
    zcrypt_core::crypto::clear_key_cache();
    Ok(())
}

/// Re-watches every folder the signed-in account backs up from this device.
async fn refresh_backup_watcher(state: &EngineState, ctx: &EngineContext) {
    let Ok(user_id) = ctx.client.user_id().await else {
        return;
    };
    let roots = ctx.db.list_backup_roots(&user_id).unwrap_or_default();
    let nudge = state.backup_nudge.lock().unwrap().clone();
    let watcher = nudge.and_then(|n| backup_agent::watch_roots(&roots, n));
    *state.backup_watcher.lock().unwrap() = watcher;
}

fn nudge_backup(state: &EngineState, nudge: backup_agent::Nudge) {
    if let Some(n) = state.backup_nudge.lock().unwrap().as_ref() {
        let _ = n.send(nudge);
    }
}

async fn backup_client(state: &EngineState) -> Result<(Arc<Client>, String), String> {
    let client = state
        .client
        .read()
        .await
        .clone()
        .ok_or("Sign in to back up folders.")?;
    let user_id = client.user_id().await.map_err(|e| e.to_string())?;
    Ok((client, user_id))
}

/// Folders this device backs up for the signed-in account.
#[tauri::command]
async fn backup_list_folders(
    state: tauri::State<'_, EngineState>,
) -> Result<Vec<backup_agent::BackupFolderView>, String> {
    let (_, user_id) = backup_client(&state).await?;
    let db = state.db()?;
    let roots = db.list_backup_roots(&user_id).map_err(|e| e.to_string())?;
    Ok(roots.iter().map(|r| backup_agent::view(&db, r)).collect())
}

/// Starts backing up `path`. `public_key` is the account key the unlocked
/// webview derived from its private key; it is pinned so a server can never
/// swap the key backups are sealed to.
#[tauri::command]
async fn backup_add_folder(
    state: tauri::State<'_, EngineState>,
    path: String,
    public_key: String,
) -> Result<backup_agent::BackupFolderView, String> {
    let (client, user_id) = backup_client(&state).await?;
    let (canonical, key) = backup_agent::validate_new_folder(&path, &public_key)?;
    if !state.backup_picks.lock().unwrap().remove(&canonical) {
        return Err("Choose the folder with the folder picker.".into());
    }
    check_published_key(&client, &key).await?;
    let db = state.db()?;
    let existing = db.list_backup_roots(&user_id).map_err(|e| e.to_string())?;
    if backup_agent::overlaps(&existing, &canonical) {
        return Err("This folder, or one inside or around it, is already backed up.".into());
    }
    let root = zcrypt_core::localdb::BackupRoot {
        id: uuid::Uuid::new_v4().to_string(),
        local_path: canonical.to_string_lossy().to_string(),
        user_id,
        public_key: key,
        remote_folder_id: String::new(),
        last_scan_at: String::new(),
    };
    db.add_backup_root(&root).map_err(|e| e.to_string())?;
    let ctx = EngineContext {
        client,
        db: db.clone(),
        profile: state.profile,
        progress: Arc::new(|_| {}),
        creds: keychain_creds(),
        cancel: CancelToken::new(),
        vault_passphrase: None,
    };
    refresh_backup_watcher(&state, &ctx).await;
    nudge_backup(&state, backup_agent::Nudge::Now);
    Ok(backup_agent::view(&db, &root))
}

/// Backups seal only to the key the account published, so a key handed in by
/// the webview can't redirect them.
async fn check_published_key(client: &Client, key: &str) -> Result<(), String> {
    let published = client
        .get_my_key()
        .await
        .map_err(|e| e.to_string())?
        .map(|k| k.public_key)
        .unwrap_or_default();
    if published.trim() != key {
        return Err(
            "Your account key doesn't match this device. Unlock your vault and try again.".into(),
        );
    }
    Ok(())
}

const PHOTO_BACKUP_ANDROID_ONLY: &str = "Photo backup is only in the Android app.";

/// Android: backs up the albums the person chose from now on, in the
/// background job, sealed to the account's published key.
#[tauri::command]
async fn photo_backup_enable(
    state: tauri::State<'_, EngineState>,
    public_key: String,
) -> Result<photo_backup::PhotoStatus, String> {
    if !cfg!(target_os = "android") {
        return Err(PHOTO_BACKUP_ANDROID_ONLY.into());
    }
    let (client, user_id) = backup_client(&state).await?;
    let key = backup_agent::validate_public_key(&public_key)?;
    check_published_key(&client, &key).await?;
    let db = state.db()?;
    photo_backup::enable(
        &client,
        &db,
        &user_id,
        &key,
        Path::new(photo_backup::SHARED_STORAGE),
    )
    .await
}

/// Android: the photo backup choices and how many photos are backed up.
#[tauri::command]
async fn photo_backup_options(
    state: tauri::State<'_, EngineState>,
) -> Result<photo_backup::PhotoStatus, String> {
    if !cfg!(target_os = "android") {
        return Err(PHOTO_BACKUP_ANDROID_ONLY.into());
    }
    let (_, user_id) = backup_client(&state).await?;
    let db = state.db()?;
    Ok(photo_backup::status(
        &db,
        &user_id,
        Path::new(photo_backup::SHARED_STORAGE),
    ))
}

/// Android: saves which albums to back up, photos / videos / both, and the
/// Wi-Fi and charging choices.
#[tauri::command]
async fn photo_backup_set_options(
    state: tauri::State<'_, EngineState>,
    options: photo_backup::PhotoOptions,
) -> Result<(), String> {
    if !cfg!(target_os = "android") {
        return Err(PHOTO_BACKUP_ANDROID_ONLY.into());
    }
    options.save(&*state.db()?)
}

/// Android: stops backing up photos. Files already in the vault stay.
#[tauri::command]
async fn photo_backup_disable(state: tauri::State<'_, EngineState>) -> Result<(), String> {
    if !cfg!(target_os = "android") {
        return Err(PHOTO_BACKUP_ANDROID_ONLY.into());
    }
    let (client, user_id) = backup_client(&state).await?;
    let db = state.db()?;
    photo_backup::disable(
        &db,
        &user_id,
        Path::new(photo_backup::SHARED_STORAGE),
        &client.base_url,
    )
    .await;
    Ok(())
}

/// Entry point for android/PhotoBackupWorker.kt: one backup run over the
/// chosen albums, with the app open or not. `source` is the worker's
/// `MediaStoreSource`. Returns a [`photo_backup::RunOutcome`].
#[cfg(any(target_os = "android", test))]
#[unsafe(no_mangle)]
pub extern "system" fn Java_app_zcrypt_desktop_NativeBackup_runPass(
    mut env: jni::JNIEnv,
    _class: jni::objects::JClass,
    data_dir: jni::objects::JString,
    media_source: jni::objects::JObject,
) -> jni::sys::jint {
    use photo_backup::RunOutcome;
    let Ok(dir) = env.get_string(&data_dir).map(String::from) else {
        return RunOutcome::Retry as i32;
    };
    let Ok(source) = photo_backup::JniMediaSource::new(&env, &media_source) else {
        return RunOutcome::Retry as i32;
    };
    let Some(base_url) = option_env!("ZCRYPT_API_URL").filter(|u| !u.is_empty()) else {
        return RunOutcome::Stop as i32;
    };
    let outcome = std::panic::catch_unwind(move || {
        zcrypt_core::localdb::set_data_dir(PathBuf::from(dir));
        let Ok(db) = LocalDb::open() else {
            return RunOutcome::Retry;
        };
        let db = Arc::new(db);
        let Ok(rt) = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
        else {
            return RunOutcome::Retry;
        };
        let profile = profiles::detect();
        let pass = photo_backup::begin_pass();
        let cancel = pass.token();
        rt.block_on(photo_backup::run(
            &db,
            base_url,
            Path::new(photo_backup::SHARED_STORAGE),
            &source,
            |client| EngineContext {
                client,
                db: db.clone(),
                profile,
                progress: Arc::new(|_| {}),
                creds: keychain_creds(),
                cancel: cancel.clone(),
                vault_passphrase: None,
            },
        ))
    });
    outcome.unwrap_or(RunOutcome::Retry) as i32
}

/// Entry point for PhotoBackupWorker: the notification the last run left, as
/// "title\nbody", or null when there is nothing to tell the person.
#[cfg(any(target_os = "android", test))]
#[unsafe(no_mangle)]
pub extern "system" fn Java_app_zcrypt_desktop_NativeBackup_takeSummary(
    env: jni::JNIEnv,
    _class: jni::objects::JClass,
) -> jni::sys::jstring {
    match backup_notify::take_pending().and_then(|m| env.new_string(m).ok()) {
        Some(s) => s.into_raw(),
        None => std::ptr::null_mut(),
    }
}

/// Entry point for PhotoBackupWorker.onStopped: WorkManager stopped the worker
/// (constraints lost, time limit, replaced), so the run in flight stops now.
#[cfg(any(target_os = "android", test))]
#[unsafe(no_mangle)]
pub extern "system" fn Java_app_zcrypt_desktop_NativeBackup_cancel(
    _env: jni::JNIEnv,
    _class: jni::objects::JClass,
) {
    photo_backup::stop_pass();
}

/// Stops backing up a folder on this device. Files already in the vault stay.
#[tauri::command]
async fn backup_remove_folder(
    state: tauri::State<'_, EngineState>,
    id: String,
) -> Result<(), String> {
    let (client, user_id) = backup_client(&state).await?;
    let db = state.db()?;
    db.remove_backup_root(&id, &user_id)
        .map_err(|e| e.to_string())?;
    state.backup_control.stop();
    let ctx = EngineContext {
        client,
        db,
        profile: state.profile,
        progress: Arc::new(|_| {}),
        creds: keychain_creds(),
        cancel: CancelToken::new(),
        vault_passphrase: None,
    };
    refresh_backup_watcher(&state, &ctx).await;
    Ok(())
}

/// Runs a backup pass now instead of waiting for the next one.
#[tauri::command]
async fn backup_run_now(state: tauri::State<'_, EngineState>) -> Result<(), String> {
    backup_client(&state).await?;
    nudge_backup(&state, backup_agent::Nudge::Now);
    Ok(())
}

/// When this device backs up its folders.
#[tauri::command]
async fn backup_get_schedule(
    state: tauri::State<'_, EngineState>,
) -> Result<backup_agent::BackupSchedule, String> {
    let db = state.db()?;
    Ok(backup_agent::BackupSchedule::load(&db))
}

/// Saves when this device backs up and wakes the loop to follow it.
#[tauri::command]
async fn backup_set_schedule(
    state: tauri::State<'_, EngineState>,
    schedule: backup_agent::BackupSchedule,
) -> Result<(), String> {
    let db = state.db()?;
    schedule.save(&db)?;
    nudge_backup(&state, backup_agent::Nudge::Reschedule);
    Ok(())
}

/// Saves which backup notifications the person wants and their texts, so
/// passes that run with no window open follow them.
#[tauri::command]
async fn set_backup_notifications(
    state: tauri::State<'_, EngineState>,
    prefs: backup_notify::NotifyPrefs,
) -> Result<(), String> {
    let db = state.db()?;
    prefs.save(&db)
}

/// Watch a folder: every newly-created file is encrypted into the local ledger
/// (the sync worker then pushes it) and a "Backed up" notification is posted.
/// Requires the vault unlocked (passphrase cached) and the engine connected;
/// events arriving before that are skipped. Replaces any previous watch. The
/// folder is chosen in the native folder dialog here, never passed in by the
/// webview; resolves to the watched path, or None when the user cancels.
#[tauri::command]
async fn start_folder_watch(
    window: tauri::Window,
    app: tauri::AppHandle,
    state: tauri::State<'_, EngineState>,
) -> Result<Option<String>, String> {
    use notify::{RecursiveMode, Watcher};

    #[cfg(desktop)]
    let picked = {
        use tauri_plugin_dialog::DialogExt;
        window
            .dialog()
            .file()
            .set_parent(&window)
            .blocking_pick_folder()
    };
    #[cfg(mobile)]
    let picked: Option<tauri_plugin_dialog::FilePath> = {
        let _ = window;
        None
    };
    let Some(picked) = picked else {
        return Ok(None);
    };
    let path = picked.simplified().to_string();

    let (tx, mut rx) = tokio::sync::mpsc::unbounded_channel::<PathBuf>();
    let mut watcher = notify::recommended_watcher(move |res: notify::Result<notify::Event>| {
        if let Ok(ev) = res {
            // New files only. Modify would re-upload on every save (versioning
            // is a later refinement); Create covers "drop a file in the folder".
            if matches!(ev.kind, notify::EventKind::Create(_)) {
                for p in ev.paths {
                    if p.is_file() {
                        let _ = tx.send(p);
                    }
                }
            }
        }
    })
    .map_err(|e| format!("watch: {}", e))?;
    watcher
        .watch(Path::new(&path), RecursiveMode::Recursive)
        .map_err(|e| format!("watch {}: {}", path, e))?;
    // Keep the watcher alive; dropping it (stop_folder_watch / replace) stops it.
    *state.watcher.lock().unwrap() = Some(watcher);

    let app2 = app.clone();
    tauri::async_runtime::spawn(async move {
        let inflight = Arc::new(StdMutex::new(std::collections::HashSet::<PathBuf>::new()));
        while let Some(p) = rx.recv().await {
            if is_transient_name(&p) || !inflight.lock().unwrap().insert(p.clone()) {
                continue;
            }
            let app3 = app2.clone();
            let inflight = inflight.clone();
            tauri::async_runtime::spawn(async move {
                backup_when_stable(&app3, &p).await;
                inflight.lock().unwrap().remove(&p);
            });
        }
    });
    Ok(Some(path))
}

/// Dotfiles, editor/OS temp files and partial downloads: never backed up.
fn is_transient_name(path: &Path) -> bool {
    let Some(name) = path.file_name().map(|n| n.to_string_lossy().to_lowercase()) else {
        return true;
    };
    const SUFFIXES: [&str; 9] = [
        ".zcrypt-part",
        ".tmp",
        ".temp",
        ".part",
        ".partial",
        ".crdownload",
        ".download",
        ".opdownload",
        "~",
    ];
    name.starts_with('.')
        || name.starts_with("~$")
        || SUFFIXES.iter().any(|suffix| name.ends_with(suffix))
}

/// Wait until the file's size and mtime hold still for `FOLDER_WATCH_QUIET`,
/// so a copy or download still in progress is never read half-written.
/// False when the file disappears or never settles.
async fn wait_until_stable(path: &Path) -> bool {
    const POLL: Duration = Duration::from_millis(500);
    const GIVE_UP: Duration = Duration::from_secs(30 * 60);
    let started = Instant::now();
    let mut last = None;
    let mut stable_since = Instant::now();
    loop {
        let Ok(meta) = tokio::fs::metadata(path).await else {
            return false;
        };
        let stamp = (meta.len(), meta.modified().ok());
        if last != Some(stamp) {
            last = Some(stamp);
            stable_since = Instant::now();
        } else if stable_since.elapsed() >= FOLDER_WATCH_QUIET {
            return true;
        }
        if started.elapsed() > GIVE_UP {
            return false;
        }
        tokio::time::sleep(POLL).await;
    }
}

const FOLDER_WATCH_QUIET: Duration = Duration::from_secs(2);

async fn backup_when_stable(app: &tauri::AppHandle, path: &Path) {
    const MAX_ATTEMPTS: u32 = 3;
    for _ in 0..MAX_ATTEMPTS {
        if !wait_until_stable(path).await {
            return;
        }
        let st = app.state::<EngineState>();
        let pass = { st.passphrase.lock().unwrap().clone() };
        let Some(pass) = pass else { return }; // vault locked → skip
        let Ok(ctx) = st.context(app).await else {
            return; // engine not connected yet → skip
        };
        match engines::local_upload(&ctx, path, &pass).await {
            Ok(_) => return note_watched_backup(app, path),
            Err(engines::EngineError::Io(e)) if e.kind() == std::io::ErrorKind::Interrupted => {
                continue;
            }
            Err(e) => return eprintln!("folder-watch: {}: {}", path.display(), e),
        }
    }
    eprintln!("folder-watch: {}: kept changing, skipped", path.display());
}

/// Stop the active folder watch (drops the watcher, which ends the processor).
#[tauri::command]
async fn stop_folder_watch(state: tauri::State<'_, EngineState>) -> Result<(), String> {
    *state.watcher.lock().unwrap() = None;
    Ok(())
}

static WATCH_BATCH: std::sync::Mutex<Option<backup_notify::PassSummary>> =
    std::sync::Mutex::new(None);
const WATCH_BATCH_QUIET: Duration = Duration::from_secs(10);

/// Counts a watched file and, once uploads go quiet, posts one summary for the
/// batch instead of one notification per file.
fn note_watched_backup(app: &tauri::AppHandle, path: &Path) {
    let folder = path
        .parent()
        .map(|p| backup_agent::folder_name(&p.to_string_lossy()))
        .unwrap_or_default();
    let first = {
        let mut batch = WATCH_BATCH.lock().unwrap();
        let first = batch.is_none();
        batch.get_or_insert_with(Default::default).add(
            &folder,
            &zcrypt_core::engines::backup::BackupReport {
                uploaded: 1,
                ..Default::default()
            },
        );
        first
    };
    if !first {
        return;
    }
    let app = app.clone();
    tauri::async_runtime::spawn(async move {
        tokio::time::sleep(WATCH_BATCH_QUIET).await;
        let summary = WATCH_BATCH.lock().unwrap().take();
        let (Some(summary), Ok(db)) = (summary, app.state::<EngineState>().db()) else {
            return;
        };
        backup_notify::deliver(
            &db,
            &backup_notify::OsSink(app.clone()),
            &summary,
            backup_notify::Subject::Folders,
        );
    });
}

// ---------------------------------------------------------------------------
// OS keychain
// ---------------------------------------------------------------------------

async fn keychain_blocking<T: Send + 'static>(
    f: impl FnOnce() -> Result<T, String> + Send + 'static,
) -> Result<T, String> {
    tauri::async_runtime::spawn_blocking(f)
        .await
        .map_err(|e| format!("keychain: {e}"))?
}

#[tauri::command]
async fn keychain_set(key: String, value: String) -> Result<(), String> {
    permitted_key(&key)?;
    let res = keychain_blocking(move || {
        secrets::set(&key, &value).map_err(|e| format!("keychain set: {}", e))
    })
    .await;
    invalidate_creds();
    res
}

#[tauri::command]
async fn keychain_get(key: String) -> Result<Option<String>, String> {
    permitted_key(&key)?;
    keychain_blocking(move || secrets::get(&key).map_err(|e| format!("keychain get: {}", e))).await
}

#[tauri::command]
async fn keychain_delete(key: String) -> Result<(), String> {
    permitted_key(&key)?;
    let res = keychain_blocking(move || {
        secrets::delete(&key).map_err(|e| format!("keychain delete: {}", e))
    })
    .await;
    invalidate_creds();
    res
}

// ---------------------------------------------------------------------------
// Updater
// ---------------------------------------------------------------------------

/// Tauri's Linux updater backend only knows how to replace a *running
/// AppImage*: it locates the file to overwrite via the `APPIMAGE` env var
/// that the AppImage runtime itself sets, and has no concept of a system
/// package at all. A `.deb`/`.rpm` install has no such env var, so without
/// this check `check_for_updates` would report a real update as "available"
/// (the manifest has no idea what package the caller is) and then
/// `install_update` would fail trying to self-replace a file that was never
/// an AppImage in the first place: a false positive followed by a broken
/// install, not just silence.
#[cfg(target_os = "linux")]
fn running_as_appimage() -> bool {
    std::env::var_os("APPIMAGE").is_some()
}

/// How this copy of the app was installed. A Microsoft Store (MSIX) install
/// is updated by the Store alone: it must not run the in-app updater.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum InstallChannel {
    Store,
    Direct,
}

impl InstallChannel {
    fn as_str(self) -> &'static str {
        match self {
            InstallChannel::Store => "store",
            InstallChannel::Direct => "direct",
        }
    }
}

/// Maps the status code of `GetCurrentPackageFullName` called with a null
/// buffer. A packaged process gets `ERROR_INSUFFICIENT_BUFFER` (122) because
/// the zero-length buffer cannot hold the name; an unpackaged one gets
/// `APPMODEL_ERROR_NO_PACKAGE` (15700). Any other code is treated as not
/// packaged, so a failed probe never disables updates.
#[cfg(any(windows, test))]
fn channel_from_package_status(status: i32) -> InstallChannel {
    const ERROR_SUCCESS: i32 = 0;
    const ERROR_INSUFFICIENT_BUFFER: i32 = 122;
    match status {
        ERROR_SUCCESS | ERROR_INSUFFICIENT_BUFFER => InstallChannel::Store,
        _ => InstallChannel::Direct,
    }
}

#[cfg(windows)]
fn detect_install_channel() -> InstallChannel {
    #[link(name = "kernel32")]
    unsafe extern "system" {
        fn GetCurrentPackageFullName(length: *mut u32, name: *mut u16) -> i32;
    }
    let mut length: u32 = 0;
    let status = unsafe { GetCurrentPackageFullName(&mut length, std::ptr::null_mut()) };
    channel_from_package_status(status)
}

#[cfg(not(windows))]
fn detect_install_channel() -> InstallChannel {
    InstallChannel::Direct
}

/// `"store"` when running from a Microsoft Store (MSIX) package, otherwise
/// `"direct"`. The UI hides every update prompt for `"store"`.
#[tauri::command]
fn install_channel() -> &'static str {
    detect_install_channel().as_str()
}

#[derive(serde::Serialize)]
struct UpdateCheck {
    available: bool,
    current_version: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    version: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    notes: Option<String>,
    /// False for a Linux install that isn't running from an AppImage (i.e. a
    /// `.deb`/`.rpm` package): those manage their own updates outside the
    /// app. Always true on macOS/Windows.
    updatable: bool,
    /// Set on mobile, where no in-app updater exists (the UI compares the
    /// version itself and sends the user to the download page instead), and
    /// to `"store"` for a Microsoft Store install, which the Store updates.
    #[serde(skip_serializing_if = "Option::is_none")]
    channel: Option<&'static str>,
}

/// Update check. Distinguishes "no update" from "check failed": a network or
/// manifest error is returned as Err so the UI can say so instead of falsely
/// reporting the app is current.
#[tauri::command]
async fn check_for_updates(app: tauri::AppHandle) -> Result<UpdateCheck, String> {
    let current_version = app.package_info().version.to_string();
    platform_update_check(&app, current_version).await
}

/// Mobile has no updater backend, so this only reports the channel and leaves
/// the version comparison to the UI rather than claiming "up to date".
#[cfg(mobile)]
async fn platform_update_check(
    _app: &tauri::AppHandle,
    current_version: String,
) -> Result<UpdateCheck, String> {
    Ok(UpdateCheck {
        available: false,
        current_version,
        version: None,
        notes: None,
        updatable: false,
        channel: Some(if cfg!(target_os = "android") {
            "android"
        } else {
            "ios"
        }),
    })
}

#[cfg(desktop)]
async fn platform_update_check(
    app: &tauri::AppHandle,
    current_version: String,
) -> Result<UpdateCheck, String> {
    if detect_install_channel() == InstallChannel::Store {
        return Ok(UpdateCheck {
            available: false,
            current_version,
            version: None,
            notes: None,
            updatable: false,
            channel: Some("store"),
        });
    }

    #[cfg(target_os = "linux")]
    if !running_as_appimage() {
        return Ok(UpdateCheck {
            available: false,
            current_version,
            version: None,
            notes: None,
            updatable: false,
            channel: None,
        });
    }

    use tauri_plugin_updater::UpdaterExt;
    let updater = app.updater().map_err(|e| format!("updater: {e}"))?;
    let update = updater
        .check()
        .await
        .map_err(|e| format!("update check: {e}"))?;
    if let Some(update) = update {
        return Ok(UpdateCheck {
            available: true,
            current_version,
            version: Some(update.version.clone()),
            notes: update.body.clone(),
            updatable: true,
            channel: None,
        });
    }
    Ok(UpdateCheck {
        available: false,
        current_version,
        version: None,
        notes: None,
        updatable: true,
        channel: None,
    })
}

/// Downloads and installs the pending update, then relaunches. Only returns
/// on failure: on success the process is replaced. Progress is emitted as
/// `update-progress` events with `{downloaded, total}` so the UI can show it.
#[tauri::command]
async fn install_update(app: tauri::AppHandle) -> Result<(), String> {
    if detect_install_channel() == InstallChannel::Store {
        return Err("this install is updated by the Microsoft Store".to_string());
    }

    #[cfg(target_os = "linux")]
    if !running_as_appimage() {
        return Err(
            "this package doesn't self-update: get new versions from the download page".to_string(),
        );
    }

    #[cfg(desktop)]
    {
        use tauri::Emitter;
        use tauri_plugin_updater::UpdaterExt;
        let update = app
            .updater()
            .map_err(|e| format!("updater: {e}"))?
            .check()
            .await
            .map_err(|e| format!("update check: {e}"))?
            .ok_or_else(|| "no update available".to_string())?;

        let progress_app = app.clone();
        let mut downloaded: u64 = 0;
        update
            .download_and_install(
                move |chunk, total| {
                    downloaded += chunk as u64;
                    let _ = progress_app.emit(
                        "update-progress",
                        serde_json::json!({ "downloaded": downloaded, "total": total }),
                    );
                },
                || {},
            )
            .await
            .map_err(|e| format!("update install: {e}"))?;

        app.restart();
    }
    #[cfg(not(desktop))]
    {
        let _ = app;
        Err("updates are not supported on this platform".to_string())
    }
}

// ---------------------------------------------------------------------------
// Biometric unlock (Touch ID)
// ---------------------------------------------------------------------------
//
// Convenience-only: lets the vault's own owner re-unlock with Touch ID instead
// of retyping their passphrase (same pattern as 1Password/Bitwarden/Notes).
// Nothing security-sensitive is bypassed: the frontend still holds the real
// passphrase-derived key; this only gates whether it resurfaces the cached
// passphrase (see set_passphrase/clear_passphrase above) without a retype.
// Touch ID on macOS, Windows Hello on Windows, BiometricPrompt on Android;
// Linux and iOS get a compiling no-op.

/// Whether a local device-owner biometric is available right now. False on
/// unsupported targets and whenever nothing usable is enrolled.
#[tauri::command]
async fn biometric_available(app: tauri::AppHandle) -> bool {
    #[cfg(target_os = "macos")]
    {
        let _ = app;
        macos_biometrics::available()
    }
    #[cfg(target_os = "windows")]
    {
        let _ = app;
        tokio::task::spawn_blocking(windows_hello::available)
            .await
            .unwrap_or(false)
    }
    #[cfg(target_os = "android")]
    {
        tokio::task::spawn_blocking(move || android_biometrics::available(&app))
            .await
            .unwrap_or(false)
    }
    #[cfg(not(any(target_os = "macos", target_os = "windows", target_os = "android")))]
    {
        let _ = app;
        false
    }
}

/// Present the OS biometric prompt with `reason` as the shown text.
///
/// Returns `Ok(true)` on successful authentication, `Ok(false)` on user
/// cancel or any authentication failure (not enrolled, locked out, denied,
/// etc: all expected outcomes of a declined prompt). `Err` only if the OS
/// never answers the request at all.
#[tauri::command]
async fn biometric_authenticate(app: tauri::AppHandle, reason: String) -> Result<bool, String> {
    #[cfg(target_os = "macos")]
    {
        let _ = app;
        macos_biometrics::authenticate(reason).await
    }
    #[cfg(target_os = "windows")]
    {
        let hwnd = app
            .get_webview_window("main")
            .and_then(|w| w.hwnd().ok())
            .map(|h| h.0 as isize);
        tokio::task::spawn_blocking(move || windows_hello::authenticate(hwnd, &reason))
            .await
            .map_err(|e| format!("biometric authenticate: task join: {e}"))?
    }
    #[cfg(target_os = "android")]
    {
        tokio::task::spawn_blocking(move || android_biometrics::authenticate(&app, reason))
            .await
            .map_err(|e| format!("biometric authenticate: task join: {e}"))
    }
    #[cfg(not(any(target_os = "macos", target_os = "windows", target_os = "android")))]
    {
        let _ = (app, reason);
        Ok(false)
    }
}

/// Windows Hello through `UserConsentVerifier`. The window-bound interop call
/// parents the prompt to the app window so it opens in front of it.
#[cfg(target_os = "windows")]
mod windows_hello {
    use windows::Security::Credentials::UI::{
        UserConsentVerificationResult, UserConsentVerifier, UserConsentVerifierAvailability,
    };
    use windows::Win32::Foundation::HWND;
    use windows::Win32::System::WinRT::IUserConsentVerifierInterop;
    use windows::core::{HSTRING, factory};
    use windows_future::IAsyncOperation;

    pub(super) fn available() -> bool {
        UserConsentVerifier::CheckAvailabilityAsync()
            .and_then(|op| op.join())
            .is_ok_and(|a| a == UserConsentVerifierAvailability::Available)
    }

    pub(super) fn authenticate(hwnd: Option<isize>, reason: &str) -> Result<bool, String> {
        let message = HSTRING::from(reason);
        let op: windows::core::Result<IAsyncOperation<UserConsentVerificationResult>> = match hwnd {
            Some(h) => factory::<UserConsentVerifier, IUserConsentVerifierInterop>().and_then(
                |interop| unsafe {
                    interop.RequestVerificationForWindowAsync(HWND(h as *mut _), &message)
                },
            ),
            None => UserConsentVerifier::RequestVerificationAsync(&message),
        };
        let result = op
            .and_then(|op| op.join())
            .map_err(|e| format!("windows hello: {e}"))?;
        Ok(result == UserConsentVerificationResult::Verified)
    }
}

/// Android BiometricPrompt through the official biometric plugin. Called on a
/// blocking thread: the plugin bridge waits for the activity's reply.
#[cfg(target_os = "android")]
mod android_biometrics {
    use tauri_plugin_biometric::{AuthOptions, BiometricExt};

    pub(super) fn available(app: &tauri::AppHandle) -> bool {
        app.biometric()
            .status()
            .is_ok_and(|status| status.is_available)
    }

    pub(super) fn authenticate(app: &tauri::AppHandle, reason: String) -> bool {
        app.biometric()
            .authenticate(reason, AuthOptions::default())
            .is_ok()
    }
}

/// macOS LocalAuthentication (Touch ID) bindings via objc2. Isolated in its
/// own module so the rest of the file stays framework-agnostic.
#[cfg(target_os = "macos")]
mod macos_biometrics {
    use std::sync::Mutex;

    use block2::RcBlock;
    use objc2::rc::Retained;
    use objc2::runtime::Bool;
    use objc2_foundation::{NSError, NSString};
    use objc2_local_authentication::{LAContext, LAPolicy};

    /// Touch ID (or other biometrics) only, deliberately excludes the
    /// password/watch fallback so a declined or unavailable Touch ID never
    /// silently degrades into the macOS account-password prompt.
    const POLICY: LAPolicy = LAPolicy::DeviceOwnerAuthenticationWithBiometrics;

    pub(super) fn available() -> bool {
        let context = unsafe { LAContext::new() };
        unsafe { context.canEvaluatePolicy_error(POLICY) }.is_ok()
    }

    pub(super) async fn authenticate(reason: String) -> Result<bool, String> {
        match tokio::task::spawn_blocking(move || authenticate_blocking(&reason)).await {
            Ok(result) => result,
            Err(e) => Err(format!("biometric authenticate: task join: {}", e)),
        }
    }

    /// Runs on a blocking-pool thread: creates the context, shows the
    /// prompt, and waits synchronously for the OS reply callback. Keeping
    /// the whole exchange on one thread sidesteps `LAContext` not being
    /// `Send`, nothing objc-owned ever needs to cross an await point.
    fn authenticate_blocking(reason: &str) -> Result<bool, String> {
        let context: Retained<LAContext> = unsafe { LAContext::new() };
        let reason_ns = NSString::from_str(reason);

        let (tx, rx) = std::sync::mpsc::channel::<bool>();
        let tx = Mutex::new(Some(tx));
        let reply = RcBlock::new(move |success: Bool, _error: *mut NSError| {
            if let Some(tx) = tx.lock().unwrap().take() {
                let _ = tx.send(success.as_bool());
            }
        });

        unsafe {
            context.evaluatePolicy_localizedReason_reply(POLICY, &reason_ns, &reply);
        }

        rx.recv()
            .map_err(|_| "biometric authenticate: no response from Touch ID".to_string())
    }
}

// ---------------------------------------------------------------------------
// Temp files
// ---------------------------------------------------------------------------

/// Native open dialog for files to upload. The picks are recorded so the
/// upload commands accept them; a path the user never picked is refused.
#[tauri::command]
async fn pick_files(
    window: tauri::Window,
    reads: tauri::State<'_, paths::ReadApprovals>,
    multiple: bool,
    title: String,
) -> Result<Vec<String>, String> {
    use tauri_plugin_dialog::DialogExt;
    let dialog = window.dialog().file().set_title(title);
    #[cfg(desktop)]
    let dialog = dialog.set_parent(&window);
    let picked = if multiple {
        dialog.blocking_pick_files().unwrap_or_default()
    } else {
        dialog.blocking_pick_file().into_iter().collect()
    };
    let paths: Vec<String> = picked
        .into_iter()
        .map(|p| p.simplified().to_string())
        .collect();
    reads.approve(&paths);
    Ok(paths)
}

/// Native folder dialog for choosing a folder to back up. The pick is recorded
/// so `backup_add_folder` accepts it; a folder the user never picked is refused.
#[tauri::command]
async fn pick_backup_folder(
    window: tauri::Window,
    state: tauri::State<'_, EngineState>,
    title: String,
) -> Result<Option<String>, String> {
    #[cfg(desktop)]
    {
        use tauri_plugin_dialog::DialogExt;
        let Some(picked) = window
            .dialog()
            .file()
            .set_title(title)
            .set_parent(&window)
            .blocking_pick_folder()
        else {
            return Ok(None);
        };
        let path = PathBuf::from(picked.simplified().to_string());
        let canonical = path.canonicalize().map_err(|e| e.to_string())?;
        state.backup_picks.lock().unwrap().insert(canonical.clone());
        Ok(Some(canonical.to_string_lossy().to_string()))
    }
    #[cfg(mobile)]
    {
        let _ = (window, state, title);
        Err("Folder backup is only available in the desktop app.".into())
    }
}

/// Native save dialog. The chosen destination is recorded so the download
/// commands accept it; a path the user never picked is refused.
#[tauri::command]
async fn pick_save_path(
    window: tauri::Window,
    state: tauri::State<'_, EngineState>,
    default_name: String,
) -> Result<Option<String>, String> {
    use tauri_plugin_dialog::DialogExt;
    let mut dialog = window.dialog().file();
    #[cfg(desktop)]
    {
        dialog = dialog.set_parent(&window);
    }
    if let Some(name) = Path::new(&default_name).file_name() {
        dialog = dialog.set_file_name(name.to_string_lossy());
    }
    let Some(picked) = dialog.blocking_save_file() else {
        return Ok(None);
    };
    let path = picked.simplified().to_string();
    state.saves.approve(&path);
    Ok(Some(path))
}

#[tauri::command]
async fn remove_temp_file(path: String) -> Result<(), String> {
    let dir = std::env::temp_dir();
    if let Some(p) = paths::removable_temp_file(&dir, std::process::id(), &path)? {
        let _ = std::fs::remove_file(p);
    }
    Ok(())
}

#[cfg_attr(mobile, tauri::mobile_entry_point)]
pub fn run() {
    let builder = tauri::Builder::default();
    #[cfg(desktop)]
    let builder = builder.plugin(tauri_plugin_single_instance::init(|app, _argv, _cwd| {
        focus_main_window(app);
    }));
    let builder = builder
        .plugin(tauri_plugin_dialog::init())
        .plugin(tauri_plugin_fs::init())
        .plugin(tauri_plugin_opener::init())
        .plugin(tauri_plugin_notification::init())
        .plugin(tauri_plugin_deep_link::init());
    #[cfg(target_os = "android")]
    let builder = builder.plugin(tauri_plugin_biometric::init());
    let builder = builder
        .manage(EngineState::default())
        .invoke_handler(tauri::generate_handler![
            backup_list_folders,
            backup_add_folder,
            backup_remove_folder,
            backup_run_now,
            backup_get_schedule,
            backup_set_schedule,
            set_backup_notifications,
            photo_backup_enable,
            photo_backup_disable,
            photo_backup_options,
            photo_backup_set_options,
            pick_backup_folder,
            install_channel,
            local_upload,
            upload_file,
            sync_uploaded_file,
            download_file,
            decrypt_to_memory,
            bulk_download_zip,
            cancel_transfer,
            transfer_retry_now,
            file_sizes,
            download_space_file,
            decrypt_space_to_memory,
            delete_file,
            start_sync,
            end_session,
            stop_sync,
            sync_status,
            get_engine_status,
            keychain_set,
            keychain_get,
            keychain_delete,
            check_for_updates,
            install_update,
            pick_files,
            pick_save_path,
            remove_temp_file,
            set_autostart,
            is_autostart_enabled,
            set_passphrase,
            clear_passphrase,
            start_folder_watch,
            refresh_session,
            stop_folder_watch,
            biometric_available,
            biometric_authenticate,
        ])
        .setup(|app| {
            zcrypt_core::api::set_app_version(&app.package_info().version.to_string());
            if cfg!(target_os = "android") {
                if let Ok(dir) = app.path().app_data_dir() {
                    zcrypt_core::localdb::set_data_dir(dir);
                }
                if let Ok(dir) = app.path().app_cache_dir() {
                    zcrypt_core::engines::chunk_cache::set_cache_dir(dir);
                }
            }
            let store = app
                .path()
                .app_data_dir()
                .ok()
                .map(|d| d.join("approved-uploads.json"));
            let share_dir = if cfg!(target_os = "android") {
                app.path().app_cache_dir().ok().map(|d| d.join("shared"))
            } else {
                None
            };
            app.manage(paths::ReadApprovals::new(store, share_dir));

            #[cfg(desktop)]
            {
                // Launch-at-login support (no auto-enable, the UI toggles it).
                app.handle().plugin(
                    tauri_plugin_autostart::Builder::new()
                        .args([LAUNCHED_AT_LOGIN])
                        .build(),
                )?;
                if std::env::args().any(|a| a == LAUNCHED_AT_LOGIN)
                    && let Some(window) = app.get_webview_window("main")
                {
                    let _ = window.hide();
                }
                // Desktop-only: the updater has no Android/iOS backend. The
                // plugin reads `plugins.updater` (pubkey + endpoints) from
                // tauri.conf.json; only artifacts signed by that pubkey's
                // private key are ever installed, so the key must never rotate.
                if detect_install_channel() == InstallChannel::Direct {
                    app.handle()
                        .plugin(tauri_plugin_updater::Builder::new().build())?;
                }
            }

            // Register zcrypt:// scheme at runtime (Linux/Windows only, macOS
            // uses the .app bundle's Info.plist, and MOBILE uses the manifest
            // intent-filters). Must be `all(desktop, ...)`: a bare
            // not(target_os="macos") also matches ANDROID, where deep_link()
            // .register() is unsupported and the `?` aborts setup() → the app
            // crashes silently on launch.
            #[cfg(all(desktop, not(target_os = "macos")))]
            app.deep_link().register("zcrypt")?;

            // Handle zcrypt:// deep links (OAuth callback from browser)
            let handle = app.handle().clone();
            app.listen("deep-link://new-url", move |event: tauri::Event| {
                let payload = event.payload();
                if let Some(urls) = payload
                    .strip_prefix('"')
                    .and_then(|s: &str| s.strip_suffix('"'))
                {
                    handle_deep_link(&handle, urls);
                } else {
                    handle_deep_link(&handle, payload);
                }
            });

            if let Ok(Some(urls)) = app.deep_link().get_current() {
                for url in urls {
                    handle_deep_link(app.handle(), url.as_str());
                }
            }

            #[cfg(desktop)]
            setup_tray(app)?;
            #[cfg(desktop)]
            resume_in_background(app.handle());

            // Inactivity auto-lock, not gated to desktop; the cached
            // passphrase and warm key cache exist on every target.
            spawn_inactivity_autolock(app.handle().clone());

            Ok(())
        });
    #[cfg(desktop)]
    let builder = builder.on_window_event(keep_running_on_close);
    builder
        .build(tauri::generate_context!())
        .expect("error while building tauri application")
        .run(|_app, _event| {
            #[cfg(target_os = "macos")]
            if let tauri::RunEvent::Reopen { .. } = _event {
                focus_main_window(_app);
            }
        });
}

/// Passed by launch-at-login so the app starts in the tray, not on screen.
#[cfg(desktop)]
const LAUNCHED_AT_LOGIN: &str = "--background";

/// Closing the window hides it: backups, sync and alerts keep running from
/// the tray (menu bar on macOS). Quit from the tray menu ends the app. The
/// first time, a notification says where it went.
#[cfg(desktop)]
fn keep_running_on_close(window: &tauri::Window, event: &tauri::WindowEvent) {
    let tauri::WindowEvent::CloseRequested { api, .. } = event else {
        return;
    };
    if window.label() != "main" {
        return;
    }
    api.prevent_close();
    let _ = window.hide();
    let app = window.app_handle();
    let Ok(dir) = app.path().app_data_dir() else {
        return;
    };
    let marker = dir.join("tray-hint-shown");
    if marker.exists() {
        return;
    }
    let _ = std::fs::create_dir_all(&dir);
    let _ = std::fs::write(&marker, b"");
    use tauri_plugin_notification::NotificationExt;
    let place = if cfg!(target_os = "macos") {
        "menu bar"
    } else {
        "system tray"
    };
    let _ = app
        .notification()
        .builder()
        .title("zcrypt is still running")
        .body(format!(
            "Backups and alerts keep going. Open or quit zcrypt from its icon in the {place}."
        ))
        .show();
}

/// System tray: Open zcrypt / Sync now / Quit.
///
/// The `app.trayIcon` config in tauri.conf.json creates the tray icon itself
/// (id "main"); we attach the menu to it, falling back to building one if the
/// config-created tray is unavailable. Desktop-only, the tray/menu APIs don't
/// exist in mobile Tauri.
#[cfg(desktop)]
fn setup_tray(app: &mut tauri::App) -> Result<(), Box<dyn std::error::Error>> {
    let open = MenuItemBuilder::with_id("open", "Open zcrypt").build(app)?;
    let sync_now = MenuItemBuilder::with_id("sync-now", "Sync now").build(app)?;
    let quit = MenuItemBuilder::with_id("quit", "Quit zcrypt").build(app)?;
    let menu = MenuBuilder::new(app)
        .item(&open)
        .item(&sync_now)
        .separator()
        .item(&quit)
        .build()?;

    if let Some(tray) = app.tray_by_id("main") {
        tray.set_menu(Some(menu))?;
    } else {
        let mut builder = TrayIconBuilder::with_id("main")
            .menu(&menu)
            .tooltip("zcrypt");
        if let Some(icon) = app.default_window_icon() {
            builder = builder.icon(icon.clone());
        }
        builder.build(app)?;
    }

    // Menu events are app-global in Tauri v2; this also receives tray menu clicks.
    app.on_menu_event(|app, event| match event.id().as_ref() {
        "open" => focus_main_window(app),
        "sync-now" => {
            let _ = app.emit("zcrypt://sync-now", ());
        }
        "quit" => app.exit(0),
        _ => {}
    });

    Ok(())
}

const OAUTH_CALLBACK_EVENT: &str = "zcrypt://oauth-callback";

#[derive(serde::Serialize, Clone, Debug, PartialEq, Eq)]
struct OAuthCallback {
    session: String,
}

/// Parse a `zcrypt://oauth/callback?session=...` deep link. Only that exact
/// target is accepted, and only the session id is forwarded: tokens never
/// travel through a URL any other app on the machine can open, the webview
/// redeems them itself via the verifier-bound desktop-poll.
fn parse_oauth_callback(raw: &str) -> Option<OAuthCallback> {
    let url = url::Url::parse(raw.trim_matches(|c| c == '[' || c == ']' || c == '"')).ok()?;
    if url.scheme() != "zcrypt" || url.host_str() != Some("oauth") || url.path() != "/callback" {
        return None;
    }
    let session = url
        .query_pairs()
        .find(|(k, _)| k == "session" || k == "state")
        .map(|(_, v)| v.into_owned())?;
    let valid =
        (1..=128).contains(&session.len()) && session.chars().all(|c| c.is_ascii_hexdigit());
    valid.then_some(OAuthCallback { session })
}

#[derive(Debug, PartialEq, Eq)]
enum DeepLinkAction {
    OAuth(OAuthCallback),
    FocusWindow,
    Ignore,
}

/// Decide what a `zcrypt://` link asks for. The OAuth callback is strict; every
/// other zcrypt target (the browser's `zcrypt://open`) just brings the app forward
/// and carries no data. A malformed OAuth link is dropped, never treated as "open".
fn classify_deep_link(raw: &str) -> DeepLinkAction {
    if let Some(payload) = parse_oauth_callback(raw) {
        return DeepLinkAction::OAuth(payload);
    }
    let Ok(url) = url::Url::parse(raw.trim_matches(|c| c == '[' || c == ']' || c == '"')) else {
        return DeepLinkAction::Ignore;
    };
    if url.scheme() != "zcrypt" || url.host_str() == Some("oauth") {
        return DeepLinkAction::Ignore;
    }
    DeepLinkAction::FocusWindow
}

#[cfg(desktop)]
fn focus_main_window(app: &tauri::AppHandle) {
    if let Some(window) = app.get_webview_window("main") {
        let _ = window.unminimize();
        let _ = window.show();
        let _ = window.set_focus();
    }
}

#[cfg(not(desktop))]
fn focus_main_window(_app: &tauri::AppHandle) {}

fn handle_deep_link(app: &tauri::AppHandle, raw: &str) {
    match classify_deep_link(raw) {
        DeepLinkAction::OAuth(payload) => {
            let _ = app.emit_to("main", OAUTH_CALLBACK_EVENT, payload);
        }
        DeepLinkAction::FocusWindow => focus_main_window(app),
        DeepLinkAction::Ignore => {}
    }
}

#[cfg(test)]
mod deep_link_tests {
    use super::*;

    #[test]
    fn accepts_only_the_oauth_callback_with_a_hex_session() {
        let ok = parse_oauth_callback("zcrypt://oauth/callback?session=ab12");
        assert_eq!(
            ok,
            Some(OAuthCallback {
                session: "ab12".into()
            })
        );
        assert!(parse_oauth_callback("\"zcrypt://oauth/callback?session=ab12\"").is_some());
        assert!(parse_oauth_callback("zcrypt://oauth/callback?session=a');alert(1);//").is_none());
        assert!(parse_oauth_callback("zcrypt://oauth/other?session=ab12").is_none());
        assert!(parse_oauth_callback("zcrypt://evil/callback?session=ab12").is_none());
        assert!(parse_oauth_callback("https://oauth/callback?session=ab12").is_none());
        assert!(parse_oauth_callback("zcrypt://oauth/callback").is_none());
    }

    #[test]
    fn open_links_focus_the_window_and_oauth_stays_strict() {
        assert_eq!(
            classify_deep_link("zcrypt://open"),
            DeepLinkAction::FocusWindow
        );
        assert_eq!(
            classify_deep_link("\"zcrypt://open/\""),
            DeepLinkAction::FocusWindow
        );
        assert_eq!(
            classify_deep_link("zcrypt://anything/else?x=1"),
            DeepLinkAction::FocusWindow
        );
        assert!(matches!(
            classify_deep_link("zcrypt://oauth/callback?session=ab12"),
            DeepLinkAction::OAuth(_)
        ));
        assert_eq!(
            classify_deep_link("zcrypt://oauth/callback?session=zz"),
            DeepLinkAction::Ignore
        );
        assert_eq!(
            classify_deep_link("zcrypt://oauth/other"),
            DeepLinkAction::Ignore
        );
        assert_eq!(classify_deep_link("https://open"), DeepLinkAction::Ignore);
        assert_eq!(classify_deep_link("not a url"), DeepLinkAction::Ignore);
    }
}

#[cfg(test)]
mod origin_tests {
    use super::*;
    use zcrypt_core::types::Platform;

    #[test]
    fn pins_the_api_origin() {
        let pin = Some("https://backend.zcrypt.cloud");
        assert!(api_origin_matches("https://backend.zcrypt.cloud", pin));
        assert!(api_origin_matches("https://backend.zcrypt.cloud/", pin));
        assert!(!api_origin_matches("https://evil.example", pin));
        assert!(!api_origin_matches("http://backend.zcrypt.cloud", pin));
        assert!(!api_origin_matches("https://backend.zcrypt.cloud/x", pin));
        assert!(api_origin_matches("http://localhost:8080", None));
        assert!(!api_origin_matches("https://evil.example", None));
    }

    #[test]
    fn keychain_allowlist() {
        assert!(keychain_key_allowed("vault.passphrase"));
        assert!(keychain_key_allowed("platform.github.token"));
        assert!(keychain_key_allowed("platform.telegram.account"));
        for p in Platform::ALL {
            let token = keychain_platform_key(p.as_str(), KEYCHAIN_TOKEN_FIELD);
            let account = keychain_platform_key(p.as_str(), KEYCHAIN_ACCOUNT_FIELD);
            assert_eq!(token, format!("platform.{}.token", p.as_str()));
            assert_eq!(account, format!("platform.{}.account", p.as_str()));
            assert!(keychain_key_allowed(&token));
            assert!(keychain_key_allowed(&account));
        }
        assert!(!keychain_key_allowed("auth.access"));
        assert!(!keychain_key_allowed("platform..token"));
        assert!(!keychain_key_allowed("platform.a.b.token"));
        assert!(!keychain_key_allowed("anything"));
    }
}

#[cfg(test)]
mod install_channel_tests {
    use super::*;

    #[test]
    #[cfg(not(windows))]
    fn defaults_to_direct_off_windows() {
        assert_eq!(detect_install_channel(), InstallChannel::Direct);
        assert_eq!(install_channel(), "direct");
    }

    #[test]
    fn package_status_decides_the_channel() {
        assert_eq!(channel_from_package_status(122), InstallChannel::Store);
        assert_eq!(channel_from_package_status(0), InstallChannel::Store);
        assert_eq!(channel_from_package_status(15700), InstallChannel::Direct);
        assert_eq!(channel_from_package_status(5), InstallChannel::Direct);
    }

    #[test]
    fn channel_names_match_the_frontend() {
        assert_eq!(InstallChannel::Store.as_str(), "store");
        assert_eq!(InstallChannel::Direct.as_str(), "direct");
    }
}

#[cfg(test)]
mod transfer_retry_tests {
    use super::*;

    #[tokio::test]
    async fn retry_now_wakes_a_sleeping_transfer() {
        let reach = zcrypt_core::reach::shared();
        let before = reach.generation();
        transfer_retry_now();
        assert!(reach.generation() > before);
        reach
            .sleep_or_wake(
                std::time::Duration::from_secs(30),
                before,
                &CancelToken::new(),
            )
            .await;
    }
}
