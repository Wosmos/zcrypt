package index

const schemaSQL = `
CREATE TABLE IF NOT EXISTS schema_migrations (
	version    INTEGER PRIMARY KEY,
	applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS users (
	id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	email          TEXT NOT NULL UNIQUE,
	username       TEXT NOT NULL UNIQUE,
	password_hash  TEXT NOT NULL,
	email_verified BOOLEAN NOT NULL DEFAULT FALSE,
	totp_secret    TEXT NOT NULL DEFAULT '',
	totp_enabled   BOOLEAN NOT NULL DEFAULT FALSE,
	role                TEXT NOT NULL DEFAULT 'user' CHECK (role IN ('user', 'admin')),
	storage_quota_bytes BIGINT DEFAULT NULL,
	created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_users_email ON users(email);
CREATE INDEX IF NOT EXISTS idx_users_role ON users(role);

CREATE TABLE IF NOT EXISTS refresh_tokens (
	id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	user_id    UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	token_hash TEXT NOT NULL UNIQUE,
	expires_at TIMESTAMPTZ NOT NULL,
	created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_refresh_tokens_user ON refresh_tokens(user_id);
CREATE INDEX IF NOT EXISTS idx_refresh_tokens_hash ON refresh_tokens(token_hash);

CREATE TABLE IF NOT EXISTS email_tokens (
	id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	user_id    UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	token_hash TEXT NOT NULL UNIQUE,
	kind       TEXT NOT NULL CHECK (kind IN ('verify', 'reset', 'magic_link')),
	expires_at TIMESTAMPTZ NOT NULL,
	created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_email_tokens_hash ON email_tokens(token_hash);

CREATE TABLE IF NOT EXISTS files (
	id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	user_id         UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	original_name   TEXT NOT NULL,
	original_size   BIGINT NOT NULL,
	compressed_size BIGINT NOT NULL DEFAULT 0,
	encrypted_size  BIGINT NOT NULL DEFAULT 0,
	chunk_count     INTEGER NOT NULL DEFAULT 0,
	sha256          TEXT NOT NULL,
	salt            BYTEA NOT NULL,
	iv              BYTEA NOT NULL DEFAULT '',
	wrapped_cek     TEXT NOT NULL DEFAULT '',
	status          TEXT NOT NULL DEFAULT 'complete' CHECK (status IN ('uploading', 'complete')),
	created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_files_user ON files(user_id);
CREATE INDEX IF NOT EXISTS idx_files_user_name ON files(user_id, original_name);

CREATE TABLE IF NOT EXISTS chunks (
	chunk_id    UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	file_id     UUID NOT NULL REFERENCES files(id) ON DELETE CASCADE,
	user_id     UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	idx         INTEGER NOT NULL,
	size        BIGINT NOT NULL,
	sha256      TEXT NOT NULL,
	platform    TEXT NOT NULL,
	account     TEXT NOT NULL DEFAULT '',
	repo        TEXT NOT NULL,
	remote_path TEXT NOT NULL DEFAULT '',
	compressed  BOOLEAN NOT NULL DEFAULT FALSE
);

CREATE INDEX IF NOT EXISTS idx_chunks_file ON chunks(file_id);
CREATE INDEX IF NOT EXISTS idx_chunks_user ON chunks(user_id);

-- Sizes granted to presigned (direct-to-platform) chunks that are not confirmed
-- yet, so they count against the file's declared size before they land.
CREATE TABLE IF NOT EXISTS chunk_reservations (
	file_id UUID NOT NULL REFERENCES files(id) ON DELETE CASCADE,
	idx     INTEGER NOT NULL,
	size    BIGINT NOT NULL,
	PRIMARY KEY (file_id, idx)
);

CREATE TABLE IF NOT EXISTS repos (
	id         TEXT PRIMARY KEY,
	user_id    UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	platform   TEXT NOT NULL,
	account    TEXT NOT NULL DEFAULT '',
	name       TEXT NOT NULL,
	url        TEXT NOT NULL DEFAULT '',
	used_bytes BIGINT NOT NULL DEFAULT 0,
	max_bytes  BIGINT NOT NULL,
	active     BOOLEAN NOT NULL DEFAULT TRUE
);

CREATE INDEX IF NOT EXISTS idx_repos_platform ON repos(platform);
CREATE INDEX IF NOT EXISTS idx_repos_user ON repos(user_id);

-- user_id is nullable and detached from the user cascade (SET NULL): queued
-- platform deletions must survive account deletion, or every chunk the user
-- ever stored orphans on the platforms the moment the users row goes away.
CREATE TABLE IF NOT EXISTS pending_deletions (
	id          BIGSERIAL PRIMARY KEY,
	user_id     UUID REFERENCES users(id) ON DELETE SET NULL,
	platform    TEXT NOT NULL,
	account     TEXT NOT NULL DEFAULT '',
	repo        TEXT NOT NULL,
	remote_path TEXT NOT NULL,
	created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	attempts    INTEGER NOT NULL DEFAULT 0,
	last_error  TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_pending_deletions_user ON pending_deletions(user_id);
CREATE INDEX IF NOT EXISTS idx_pending_deletions_cleanup ON pending_deletions(attempts, created_at);

CREATE TABLE IF NOT EXISTS platform_tokens (
	id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	user_id         UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	platform        TEXT NOT NULL CHECK (platform IN ('github', 'gitlab', 'huggingface', 'telegram')),
	username        TEXT NOT NULL DEFAULT '',
	token_encrypted BYTEA NOT NULL,
	token_nonce     BYTEA NOT NULL,
	is_global       BOOLEAN NOT NULL DEFAULT FALSE,
	created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	UNIQUE (user_id, platform, username)
);

CREATE INDEX IF NOT EXISTS idx_platform_tokens_user ON platform_tokens(user_id);
CREATE INDEX IF NOT EXISTS idx_platform_tokens_user_platform ON platform_tokens(user_id, platform);

CREATE TABLE IF NOT EXISTS system_settings (
	key        TEXT PRIMARY KEY,
	value      TEXT NOT NULL,
	updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- Additional indexes for performance
CREATE INDEX IF NOT EXISTS idx_repos_user_platform_active ON repos(user_id, platform, account) WHERE active = TRUE;
CREATE INDEX IF NOT EXISTS idx_chunks_file_pending ON chunks(file_id) WHERE remote_path = '';
CREATE INDEX IF NOT EXISTS idx_refresh_tokens_expires ON refresh_tokens(expires_at);

-- File listing hot path: WHERE user_id=$1 AND status='complete' ORDER BY created_at DESC.
-- This partial composite serves the exact filter and the sort in a single index-ordered scan,
-- so the list is an O(log n) seek + O(limit) read with no separate sort step.
-- (The pg_trgm extension + trigram index for ILIKE search are applied best-effort in db.go,
--  outside this boot-critical batch, since CREATE EXTENSION can fail on restricted DB roles.)
CREATE INDEX IF NOT EXISTS idx_files_user_created_complete ON files(user_id, created_at DESC) WHERE status = 'complete';

-- OAuth linked accounts
CREATE TABLE IF NOT EXISTS oauth_providers (
	id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	user_id         UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	provider        TEXT NOT NULL CHECK (provider IN ('google', 'github')),
	provider_id     TEXT NOT NULL,
	provider_email  TEXT NOT NULL DEFAULT '',
	created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	UNIQUE (provider, provider_id)
);

CREATE INDEX IF NOT EXISTS idx_oauth_providers_user ON oauth_providers(user_id);
CREATE INDEX IF NOT EXISTS idx_oauth_providers_lookup ON oauth_providers(provider, provider_id);

-- Audit events
CREATE TABLE IF NOT EXISTS audit_events (
	id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	user_id    UUID REFERENCES users(id) ON DELETE SET NULL,
	event_type TEXT NOT NULL,
	ip         TEXT NOT NULL DEFAULT '',
	user_agent TEXT NOT NULL DEFAULT '',
	metadata   JSONB NOT NULL DEFAULT '{}',
	created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_audit_events_user ON audit_events(user_id);
CREATE INDEX IF NOT EXISTS idx_audit_events_type ON audit_events(event_type);
CREATE INDEX IF NOT EXISTS idx_audit_events_time ON audit_events(created_at DESC);

-- Tamper-evident audit log: each event carries a monotonic seq and a hash that
-- chains the previous event's hash (hash = sha256(prev_hash || canonical fields)).
-- Editing or deleting any row breaks the chain from that point on, which a verify
-- sweep detects, so even someone with DB write access can't silently rewrite
-- history. Inserts serialize on an advisory lock (see InsertAuditEvent) to keep
-- the chain linear. Pre-existing rows are backfilled a seq for stable ordering
-- but keep an empty hash (legacy, pre-chain, not retroactively verifiable).
-- The audit log must be immutable and outlive the users it references. The
-- original FK used ON DELETE SET NULL, so deleting a user REWROTE user_id on
-- their audit rows: which both destroys accountability AND (now that user_id
-- is hashed) silently breaks the tamper-evidence chain for a legitimate reason.
-- Drop the FK: audit rows retain the actor id verbatim even after the user row
-- is gone. (user_id is a UUID, not PII; retaining it is the point of an audit log.)
ALTER TABLE audit_events DROP CONSTRAINT IF EXISTS audit_events_user_id_fkey;
ALTER TABLE audit_events ADD COLUMN IF NOT EXISTS seq BIGINT;
ALTER TABLE audit_events ADD COLUMN IF NOT EXISTS prev_hash TEXT NOT NULL DEFAULT '';
ALTER TABLE audit_events ADD COLUMN IF NOT EXISTS hash TEXT NOT NULL DEFAULT '';
UPDATE audit_events a SET seq = o.rn FROM (
	SELECT id, row_number() OVER (ORDER BY created_at, id) AS rn FROM audit_events WHERE seq IS NULL
) o WHERE a.id = o.id AND a.seq IS NULL;
CREATE UNIQUE INDEX IF NOT EXISTS uq_audit_events_seq ON audit_events(seq);

-- Upload sessions for chunked client-side encrypted uploads
CREATE TABLE IF NOT EXISTS upload_sessions (
	id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	user_id         UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	file_id         UUID NOT NULL,
	filename        TEXT NOT NULL,
	original_size   BIGINT NOT NULL,
	salt            BYTEA NOT NULL,
	sha256          TEXT NOT NULL,
	chunk_count     INTEGER NOT NULL,
	platform        TEXT NOT NULL,
	account         TEXT NOT NULL DEFAULT '',
	repo_id         TEXT NOT NULL,
	repo_url        TEXT NOT NULL,
	-- Plaintext chunk size the client is slicing with, so a cross-device resume
	-- can rebuild identical chunk boundaries. 0 = unknown (legacy client).
	chunk_size      BIGINT NOT NULL DEFAULT 0,
	uploaded_chunks INTEGER NOT NULL DEFAULT 0,
	status          TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'complete', 'cancelled')),
	created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	-- Incomplete uploads are kept for 7 days so an interrupted multi-GB upload
	-- stays resumable, instead of evaporating overnight.
	expires_at      TIMESTAMPTZ NOT NULL DEFAULT NOW() + INTERVAL '7 days'
);

CREATE INDEX IF NOT EXISTS idx_upload_sessions_user ON upload_sessions(user_id);
CREATE INDEX IF NOT EXISTS idx_upload_sessions_expires ON upload_sessions(expires_at);

-- Migrations for existing databases: add columns that may be missing
ALTER TABLE users ADD COLUMN IF NOT EXISTS storage_quota_bytes BIGINT DEFAULT NULL;
ALTER TABLE users ADD COLUMN IF NOT EXISTS plan TEXT NOT NULL DEFAULT 'free';
ALTER TABLE chunks ADD COLUMN IF NOT EXISTS compressed BOOLEAN NOT NULL DEFAULT FALSE;

-- Sync attempt counter: lets the sync worker stop retrying a permanently-broken
-- chunk (e.g. its staging file is gone) instead of looping on it forever.
ALTER TABLE chunks ADD COLUMN IF NOT EXISTS sync_attempts INTEGER NOT NULL DEFAULT 0;

-- Planned remote path: the disguised path the sync worker WILL upload a chunk to,
-- recorded BEFORE the upload call. remote_path is only set AFTER a successful
-- upload (it doubles as the "synced" sentinel), so without this a crash between
-- adapter.Upload succeeding and the remote_path write would strand the blob on the
-- platform with no DB record of its (random) path, a permanent, untrackable
-- orphan. With planned_remote_path persisted first, deletion can always locate the
-- blob via COALESCE(NULLIF(remote_path,''), planned_remote_path), so a crash-window
-- blob is still cleaned up on purge. Deleting a planned-but-never-uploaded path is
-- a harmless no-op (adapters treat a missing blob as a successful delete).
ALTER TABLE chunks ADD COLUMN IF NOT EXISTS planned_remote_path TEXT NOT NULL DEFAULT '';

-- Commit durability. TRUE means the chunk's object is CONFIRMED retrievable on the
-- platform. Defaults TRUE because every write path EXCEPT HuggingFace's deferred
-- LFS commit is durable the instant adapter.Upload succeeds. HuggingFace direct
-- uploads insert committed=FALSE at confirm time: the LFS blob exists but there is
-- no tree pointer yet, so a read 404s. The sync worker's reconcile pass then
-- commits those blobs and flips committed=TRUE ONLY after verifying the path is
-- actually present in the repo tree. This closes the silent-data-loss window where
-- remote_path (the old "synced" sentinel) was set before any commit, leaving bytes
-- in LFS with no retrievable pointer, recorded in the DB as durable.
ALTER TABLE chunks ADD COLUMN IF NOT EXISTS committed BOOLEAN NOT NULL DEFAULT TRUE;

-- The reconcile worker's work-list: already-uploaded chunks awaiting a verified commit.
CREATE INDEX IF NOT EXISTS idx_chunks_uncommitted ON chunks(committed) WHERE committed = FALSE;

-- Drop the standalone status index: 'status' has only two values ('uploading','complete'),
-- so it is too low-cardinality to help. The file-list query is fully served by the partial
-- composite idx_files_user_created_complete above.
DROP INDEX IF EXISTS idx_files_status;

-- Envelope encryption: per-file Content Encryption Key, wrapped (encrypted) with
-- the passphrase-derived key, base64-encoded. Empty for legacy files encrypted
-- directly with the passphrase-derived key.
ALTER TABLE files ADD COLUMN IF NOT EXISTS wrapped_cek TEXT NOT NULL DEFAULT '';

-- Content-hash scheme discriminator. 'plain' = files.sha256 is SHA-256 of the
-- PLAINTEXT (legacy: lets anyone with DB access confirm a user stores a known
-- file: the confirmation-of-file leak). 'hmac_v1' = a per-user keyed MAC
-- (HMAC-SHA256 under a passphrase-derived key) the client computes; it stays
-- deterministic per (user, passphrase, content) so single-user dedup/resume
-- still matches on sha256+size, but a passphrase-less DB attacker cannot compute
-- it for a known file. DEFAULT 'plain' labels every existing row as legacy with
-- no backfill (the server is zero-knowledge and cannot recompute old hashes).
-- Values are intentionally unconstrained so a future hmac_v2 needs no migration.
ALTER TABLE files ADD COLUMN IF NOT EXISTS sha256_scheme TEXT NOT NULL DEFAULT 'plain';
ALTER TABLE upload_sessions ADD COLUMN IF NOT EXISTS sha256_scheme TEXT NOT NULL DEFAULT 'plain';

-- Migrate email_tokens kind constraint for magic links
ALTER TABLE email_tokens DROP CONSTRAINT IF EXISTS email_tokens_kind_check;
ALTER TABLE email_tokens ADD CONSTRAINT email_tokens_kind_check
	CHECK (kind IN ('verify', 'reset', 'magic_link'));

-- Keep incomplete uploads resumable for 7 days (was 24h) so an interrupted
-- large upload isn't auto-deleted overnight. Applies to newly-created sessions.
ALTER TABLE upload_sessions ALTER COLUMN expires_at SET DEFAULT NOW() + INTERVAL '7 days';

-- Migrate platform_tokens platform constraint to allow telegram
ALTER TABLE platform_tokens DROP CONSTRAINT IF EXISTS platform_tokens_platform_check;
ALTER TABLE platform_tokens ADD CONSTRAINT platform_tokens_platform_check
	CHECK (platform IN ('github', 'gitlab', 'huggingface', 'telegram'));

-- Server-authoritative upload resume: persist the client's plaintext chunk size
-- on the session so a resume from any device slices the file identically.
ALTER TABLE upload_sessions ADD COLUMN IF NOT EXISTS chunk_size BIGINT NOT NULL DEFAULT 0;

-- Zero-knowledge file names: the client-encrypted (base64) name, mirrored onto
-- the session so a cross-device resume and the "unfinished uploads" UI carry it.
-- files.encrypted_name already exists (see the folders/files name-encryption
-- column). '' = legacy plaintext-name upload (original_name/filename populated).
ALTER TABLE upload_sessions ADD COLUMN IF NOT EXISTS encrypted_name TEXT NOT NULL DEFAULT '';

-- byos-direct upload mode: 'relay' (default: bytes transit the server, which
-- stages + pushes to the platform) or 'byos-direct' (the client pushes chunks to
-- the user's OWN platform with the user's OWN token and only confirms metadata;
-- bytes never touch the server). Persisted so a cross-device resume keeps the
-- same data plane. The shared managed-pool token is never used for byos-direct.
ALTER TABLE upload_sessions ADD COLUMN IF NOT EXISTS mode TEXT NOT NULL DEFAULT 'relay';

-- Transfer allowance reservation: the declared bytes a relay session promised
-- to send through the server (0 for presigned and byos-direct sessions). The
-- unsent remainder counts against the user's daily and monthly windows.
ALTER TABLE upload_sessions ADD COLUMN IF NOT EXISTS relay_reserve BIGINT NOT NULL DEFAULT 0;
-- When the session last stored a chunk. Its relay_reserve only holds allowance
-- while it is this recent, so an abandoned upload stops blocking new ones after
-- a day instead of for the 7 days it stays resumable.
ALTER TABLE upload_sessions ADD COLUMN IF NOT EXISTS last_active_at TIMESTAMPTZ NOT NULL DEFAULT NOW();

-- Cross-device sync feed. Every mutation to a user's files (added / updated /
-- deleted / moved / renamed) stamps the file with a per-user monotonic revision
-- so any device can pull just what changed via GET /api/changes?since=<rev> and
-- a live SSE "file" event carries the same {op, file_id, rev}. files.rev starts
-- at 0 (never handed out as a cursor value: the first real change is >= 1).
ALTER TABLE files ADD COLUMN IF NOT EXISTS rev BIGINT NOT NULL DEFAULT 0;
ALTER TABLE files ADD COLUMN IF NOT EXISTS updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW();
CREATE INDEX IF NOT EXISTS idx_files_user_rev ON files(user_id, rev);

-- Per-user monotonic change counter backing files.rev. One row per user; the
-- counter is bumped and read in a single UPDATE ... RETURNING so concurrent
-- mutations from multiple devices never hand out the same rev.
CREATE TABLE IF NOT EXISTS user_change_seq (
	user_id UUID PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
	seq     BIGINT NOT NULL DEFAULT 0
);

-- pending_deletions must survive account deletion (queued platform deletions are
-- the ONLY remaining reference to the user's remote chunks once the users row is
-- gone). Replace the ON DELETE CASCADE FK with ON DELETE SET NULL and drop the
-- NOT NULL so orphaned queue items (and send-transfer deletions, which have no
-- user) are representable. Same drop-and-recreate pattern as the CHECK
-- constraints above; both statements are no-op-safe on an already-migrated DB.
ALTER TABLE pending_deletions DROP CONSTRAINT IF EXISTS pending_deletions_user_id_fkey;
ALTER TABLE pending_deletions ADD CONSTRAINT pending_deletions_user_id_fkey
	FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE SET NULL;
ALTER TABLE pending_deletions ALTER COLUMN user_id DROP NOT NULL;

-- Refresh token client binding (IP + User-Agent)
ALTER TABLE refresh_tokens ADD COLUMN IF NOT EXISTS ip TEXT NOT NULL DEFAULT '';
ALTER TABLE refresh_tokens ADD COLUMN IF NOT EXISTS user_agent TEXT NOT NULL DEFAULT '';

-- Token version for JWT revocation
ALTER TABLE users ADD COLUMN IF NOT EXISTS token_version INTEGER NOT NULL DEFAULT 0;

-- Editable profile. Kept separate from the username, which is an identity
-- handle that public-key lookup resolves by (see key_queries.go) and is
-- therefore immutable. avatar_url holds a small self-contained data: URI, so
-- avatars need no object storage and no extra request to render.
ALTER TABLE users ADD COLUMN IF NOT EXISTS display_name TEXT NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN IF NOT EXISTS avatar_url TEXT NOT NULL DEFAULT '';

-- When the user finished (or deliberately skipped) onboarding. NULL means they
-- have never seen it. This has to live on the server, not in localStorage:
-- onboarding is the only screen that explains what zcrypt is, so "show it once"
-- must mean once per person, not once per browser.
--
-- It also has to be its own column rather than being inferred from connected
-- storage. A shared global token makes every platform report connected, so
-- every new account looked finished and nobody ever saw the screen.
ALTER TABLE users ADD COLUMN IF NOT EXISTS onboarded_at TIMESTAMPTZ DEFAULT NULL;

-- Existing accounts are treated as already onboarded. They have been using the
-- product for months; showing them a welcome screen now would be absurd.
UPDATE users SET onboarded_at = created_at WHERE onboarded_at IS NULL;

-- TOTP replay protection: the last accepted time-step counter (RFC 6238 §5.2).
-- A code is one-time-use: verification only succeeds if its counter is
-- strictly greater than this value.
ALTER TABLE users ADD COLUMN IF NOT EXISTS totp_last_counter BIGINT NOT NULL DEFAULT 0;

-- One-time 2FA recovery codes. Only the sha256 hash is stored; the plaintext is
-- shown to the user once at enable/regenerate. A code is consumed by setting
-- used_at, so it can never be replayed. Rows are cleared when 2FA is disabled.
CREATE TABLE IF NOT EXISTS totp_backup_codes (
	id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	user_id    UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	code_hash  TEXT NOT NULL,
	used_at    TIMESTAMPTZ,
	created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_totp_backup_codes_user ON totp_backup_codes(user_id);
CREATE UNIQUE INDEX IF NOT EXISTS uq_totp_backup_codes_user_hash ON totp_backup_codes(user_id, code_hash);

-- User feedback
CREATE TABLE IF NOT EXISTS feedback (
	id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	user_id    UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	rating     INTEGER NOT NULL CHECK (rating >= 1 AND rating <= 5),
	message    TEXT NOT NULL DEFAULT '',
	context    TEXT NOT NULL DEFAULT '',
	created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_feedback_user ON feedback(user_id);
CREATE INDEX IF NOT EXISTS idx_feedback_time ON feedback(created_at DESC);

-- In-app bug reports (user optional so signed-out failures can still be filed)
CREATE TABLE IF NOT EXISTS bug_reports (
	id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	user_id     UUID REFERENCES users(id) ON DELETE SET NULL,
	description TEXT NOT NULL,
	screenshot  BYTEA,
	app_version TEXT NOT NULL DEFAULT '',
	platform    TEXT NOT NULL DEFAULT '',
	route       TEXT NOT NULL DEFAULT '',
	user_agent  TEXT NOT NULL DEFAULT '',
	status      TEXT NOT NULL DEFAULT 'open',
	created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_bug_reports_status_time ON bug_reports(status, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_bug_reports_time ON bug_reports(created_at DESC);

-- Public feedback page: what kind of message it is and an optional reply address
ALTER TABLE bug_reports ADD COLUMN IF NOT EXISTS kind TEXT NOT NULL DEFAULT 'bug';
ALTER TABLE bug_reports ADD COLUMN IF NOT EXISTS contact_email TEXT NOT NULL DEFAULT '';
ALTER TABLE bug_reports DROP CONSTRAINT IF EXISTS bug_reports_kind_check;
ALTER TABLE bug_reports ADD CONSTRAINT bug_reports_kind_check
	CHECK (kind IN ('bug', 'idea', 'left', 'other'));

-- Admin reply to a report, and when the reporter saw it
ALTER TABLE bug_reports ADD COLUMN IF NOT EXISTS admin_reply TEXT NOT NULL DEFAULT '';
ALTER TABLE bug_reports ADD COLUMN IF NOT EXISTS replied_at TIMESTAMPTZ;
ALTER TABLE bug_reports ADD COLUMN IF NOT EXISTS reply_seen_at TIMESTAMPTZ;
CREATE INDEX IF NOT EXISTS idx_bug_reports_user_replied ON bug_reports(user_id, replied_at DESC) WHERE replied_at IS NOT NULL;

-- In-app reviews; one per user, shown on the landing page once approved
CREATE TABLE IF NOT EXISTS reviews (
	id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	user_id      UUID NOT NULL UNIQUE REFERENCES users(id) ON DELETE CASCADE,
	rating       INT NOT NULL CHECK (rating BETWEEN 1 AND 5),
	quote        TEXT NOT NULL,
	display_name TEXT NOT NULL,
	public_ok    BOOLEAN NOT NULL DEFAULT FALSE,
	status       TEXT NOT NULL DEFAULT 'pending',
	created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	updated_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_reviews_status_time ON reviews(status, updated_at DESC);

-- File sharing via public links
CREATE TABLE IF NOT EXISTS shares (
	id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	file_id         UUID NOT NULL REFERENCES files(id) ON DELETE CASCADE,
	user_id         UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	token           TEXT NOT NULL UNIQUE,
	password_hash   TEXT NOT NULL DEFAULT '',
	wrapped_cek     TEXT NOT NULL DEFAULT '',
	expires_at      TIMESTAMPTZ,
	max_downloads   INTEGER NOT NULL DEFAULT 0,
	download_count  INTEGER NOT NULL DEFAULT 0,
	revoked         BOOLEAN NOT NULL DEFAULT FALSE,
	created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_shares_token ON shares(token);
CREATE INDEX IF NOT EXISTS idx_shares_user ON shares(user_id);
CREATE INDEX IF NOT EXISTS idx_shares_file ON shares(file_id);

-- Envelope-encryption: the file's CEK wrapped under the share's random key
-- (the key itself travels only in the share URL fragment, never to the server).
ALTER TABLE shares ADD COLUMN IF NOT EXISTS wrapped_cek TEXT NOT NULL DEFAULT '';

-- The file name sealed (enc1:) under the share's link key, so a recipient can
-- save the file under its real name. Opaque to the server; '' on older links.
ALTER TABLE shares ADD COLUMN IF NOT EXISTS enc_name TEXT NOT NULL DEFAULT '';

-- Anonymous encrypted file sharing (zcrypt Send)
CREATE TABLE IF NOT EXISTS send_transfers (
	id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	token           TEXT NOT NULL UNIQUE,
	original_name   TEXT NOT NULL,
	original_size   BIGINT NOT NULL,
	encrypted_size  BIGINT NOT NULL DEFAULT 0,
	chunk_count     INTEGER NOT NULL,
	sha256          TEXT NOT NULL DEFAULT '',
	salt            BYTEA NOT NULL DEFAULT '',
	status          TEXT NOT NULL DEFAULT 'uploading' CHECK (status IN ('uploading', 'complete', 'expired')),
	burn_after_read BOOLEAN NOT NULL DEFAULT FALSE,
	max_downloads   INTEGER NOT NULL DEFAULT 0,
	download_count  INTEGER NOT NULL DEFAULT 0,
	expires_at      TIMESTAMPTZ NOT NULL,
	sender_ip       TEXT NOT NULL DEFAULT '',
	created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_send_transfers_token ON send_transfers(token);
CREATE INDEX IF NOT EXISTS idx_send_transfers_expires ON send_transfers(expires_at);
CREATE INDEX IF NOT EXISTS idx_send_transfers_status ON send_transfers(status);

CREATE TABLE IF NOT EXISTS send_chunks (
	id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	transfer_id UUID NOT NULL REFERENCES send_transfers(id) ON DELETE CASCADE,
	idx         INTEGER NOT NULL,
	size        BIGINT NOT NULL,
	sha256      TEXT NOT NULL,
	platform    TEXT NOT NULL,
	account     TEXT NOT NULL DEFAULT '',
	repo        TEXT NOT NULL,
	remote_path TEXT NOT NULL,
	compressed  BOOLEAN NOT NULL DEFAULT FALSE
);

CREATE INDEX IF NOT EXISTS idx_send_chunks_transfer ON send_chunks(transfer_id);

-- Encrypted text pads (zcrypt Pad)
CREATE TABLE IF NOT EXISTS pads (
	id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	token           TEXT NOT NULL UNIQUE,
	encrypted_blob  BYTEA NOT NULL,
	content_size    INTEGER NOT NULL,
	burn_after_read BOOLEAN NOT NULL DEFAULT FALSE,
	view_count      INTEGER NOT NULL DEFAULT 0,
	expires_at      TIMESTAMPTZ NOT NULL,
	creator_ip      TEXT NOT NULL DEFAULT '',
	created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_pads_token ON pads(token);
CREATE INDEX IF NOT EXISTS idx_pads_expires ON pads(expires_at);

-- Clipboard sync (authenticated, per-user)
CREATE TABLE IF NOT EXISTS clipboard_items (
	id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	user_id        UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	content_type   TEXT NOT NULL DEFAULT 'text' CHECK (content_type IN ('text', 'image', 'link')),
	encrypted_blob BYTEA NOT NULL,
	content_size   INTEGER NOT NULL,
	created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_clipboard_user ON clipboard_items(user_id, created_at DESC);

-- Selective folder sync configuration
CREATE TABLE IF NOT EXISTS sync_folders (
	id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	user_id     UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	folder_path TEXT NOT NULL,
	label       TEXT NOT NULL DEFAULT '',
	device_name TEXT NOT NULL DEFAULT '',
	enabled     BOOLEAN NOT NULL DEFAULT TRUE,
	last_synced TIMESTAMPTZ,
	file_count  INTEGER NOT NULL DEFAULT 0,
	total_size  BIGINT NOT NULL DEFAULT 0,
	created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	UNIQUE(user_id, folder_path, device_name)
);

CREATE INDEX IF NOT EXISTS idx_sync_folders_user ON sync_folders(user_id);

-- Plausible deniability: decoy vault
CREATE TABLE IF NOT EXISTS decoy_vaults (
	id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	user_id           UUID NOT NULL UNIQUE REFERENCES users(id) ON DELETE CASCADE,
	decoy_password_hash TEXT NOT NULL,
	enabled           BOOLEAN NOT NULL DEFAULT TRUE,
	created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS decoy_files (
	id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	user_id     UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	name        TEXT NOT NULL,
	size        BIGINT NOT NULL DEFAULT 0,
	created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_decoy_files_user ON decoy_files(user_id);

-- Refresh tokens minted before the decoy flag existed cannot say whether they
-- belong to a decoy session, so a decoy-vault owner's sessions are revoked once
-- instead of being upgraded to full access on their next refresh.
DO $$
BEGIN
	IF NOT EXISTS (SELECT 1 FROM information_schema.columns
	               WHERE table_schema = current_schema() AND table_name = 'refresh_tokens' AND column_name = 'decoy') THEN
		ALTER TABLE refresh_tokens ADD COLUMN decoy BOOLEAN NOT NULL DEFAULT FALSE;
		DELETE FROM refresh_tokens WHERE user_id IN (SELECT user_id FROM decoy_vaults);
	END IF;
END $$;

-- Dead man's switch
CREATE TABLE IF NOT EXISTS dead_man_switches (
	id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	user_id         UUID NOT NULL UNIQUE REFERENCES users(id) ON DELETE CASCADE,
	contact_email   TEXT NOT NULL,
	contact_name    TEXT NOT NULL DEFAULT '',
	timeout_days    INTEGER NOT NULL DEFAULT 90,
	message         TEXT NOT NULL DEFAULT '',
	include_files   BOOLEAN NOT NULL DEFAULT FALSE,
	enabled         BOOLEAN NOT NULL DEFAULT TRUE,
	last_checkin    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	triggered       BOOLEAN NOT NULL DEFAULT FALSE,
	triggered_at    TIMESTAMPTZ,
	created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- Expiring vaults
CREATE TABLE IF NOT EXISTS expiring_vaults (
	id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	user_id     UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	name        TEXT NOT NULL,
	description TEXT NOT NULL DEFAULT '',
	expires_at  TIMESTAMPTZ NOT NULL,
	expired     BOOLEAN NOT NULL DEFAULT FALSE,
	file_ids    TEXT[] NOT NULL DEFAULT '{}',
	created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_expiring_vaults_user ON expiring_vaults(user_id);
CREATE INDEX IF NOT EXISTS idx_expiring_vaults_expires ON expiring_vaults(expires_at);

-- Secure notes (encrypted markdown)
CREATE TABLE IF NOT EXISTS notes (
	id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	user_id        UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	encrypted_title BYTEA NOT NULL DEFAULT '',
	encrypted_body  BYTEA NOT NULL DEFAULT '',
	content_size   INTEGER NOT NULL DEFAULT 0,
	tags           TEXT[] NOT NULL DEFAULT '{}',
	pinned         BOOLEAN NOT NULL DEFAULT FALSE,
	created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	updated_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_notes_user ON notes(user_id);

-- File integrity monitor (hash snapshots)
CREATE TABLE IF NOT EXISTS integrity_snapshots (
	id        UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	user_id   UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	file_id   UUID NOT NULL,
	file_name TEXT NOT NULL,
	sha256    TEXT NOT NULL,
	size      BIGINT NOT NULL,
	status    TEXT NOT NULL DEFAULT 'ok' CHECK (status IN ('ok', 'changed', 'missing')),
	checked_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_integrity_user ON integrity_snapshots(user_id);
CREATE INDEX IF NOT EXISTS idx_integrity_file ON integrity_snapshots(file_id);

-- Vault snapshots (time travel / point-in-time)
CREATE TABLE IF NOT EXISTS vault_snapshots (
	id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	user_id     UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	label       TEXT NOT NULL DEFAULT '',
	file_count  INTEGER NOT NULL DEFAULT 0,
	total_size  BIGINT NOT NULL DEFAULT 0,
	file_ids    TEXT[] NOT NULL DEFAULT '{}',
	created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_vault_snapshots_user ON vault_snapshots(user_id);

-- Shared vaults (team collaboration)
CREATE TABLE IF NOT EXISTS shared_vaults (
	id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	name        TEXT NOT NULL,
	owner_id    UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	description TEXT NOT NULL DEFAULT '',
	file_ids    TEXT[] NOT NULL DEFAULT '{}',
	created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_shared_vaults_owner ON shared_vaults(owner_id);

CREATE TABLE IF NOT EXISTS shared_vault_members (
	id        UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	vault_id  UUID NOT NULL REFERENCES shared_vaults(id) ON DELETE CASCADE,
	user_id   UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	role      TEXT NOT NULL DEFAULT 'viewer' CHECK (role IN ('viewer', 'editor', 'admin')),
	joined_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	UNIQUE(vault_id, user_id)
);

CREATE INDEX IF NOT EXISTS idx_shared_vault_members_vault ON shared_vault_members(vault_id);
CREATE INDEX IF NOT EXISTS idx_shared_vault_members_user ON shared_vault_members(user_id);

-- Per-member key grant: the space's symmetric key sealed (ECIES) to this
-- member's X25519 public key, base64. Opaque to the server; only the member's
-- private key can open it. Empty for legacy metadata-only memberships.
ALTER TABLE shared_vault_members ADD COLUMN IF NOT EXISTS wrapped_space_key TEXT NOT NULL DEFAULT '';

-- 'pending' = invited, but the invitee has not published a key yet (or an
-- owner/admin device has not sealed the space key to it). A pending member has
-- no grant and reads nothing; completing the hand-off flips it to 'active'.
ALTER TABLE shared_vault_members ADD COLUMN IF NOT EXISTS status TEXT NOT NULL DEFAULT 'active';
ALTER TABLE shared_vault_members ADD COLUMN IF NOT EXISTS invited_by UUID REFERENCES users(id) ON DELETE SET NULL;

-- Files shared into a space, each with its CEK re-wrapped under the SPACE KEY
-- (not the owner's vault key), so any member can unwrap it with the space key
-- and decrypt the file. wrapped_cek is opaque base64; the server never sees the
-- space key or the plaintext CEK. This is what makes a shared file readable by
-- members without ever exposing the owner's vault passphrase. The owning file
-- (and its chunks) stays owner-scoped; membership here only grants read access
-- routed through the owner's storage backend.
CREATE TABLE IF NOT EXISTS shared_vault_files (
	vault_id     UUID NOT NULL REFERENCES shared_vaults(id) ON DELETE CASCADE,
	file_id      UUID NOT NULL,
	wrapped_cek  TEXT NOT NULL,
	wrapped_name TEXT NOT NULL DEFAULT '',
	added_by     UUID REFERENCES users(id) ON DELETE SET NULL,
	added_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	PRIMARY KEY (vault_id, file_id)
);

CREATE INDEX IF NOT EXISTS idx_shared_vault_files_file ON shared_vault_files(file_id);

-- Optional per-space size cap (sum of shared files' original sizes). 0 = no limit.
ALTER TABLE shared_vaults ADD COLUMN IF NOT EXISTS size_limit_bytes BIGINT NOT NULL DEFAULT 0;

-- The file name encrypted under the SPACE KEY (opaque base64), so members can see
-- a real name instead of a UUID. The owner's files.original_name is empty for
-- zero-knowledge files, and the per-user name key can't be shared, so the name
-- is sealed under the space key at share time, exactly like the CEK.
ALTER TABLE shared_vault_files ADD COLUMN IF NOT EXISTS wrapped_name TEXT NOT NULL DEFAULT '';

-- Set when a member is removed; cleared by the next key rotation. Until then new
-- files are refused so nothing is wrapped under a key the removed member may hold.
ALTER TABLE shared_vaults ADD COLUMN IF NOT EXISTS needs_rotation BOOLEAN NOT NULL DEFAULT false;

-- Bumped by every key rotation. Writes that wrap or seal the space key name the
-- generation they used, so a device holding a key rotated away elsewhere is
-- refused instead of storing something no current member can open.
ALTER TABLE shared_vaults ADD COLUMN IF NOT EXISTS key_generation INTEGER NOT NULL DEFAULT 1;

-- Public folder share links. Mirrors single-file shares (shares table) but for a
-- whole folder: one random folder-share key (kept only in the URL #fragment,
-- never sent here) wraps each contained file's CEK. Anyone with the link + key
-- can open it (no account needed) exactly like a file link. The name column is
-- a plaintext label the sharer supplies for the public page (folder names are
-- otherwise E2E-encrypted and opaque to the server).
CREATE TABLE IF NOT EXISTS folder_shares (
	id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	-- Soft reference to the source folder (no FK: the folders table is created
	-- later in this schema, and a stale id is harmless: the share stands on its
	-- own folder_share_files rows).
	folder_id       UUID,
	user_id         UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	name            TEXT NOT NULL DEFAULT '',
	token           TEXT NOT NULL UNIQUE,
	password_hash   TEXT NOT NULL DEFAULT '',
	expires_at      TIMESTAMPTZ,
	max_downloads   INTEGER NOT NULL DEFAULT 0,
	download_count  INTEGER NOT NULL DEFAULT 0,
	revoked         BOOLEAN NOT NULL DEFAULT FALSE,
	created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_folder_shares_token ON folder_shares(token);
CREATE INDEX IF NOT EXISTS idx_folder_shares_user ON folder_shares(user_id);

-- Files carried by a folder share, each with its CEK re-wrapped under the
-- folder-share key (opaque base64). The file (and its chunks) stays owner-scoped;
-- the share only grants read access routed through the owner's storage backend.
CREATE TABLE IF NOT EXISTS folder_share_files (
	folder_share_id UUID NOT NULL REFERENCES folder_shares(id) ON DELETE CASCADE,
	file_id         UUID NOT NULL REFERENCES files(id) ON DELETE CASCADE,
	wrapped_cek     TEXT NOT NULL,
	PRIMARY KEY (folder_share_id, file_id)
);

CREATE INDEX IF NOT EXISTS idx_folder_share_files_file ON folder_share_files(file_id);

-- Per-file name sealed (enc1:) under the folder-share key; '' on older links.
ALTER TABLE folder_share_files ADD COLUMN IF NOT EXISTS enc_name TEXT NOT NULL DEFAULT '';

-- Offline vault (pinned files for offline access)
CREATE TABLE IF NOT EXISTS offline_pins (
	id        UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	user_id   UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	file_id   UUID NOT NULL,
	device_id TEXT NOT NULL DEFAULT '',
	pinned_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	UNIQUE(user_id, file_id, device_id)
);

CREATE INDEX IF NOT EXISTS idx_offline_pins_user ON offline_pins(user_id);

-- Nested folders + trash (soft-delete) + encrypted names.
-- encrypted_name holds a client-side-encrypted (base64) name; the server never decrypts it.
-- parent_id NULL = root folder; deleted_at NULL = live, non-null = in trash.
CREATE TABLE IF NOT EXISTS folders (
    id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id        UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    parent_id      UUID REFERENCES folders(id) ON DELETE CASCADE,
    encrypted_name TEXT NOT NULL,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    deleted_at     TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_folders_user ON folders(user_id);
CREATE INDEX IF NOT EXISTS idx_folders_parent ON folders(parent_id);

ALTER TABLE files ADD COLUMN IF NOT EXISTS folder_id UUID REFERENCES folders(id) ON DELETE SET NULL;
ALTER TABLE files ADD COLUMN IF NOT EXISTS deleted_at TIMESTAMPTZ;
ALTER TABLE files ADD COLUMN IF NOT EXISTS encrypted_name TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS idx_files_folder ON files(folder_id);

-- Optional per-file style (icon + color) blob, mirroring encrypted_name: a client-side
-- encrypted (base64) value the server never decrypts. NULL = no custom style (client falls
-- back to its own auto/default styling).
ALTER TABLE files ADD COLUMN IF NOT EXISTS encrypted_style TEXT;

-- Optional per-folder password protection (zero-knowledge). Both nullable; NULL = unprotected
-- (behaves exactly as today). The server stores ONLY opaque client-computed base64 blobs and
-- never derives, sees, or logs the folder password or any key.
--   pw_salt     = random per-folder salt (base64) used to derive the folder-password KEK client-side.
--   pw_verifier = base64 AES-256-GCM ciphertext of a fixed constant under that KEK, used by the
--                 client to verify a typed password locally (no server round-trip).
-- A folder is "protected" iff pw_salt IS NOT NULL.
ALTER TABLE folders ADD COLUMN IF NOT EXISTS pw_salt TEXT;
ALTER TABLE folders ADD COLUMN IF NOT EXISTS pw_verifier TEXT;

-- Optional per-folder style (icon + color) blob, mirroring encrypted_name: a client-side
-- encrypted (base64) value the server never decrypts. NULL = no custom style (client falls
-- back to its own auto/default styling).
ALTER TABLE folders ADD COLUMN IF NOT EXISTS encrypted_style TEXT;

-- Per-device UI preferences (color theme + light/dark mode). Keyed by a
-- client-generated device_id so each device keeps its own look ("per-device
-- set, per-device consistent"). Display-only and non-sensitive; one row per
-- (user, device).
CREATE TABLE IF NOT EXISTS device_preferences (
	user_id     UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	device_id   TEXT NOT NULL,
	color_theme TEXT NOT NULL DEFAULT 'default',
	mode        TEXT NOT NULL DEFAULT 'system',
	updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	PRIMARY KEY (user_id, device_id)
);

-- The account-wide theme lives in the same table under device_id '*'. A device
-- row with use_account follows it; one without keeps its own look. The custom
-- palette is a small client JSON blob so a synced custom theme looks the same
-- everywhere.
ALTER TABLE device_preferences ADD COLUMN IF NOT EXISTS use_account BOOLEAN NOT NULL DEFAULT TRUE;
ALTER TABLE device_preferences ADD COLUMN IF NOT EXISTS custom_theme TEXT NOT NULL DEFAULT '';

-- Per-user X25519 keypair for zero-knowledge sharing. The server stores the
-- PUBLIC key (public by design) plus the private key ONLY as ciphertext
-- (wrapped_private_key), encrypted client-side under the user's
-- passphrase-derived key: the server can never read it. fingerprint is a
-- short public hash of public_key for out-of-band verification (MITM defense).
CREATE TABLE IF NOT EXISTS user_keys (
	user_id             UUID PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
	public_key          TEXT NOT NULL,
	wrapped_private_key TEXT NOT NULL,
	kdf_salt            TEXT NOT NULL,
	fingerprint         TEXT NOT NULL,
	created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
ALTER TABLE user_keys ADD COLUMN IF NOT EXISTS wrapped_master_key TEXT NOT NULL DEFAULT '';

-- Recovery kit: the vault passphrase sealed client-side under a random
-- 256-bit recovery key the server never sees. The blob is opaque ("rk1:" +
-- base64); at most one per user, replaced on re-create.
CREATE TABLE IF NOT EXISTS recovery_kits (
	user_id    UUID PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
	blob       TEXT NOT NULL,
	created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- Insights analytics aggregation at scale: a covering index lets Postgres
-- answer the summary/timeseries SUM() queries via an index-only scan (no heap
-- fetch per row). idx_files_user_created_complete above already serves the
-- user_id+created_at access pattern; this variant adds the deleted_at
-- predicate (analytics excludes trashed files) and INCLUDEs the summed
-- columns. Additive and backward-compatible; not required for correctness.
CREATE INDEX IF NOT EXISTS idx_files_user_created_complete_covering
  ON files(user_id, created_at)
  INCLUDE (original_size, encrypted_size, compressed_size, chunk_count)
  WHERE status = 'complete' AND deleted_at IS NULL;

` + dedupeChunksSQL

// dedupeChunksSQL collapses chunk rows to exactly one per (file_id, idx) and then
// enforces it with a unique index. It is appended to schemaSQL (so it runs at
// every boot) but kept as its own const so it is individually testable, a test
// can drop the index, plant duplicates, and re-run this to assert the behavior.
//
// A racy check-then-insert historically allowed a second row for the same index,
// which over-counted uploaded_chunks (>100% progress) and could mask a missing
// index at completion. Keep the most-likely-valid duplicate: prefer a non-empty
// remote_path (a synced locator over a pending/broken one), then the larger size,
// then a stable chunk_id. Idempotent, after the first run there are no duplicates
// left and the index creation is a no-op.
//
// The losing duplicates were often ALSO synced (the sync worker uploads every
// pending row), so each may hold the only locator of a live platform blob. Queue
// those locators for deletion BEFORE dropping the rows, otherwise the blobs are
// stranded, irreversibly on Telegram where the remote_path (chat + message IDs)
// cannot be rediscovered by any sweep. Planned-but-unsynced paths are queued too
// for git platforms (a 404 delete is a no-op) but never for Telegram, whose
// planned paths are filenames the deletion worker cannot act on.
// DedupeChunksSQL exposes the chunk-dedupe migration statements for tests, which
// drop the unique index, plant duplicates, and re-run this to assert both the
// collapse and the loser-blob queueing (including the Telegram exclusion).
func DedupeChunksSQL() string { return dedupeChunksSQL }

const dedupeChunksSQL = `
INSERT INTO pending_deletions (user_id, platform, account, repo, remote_path)
SELECT c.user_id, c.platform, c.account, c.repo,
       CASE WHEN c.platform = 'telegram'
            THEN NULLIF(c.remote_path, '')
            ELSE COALESCE(NULLIF(c.remote_path, ''), NULLIF(c.planned_remote_path, ''))
       END
FROM chunks c
JOIN (
	SELECT chunk_id,
	       row_number() OVER (
	         PARTITION BY file_id, idx
	         ORDER BY (remote_path <> '') DESC, size DESC, chunk_id
	       ) AS rn
	FROM chunks
) ranked ON ranked.chunk_id = c.chunk_id
WHERE ranked.rn > 1
  AND CASE WHEN c.platform = 'telegram'
           THEN NULLIF(c.remote_path, '')
           ELSE COALESCE(NULLIF(c.remote_path, ''), NULLIF(c.planned_remote_path, ''))
      END IS NOT NULL;

DELETE FROM chunks c USING (
	SELECT chunk_id,
	       row_number() OVER (
	         PARTITION BY file_id, idx
	         ORDER BY (remote_path <> '') DESC, size DESC, chunk_id
	       ) AS rn
	FROM chunks
) ranked
WHERE c.chunk_id = ranked.chunk_id AND ranked.rn > 1;

CREATE UNIQUE INDEX IF NOT EXISTS uq_chunks_file_idx ON chunks (file_id, idx);

-- Integrity snapshots used to copy files.original_name. Names are zero-knowledge
-- now (the client resolves them), so the plaintext copies are blanked. No-op once
-- empty, so it is safe to run on every start.
UPDATE integrity_snapshots SET file_name = '' WHERE file_name <> '';

-- Installer downloads of the zcrypt app itself (NOT file downloads from a
-- vault). Written by the /api/download/{target} redirect, which is public and
-- unauthenticated, so this deliberately does NOT live in audit_events: that
-- table's insert takes a global advisory lock to extend its hash chain, and an
-- internet-facing endpoint must not queue behind it.
--
-- Privacy: ip_prefix holds anonIP() output (/24, /48) and never a full address;
-- user_id is set only when the visitor happened to be signed in. No FK on
-- user_id: audit_events drops its own for the same reason (a deleted user must
-- not erase or block the historical record).
CREATE TABLE IF NOT EXISTS app_downloads (
	id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	target     TEXT NOT NULL,
	platform   TEXT NOT NULL,
	version    TEXT NOT NULL DEFAULT '',
	user_id    UUID,
	ip_prefix  TEXT NOT NULL DEFAULT '',
	country    TEXT NOT NULL DEFAULT '',
	user_agent TEXT NOT NULL DEFAULT '',
	referrer   TEXT NOT NULL DEFAULT '',
	created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_app_downloads_time ON app_downloads(created_at DESC);
CREATE INDEX IF NOT EXISTS idx_app_downloads_platform ON app_downloads(platform);
CREATE INDEX IF NOT EXISTS idx_app_downloads_target ON app_downloads(target);

-- One row per completed public-link download. The nonce comes from the signed
-- download ticket issued at /meta, so a retried or replayed completion counts
-- once. No FK: the row only needs to outlive the ticket's lifetime.
CREATE TABLE IF NOT EXISTS share_download_tickets (
	nonce      TEXT PRIMARY KEY,
	created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_share_download_tickets_time ON share_download_tickets(created_at);

-- Which chunks a download ticket has been served. A download counts once every
-- chunk of the file went out under the ticket, so the cap holds server-side.
CREATE TABLE IF NOT EXISTS share_ticket_chunks (
	nonce      TEXT NOT NULL,
	idx        INT NOT NULL,
	created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	PRIMARY KEY (nonce, idx)
);

CREATE INDEX IF NOT EXISTS idx_share_ticket_chunks_time ON share_ticket_chunks(created_at);

-- Sync retry backoff. A failed sync or commit-verify attempt schedules the next
-- one at next_attempt_at (exponential with jitter), so a short platform outage
-- no longer burns the whole retry budget in seconds. NULL = due now.
ALTER TABLE chunks ADD COLUMN IF NOT EXISTS next_attempt_at TIMESTAMPTZ;

-- File durability as the user sees it. 'ok' = nothing known wrong. 'degraded' =
-- a chunk exhausted its sync/commit retries and is not confirmed on any platform
-- (retryable from the UI). 'damaged' = a chunk is confirmed missing on the
-- platform (download 404 or a verify sweep), so the file must be re-uploaded.
ALTER TABLE files ADD COLUMN IF NOT EXISTS health TEXT NOT NULL DEFAULT 'ok';

-- A small preview the client made and sealed with the file's own key
-- (docs/CRYPTO_FORMAT.md 2.4), so a grid can show photos without downloading
-- each original. Opaque to the server; NULL until a client uploads one.
ALTER TABLE files ADD COLUMN IF NOT EXISTS encrypted_thumb BYTEA;

-- The remote path minted at presign for a direct (HuggingFace LFS) chunk, so the
-- confirm can be held to it instead of trusting a client-supplied path. One row
-- per (session, idx); a re-presign of the same index replaces it.
CREATE TABLE IF NOT EXISTS upload_presigns (
	session_id  UUID NOT NULL REFERENCES upload_sessions(id) ON DELETE CASCADE,
	idx         INTEGER NOT NULL,
	remote_path TEXT NOT NULL,
	sha256      TEXT NOT NULL,
	size        BIGINT NOT NULL,
	created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	PRIMARY KEY (session_id, idx)
);

-- A byos-direct confirm checks that no other chunk of the user already lives at
-- the reported remote path, on every chunk of every direct upload.
CREATE INDEX IF NOT EXISTS idx_chunks_user_remote_path ON chunks(user_id, repo, remote_path) WHERE remote_path <> '';
-- Sign-in sessions. A session is the family of refresh tokens one sign-in
-- rotates through: every rotation inherits session_id and session_started_at,
-- so the Devices list shows one row per signed-in device, not per rotation.
-- Rows from before sessions existed become their own one-token session.
ALTER TABLE refresh_tokens ADD COLUMN IF NOT EXISTS session_id UUID;
ALTER TABLE refresh_tokens ADD COLUMN IF NOT EXISTS session_started_at TIMESTAMPTZ NOT NULL DEFAULT NOW();
UPDATE refresh_tokens SET session_id = id, session_started_at = created_at WHERE session_id IS NULL;
CREATE INDEX IF NOT EXISTS idx_refresh_tokens_session ON refresh_tokens(user_id, session_id);

-- Self-serve account deletion. A request only schedules it: the account keeps
-- working (so the owner can sign in and cancel) until the cleanup worker purges
-- it once this time passes. NULL means no deletion is pending.
ALTER TABLE users ADD COLUMN IF NOT EXISTS deletion_scheduled_at TIMESTAMPTZ DEFAULT NULL;
CREATE INDEX IF NOT EXISTS idx_users_deletion_scheduled ON users(deletion_scheduled_at) WHERE deletion_scheduled_at IS NOT NULL;

-- Who an anonymous-Send transfer came from, for the per-user daily cap. NULL for
-- an anonymous sender. send_usage is the cap ledger: it outlives the transfer
-- row (burn-after-read and expiry delete the row) so deleting a send does not
-- hand the sender their quota back inside the 24h window.
ALTER TABLE send_transfers ADD COLUMN IF NOT EXISTS user_id UUID REFERENCES users(id) ON DELETE SET NULL;
CREATE TABLE IF NOT EXISTS send_usage (
	id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	sender_ip  TEXT NOT NULL DEFAULT '',
	user_id    UUID REFERENCES users(id) ON DELETE CASCADE,
	bytes      BIGINT NOT NULL,
	created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_send_usage_ip ON send_usage(sender_ip, created_at) WHERE user_id IS NULL;
CREATE INDEX IF NOT EXISTS idx_send_usage_user ON send_usage(user_id, created_at) WHERE user_id IS NOT NULL;
ALTER TABLE send_transfers ADD COLUMN IF NOT EXISTS served_chunks INTEGER[] NOT NULL DEFAULT '{}';

-- Admin announcements. email_opt_out is the recipient's one-click unsubscribe
-- from them; account-change notices ignore it. A campaign row is written when a
-- send starts and its counts are updated as batches go out.
ALTER TABLE users ADD COLUMN IF NOT EXISTS email_opt_out BOOLEAN NOT NULL DEFAULT FALSE;
CREATE TABLE IF NOT EXISTS admin_email_campaigns (
	id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	subject         TEXT NOT NULL,
	body            TEXT NOT NULL,
	audience        TEXT NOT NULL,
	recipient_count INTEGER NOT NULL DEFAULT 0,
	sent_count      INTEGER NOT NULL DEFAULT 0,
	failed_count    INTEGER NOT NULL DEFAULT 0,
	created_by      UUID REFERENCES users(id) ON DELETE SET NULL,
	created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	finished_at     TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_admin_email_campaigns_created ON admin_email_campaigns(created_at DESC);

-- Where people sign in from, for the admin console. Country is the edge's ISO
-- code; region and city come from the edge when it supplies them. Sessions
-- keep the place of each sign-in or refresh, and the users row keeps the
-- latest one (sessions expire and are deleted) plus where the account was
-- created. The address is the coarse /24 or /48 prefix already stored in ip.
ALTER TABLE refresh_tokens ADD COLUMN IF NOT EXISTS country TEXT NOT NULL DEFAULT '';
ALTER TABLE refresh_tokens ADD COLUMN IF NOT EXISTS region TEXT NOT NULL DEFAULT '';
ALTER TABLE refresh_tokens ADD COLUMN IF NOT EXISTS city TEXT NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN IF NOT EXISTS signup_country TEXT NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN IF NOT EXISTS signup_region TEXT NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN IF NOT EXISTS signup_city TEXT NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN IF NOT EXISTS last_seen_at TIMESTAMPTZ;
ALTER TABLE users ADD COLUMN IF NOT EXISTS last_country TEXT NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN IF NOT EXISTS last_region TEXT NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN IF NOT EXISTS last_city TEXT NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN IF NOT EXISTS last_ip_prefix TEXT NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN IF NOT EXISTS last_user_agent TEXT NOT NULL DEFAULT '';
UPDATE users u SET last_seen_at = rt.created_at, last_ip_prefix = rt.ip, last_user_agent = rt.user_agent
  FROM (SELECT DISTINCT ON (user_id) user_id, created_at, ip, user_agent
          FROM refresh_tokens ORDER BY user_id, created_at DESC) rt
 WHERE rt.user_id = u.id AND u.last_seen_at IS NULL;

-- The app that started a session and the one each upload came from, as the
-- client sent it in X-Zcrypt-Client ("web/0.2.3", "desktop-windows/0.2.3").
-- '' for sessions and uploads from before the marker existed.
ALTER TABLE refresh_tokens ADD COLUMN IF NOT EXISTS client TEXT NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN IF NOT EXISTS last_client TEXT NOT NULL DEFAULT '';
ALTER TABLE upload_sessions ADD COLUMN IF NOT EXISTS client TEXT NOT NULL DEFAULT '';

-- Admin list sorts and filters.
CREATE INDEX IF NOT EXISTS idx_users_created ON users(created_at DESC);
CREATE INDEX IF NOT EXISTS idx_users_last_seen ON users(last_seen_at DESC NULLS LAST);
CREATE INDEX IF NOT EXISTS idx_users_country ON users((COALESCE(NULLIF(last_country, ''), signup_country)));
CREATE INDEX IF NOT EXISTS idx_audit_events_user_time ON audit_events(user_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_audit_events_target_user ON audit_events((metadata->>'target_user')) WHERE metadata ? 'target_user';
CREATE INDEX IF NOT EXISTS idx_reviews_time ON reviews(updated_at DESC);

CREATE TABLE IF NOT EXISTS relay_usage (
	user_id    UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	day        DATE NOT NULL,
	up_bytes   BIGINT NOT NULL DEFAULT 0,
	down_bytes BIGINT NOT NULL DEFAULT 0,
	PRIMARY KEY (user_id, day)
);
CREATE INDEX IF NOT EXISTS idx_relay_usage_day ON relay_usage(day);

CREATE TABLE IF NOT EXISTS push_subscriptions (
	id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	user_id      UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	endpoint     TEXT NOT NULL UNIQUE,
	p256dh       TEXT NOT NULL,
	auth         TEXT NOT NULL,
	lang         TEXT NOT NULL DEFAULT 'en',
	created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_push_subscriptions_user ON push_subscriptions(user_id);
`
