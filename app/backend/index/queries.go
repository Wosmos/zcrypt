package index

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/zcrypt/zcrypt/types"
)

// deletionLocatorExpr yields the platform locator to queue for a chunk's remote
// deletion, or NULL when there is nothing deletable. For Telegram it is ONLY the
// confirmed remote_path (comma-joined message IDs): the planned path is a
// disguised .bin filename the Telegram adapter cannot parse into message IDs, so
// queuing it would make the deletion worker fail that item forever. For git
// platforms a planned-but-unsynced path is a valid target (a 404 delete is a
// harmless no-op), so fall back to it to cover the crash window between a
// successful Upload and the remote_path write.
const deletionLocatorExpr = `CASE WHEN platform = 'telegram' ` +
	`THEN NULLIF(remote_path, '') ` +
	`ELSE COALESCE(NULLIF(remote_path, ''), NULLIF(planned_remote_path, '')) END`

// InsertFile stores file metadata in the index.
//
// folder_id assignment is atomic and ownership-validated in the same INSERT: the
// value is only persisted when a live folder with that id is owned by this user
// (the scalar subquery resolves to NULL otherwise, landing the file at Root). A
// nil f.FolderID means Root, exactly as before, so existing callers that never
// set FolderID are unaffected (backward compatible).
func (db *DB) InsertFile(ctx context.Context, userID string, f *types.FileMetadata) error {
	return insertFile(ctx, db.pool, userID, f)
}

type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// QuotaExceededError reports a reservation refused by InsertFileWithinQuota.
type QuotaExceededError struct {
	Used int64
}

func (e *QuotaExceededError) Error() string {
	return fmt.Sprintf("storage quota exceeded (%d bytes used)", e.Used)
}

// sharedFilesOnly narrows a files query to files not stored on one of the
// user's own connected accounts, which the shared-pool cap must not count.
const sharedFilesOnly = ` AND NOT EXISTS (
	SELECT 1 FROM chunks c
	JOIN platform_tokens t ON t.user_id = files.user_id AND t.platform = c.platform AND t.username = c.account AND NOT t.is_global
	WHERE c.file_id = files.id)`

// InsertFileWithinQuota inserts f only if the user's usage plus f.OriginalSize
// stays within quota; sharedOnly counts only files on the shared pool. A
// per-user advisory lock serialises the check and the insert, so concurrent
// inits cannot each pass against the same headroom.
func (db *DB) InsertFileWithinQuota(ctx context.Context, userID string, f *types.FileMetadata, quota int64, sharedOnly bool) error {
	tx, err := db.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('quota:' || $1, 0))`, userID); err != nil {
		return fmt.Errorf("lock quota: %w", err)
	}
	q := `SELECT COALESCE(SUM(original_size), 0) FROM files WHERE user_id = $1 AND status IN ('complete', 'uploading')`
	if sharedOnly {
		q += sharedFilesOnly
	}
	var used int64
	if err := tx.QueryRow(ctx, q, userID).Scan(&used); err != nil {
		return fmt.Errorf("storage used: %w", err)
	}
	if used+f.OriginalSize > quota {
		return &QuotaExceededError{Used: used}
	}
	if err := insertFile(ctx, tx, userID, f); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func insertFile(ctx context.Context, q execer, userID string, f *types.FileMetadata) error {
	status := f.Status
	if status == "" {
		status = types.StatusComplete
	}
	_, err := q.Exec(ctx,
		`INSERT INTO files (id, user_id, original_name, encrypted_name, original_size, compressed_size, encrypted_size, chunk_count, sha256, sha256_scheme, salt, iv, wrapped_cek, status, folder_id)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14,
		         (SELECT id FROM folders WHERE id = $15::uuid AND user_id = $2 AND deleted_at IS NULL))`,
		f.ID, userID, f.OriginalName, f.EncryptedName, f.OriginalSize, f.CompressedSize, f.EncryptedSize,
		f.ChunkCount, f.SHA256, sha256SchemeOrDefault(f.SHA256Scheme), f.Salt, f.IV, f.WrappedCEK, status, f.FolderID,
	)
	if err != nil {
		return fmt.Errorf("insert file: %w", err)
	}
	return nil
}

// sha256SchemeOrDefault normalizes an empty scheme to the legacy 'plain' label,
// so an old client (or any caller that doesn't set it) is stored as plaintext-SHA.
func sha256SchemeOrDefault(s string) string {
	if s == "" {
		return "plain"
	}
	return s
}

// uploadModeOrDefault normalizes an empty/legacy upload mode to "relay".
func uploadModeOrDefault(m string) string {
	if m == "" {
		return types.UploadModeRelay
	}
	return m
}

// InsertChunk stores a chunk reference in the index.
func (db *DB) InsertChunk(ctx context.Context, userID string, c *types.ChunkRef) error {
	_, err := db.pool.Exec(ctx,
		`INSERT INTO chunks (chunk_id, file_id, user_id, idx, size, sha256, platform, account, repo, remote_path)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
		c.ChunkID, c.FileID, userID, c.Index, c.Size, c.SHA256, c.Platform, c.Account, c.Repo, c.RemotePath,
	)
	if err != nil {
		return fmt.Errorf("insert chunk: %w", err)
	}
	return nil
}

// InsertChunksBatch inserts multiple chunk placeholders in a single query.
func (db *DB) InsertChunksBatch(ctx context.Context, userID string, chunks []*types.ChunkRef) error {
	if len(chunks) == 0 {
		return nil
	}

	query := `INSERT INTO chunks (chunk_id, file_id, user_id, idx, size, sha256, platform, account, repo, remote_path) VALUES `
	args := make([]interface{}, 0, len(chunks)*10)

	for i, c := range chunks {
		if i > 0 {
			query += ","
		}
		base := i * 10
		query += fmt.Sprintf("($%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d)",
			base+1, base+2, base+3, base+4, base+5, base+6, base+7, base+8, base+9, base+10)
		args = append(args, c.ChunkID, c.FileID, userID, c.Index, c.Size, c.SHA256, c.Platform, c.Account, c.Repo, c.RemotePath)
	}

	_, err := db.pool.Exec(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("insert chunks batch: %w", err)
	}
	return nil
}

// GetFile retrieves file metadata by original name for a user (most recent complete upload).
func (db *DB) GetFile(ctx context.Context, userID, originalName string) (*types.FileMetadata, error) {
	row := db.pool.QueryRow(ctx,
		`SELECT id, user_id, original_name, original_size, compressed_size, encrypted_size, chunk_count, sha256, salt, iv, wrapped_cek, status, created_at
		 FROM files WHERE user_id = $1 AND original_name = $2 AND status = 'complete' ORDER BY created_at DESC LIMIT 1`,
		userID, originalName,
	)

	f := &types.FileMetadata{}
	err := row.Scan(&f.ID, &f.UserID, &f.OriginalName, &f.OriginalSize, &f.CompressedSize,
		&f.EncryptedSize, &f.ChunkCount, &f.SHA256, &f.Salt, &f.IV, &f.WrappedCEK, &f.Status, &f.CreatedAt)
	if err != nil {
		return nil, fmt.Errorf("get file: %w", err)
	}
	return f, nil
}

// GetFileByID retrieves file metadata by ID, scoped to user.
func (db *DB) GetFileByID(ctx context.Context, userID, id string) (*types.FileMetadata, error) {
	row := db.pool.QueryRow(ctx,
		`SELECT id, user_id, original_name, encrypted_name, original_size, compressed_size, encrypted_size, chunk_count, sha256, sha256_scheme, salt, iv, wrapped_cek, status, created_at, encrypted_style
		 FROM files WHERE id = $1 AND user_id = $2`, id, userID,
	)

	f := &types.FileMetadata{}
	err := row.Scan(&f.ID, &f.UserID, &f.OriginalName, &f.EncryptedName, &f.OriginalSize, &f.CompressedSize,
		&f.EncryptedSize, &f.ChunkCount, &f.SHA256, &f.SHA256Scheme, &f.Salt, &f.IV, &f.WrappedCEK, &f.Status, &f.CreatedAt, &f.EncryptedStyle)
	if err != nil {
		return nil, fmt.Errorf("get file by id: %w", err)
	}
	return f, nil
}

// GetFilesByIDs returns the caller's own files among ids in one query.
func (db *DB) GetFilesByIDs(ctx context.Context, userID string, ids []string) ([]*types.FileMetadata, error) {
	rows, err := db.pool.Query(ctx,
		`SELECT id, user_id, original_name, encrypted_name, original_size, compressed_size, encrypted_size, chunk_count, sha256, sha256_scheme, salt, iv, wrapped_cek, status, created_at, encrypted_style
		 FROM files WHERE id = ANY($1::uuid[]) AND user_id = $2`, ids, userID)
	if err != nil {
		return nil, fmt.Errorf("get files by ids: %w", err)
	}
	defer rows.Close()
	var out []*types.FileMetadata
	for rows.Next() {
		f := &types.FileMetadata{}
		if err := rows.Scan(&f.ID, &f.UserID, &f.OriginalName, &f.EncryptedName, &f.OriginalSize, &f.CompressedSize,
			&f.EncryptedSize, &f.ChunkCount, &f.SHA256, &f.SHA256Scheme, &f.Salt, &f.IV, &f.WrappedCEK, &f.Status, &f.CreatedAt, &f.EncryptedStyle); err != nil {
			return nil, fmt.Errorf("get files by ids: %w", err)
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// UpdateFileKey re-keys a single file by overwriting ONLY its salt + wrapped_cek columns,
// scoped to the owning user. salt is the raw 32-byte per-file salt (BYTEA); wrappedCek is the
// opaque base64 envelope. Used when a file crosses a protection boundary (vault <-> folder
// password). The server stores opaque values only and never derives or sees any key.
func (db *DB) UpdateFileKey(ctx context.Context, userID, fileID string, salt []byte, wrappedCek string) error {
	_, err := db.pool.Exec(ctx,
		`UPDATE files SET salt = $3, wrapped_cek = $4 WHERE id = $1 AND user_id = $2`,
		fileID, userID, salt, wrappedCek,
	)
	if err != nil {
		return fmt.Errorf("update file key: %w", err)
	}
	return nil
}

// SetFileThumb stores a file's sealed preview, scoped to its owner. Returns
// false when the file isn't the user's or is in the trash.
func (db *DB) SetFileThumb(ctx context.Context, userID, fileID string, thumb []byte) (bool, error) {
	tag, err := db.pool.Exec(ctx,
		`UPDATE files SET encrypted_thumb = $3 WHERE id = $1 AND user_id = $2 AND deleted_at IS NULL`,
		fileID, userID, thumb,
	)
	if err != nil {
		return false, fmt.Errorf("set file thumb: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// FileThumbs returns the sealed previews the user's files have, keyed by file
// id. Ids that aren't the user's, or have no preview yet, are left out.
func (db *DB) FileThumbs(ctx context.Context, userID string, fileIDs []string) (map[string][]byte, error) {
	rows, err := db.pool.Query(ctx,
		`SELECT id::text, encrypted_thumb FROM files
		 WHERE user_id = $1 AND id = ANY($2::uuid[]) AND encrypted_thumb IS NOT NULL AND deleted_at IS NULL`,
		userID, fileIDs,
	)
	if err != nil {
		return nil, fmt.Errorf("file thumbs: %w", err)
	}
	defer rows.Close()
	out := make(map[string][]byte, len(fileIDs))
	for rows.Next() {
		var id string
		var thumb []byte
		if err := rows.Scan(&id, &thumb); err != nil {
			return nil, fmt.Errorf("file thumbs: scan: %w", err)
		}
		out[id] = thumb
	}
	return out, rows.Err()
}

// UpdateFileStyle sets or clears a file's opaque encrypted style blob (icon + color),
// scoped to the owning user. A nil encryptedStyle clears the column back to NULL (auto/default
// styling); the server never validates or interprets the value beyond storing it verbatim.
// SetFileEncryptedName finishes a legacy file's move to a zero-knowledge name:
// the client re-seals the plaintext under its name key, and every plaintext copy
// the server held (files.original_name, integrity_snapshots.file_name) is blanked
// in the same transaction. Returns false when the file isn't the user's.
func (db *DB) SetFileEncryptedName(ctx context.Context, userID, fileID, encryptedName string) (bool, error) {
	tx, err := db.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("set file name: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op once Commit succeeded
	tag, err := tx.Exec(ctx,
		`UPDATE files SET encrypted_name = $3, original_name = '' WHERE id = $1 AND user_id = $2`,
		fileID, userID, encryptedName)
	if err != nil {
		return false, fmt.Errorf("set file name: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}
	if _, err := tx.Exec(ctx,
		`UPDATE integrity_snapshots SET file_name = '' WHERE file_id = $1 AND user_id = $2`,
		fileID, userID); err != nil {
		return false, fmt.Errorf("set file name: blank snapshot names: %w", err)
	}
	return true, tx.Commit(ctx)
}

func (db *DB) UpdateFileStyle(ctx context.Context, userID, fileID string, encryptedStyle *string) error {
	_, err := db.pool.Exec(ctx,
		`UPDATE files SET encrypted_style = $3 WHERE id = $1 AND user_id = $2`,
		fileID, userID, encryptedStyle,
	)
	if err != nil {
		return fmt.Errorf("update file style: %w", err)
	}
	return nil
}

// FileCursor is a keyset position in the newest-first file list: the
// (created_at, id) of the last row of the previous page.
type FileCursor struct {
	CreatedAt time.Time
	ID        string
}

// ListFiles returns one page of a user's live files, newest first, ordered by
// (created_at, id) so pages never skip or repeat a row. after resumes from a
// previous page's last row; nil starts at the newest. limit <= 0 means no cap.
func (db *DB) ListFiles(ctx context.Context, userID string, after *FileCursor, limit int) ([]types.FileMetadata, error) {
	query := `SELECT id, user_id, original_name, original_size, compressed_size, encrypted_size, chunk_count, sha256, sha256_scheme, salt, iv, wrapped_cek, status, created_at, folder_id, encrypted_name, deleted_at, encrypted_style, health,
	                 COALESCE((SELECT c.platform FROM chunks c WHERE c.file_id = files.id LIMIT 1), '') AS platform
	          FROM files WHERE user_id = $1 AND status = 'complete' AND deleted_at IS NULL`
	args := []interface{}{userID}

	if after != nil {
		query += ` AND (created_at, id) < ($2, $3::uuid)`
		args = append(args, after.CreatedAt, after.ID)
	}
	query += ` ORDER BY created_at DESC, id DESC`
	if limit > 0 {
		args = append(args, limit)
		query += fmt.Sprintf(` LIMIT $%d`, len(args))
	}

	rows, err := db.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list files: %w", err)
	}
	defer rows.Close()

	var files []types.FileMetadata
	for rows.Next() {
		var (
			f         types.FileMetadata
			deletedAt *time.Time
		)
		if err := rows.Scan(&f.ID, &f.UserID, &f.OriginalName, &f.OriginalSize, &f.CompressedSize,
			&f.EncryptedSize, &f.ChunkCount, &f.SHA256, &f.SHA256Scheme, &f.Salt, &f.IV, &f.WrappedCEK, &f.Status, &f.CreatedAt,
			&f.FolderID, &f.EncryptedName, &deletedAt, &f.EncryptedStyle, &f.Health, &f.Platform); err != nil {
			return nil, fmt.Errorf("scan file: %w", err)
		}
		f.DeletedAt = folderTimeStr(deletedAt)
		files = append(files, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate files: %w", err)
	}
	return files, nil
}

// ListFilesInFolder returns a user's live (non-trashed) complete files within a specific
// folder, newest first. A nil folderID returns root-level files (folder_id IS NULL) via
// IS NOT DISTINCT FROM. This is a sibling of ListFiles so existing callers stay untouched.
func (db *DB) ListFilesInFolder(ctx context.Context, userID string, folderID *string) ([]types.FileMetadata, error) {
	rows, err := db.pool.Query(ctx,
		`SELECT id, user_id, original_name, original_size, compressed_size, encrypted_size, chunk_count, sha256, sha256_scheme, salt, iv, wrapped_cek, status, created_at, folder_id, encrypted_name, deleted_at, encrypted_style, health,
		        COALESCE((SELECT c.platform FROM chunks c WHERE c.file_id = files.id LIMIT 1), '') AS platform
		 FROM files
		 WHERE user_id = $1 AND status = 'complete' AND deleted_at IS NULL AND folder_id IS NOT DISTINCT FROM $2
		 ORDER BY created_at DESC`,
		userID, folderID,
	)
	if err != nil {
		return nil, fmt.Errorf("list files in folder: %w", err)
	}
	defer rows.Close()

	var files []types.FileMetadata
	for rows.Next() {
		var (
			f         types.FileMetadata
			deletedAt *time.Time
		)
		if err := rows.Scan(&f.ID, &f.UserID, &f.OriginalName, &f.OriginalSize, &f.CompressedSize,
			&f.EncryptedSize, &f.ChunkCount, &f.SHA256, &f.SHA256Scheme, &f.Salt, &f.IV, &f.WrappedCEK, &f.Status, &f.CreatedAt,
			&f.FolderID, &f.EncryptedName, &deletedAt, &f.EncryptedStyle, &f.Health, &f.Platform); err != nil {
			return nil, fmt.Errorf("scan file: %w", err)
		}
		f.DeletedAt = folderTimeStr(deletedAt)
		files = append(files, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate files: %w", err)
	}
	return files, nil
}

// GetChunksForFile returns all uploaded chunks belonging to a file, optionally scoped by user.
func (db *DB) GetChunksForFile(ctx context.Context, fileID string, userIDs ...string) ([]types.ChunkRef, error) {
	query := `SELECT chunk_id, file_id, user_id, idx, size, sha256, platform, account, repo, remote_path
		 FROM chunks WHERE file_id = $1 AND remote_path != ''`
	args := []interface{}{fileID}
	if len(userIDs) > 0 && userIDs[0] != "" {
		query += ` AND user_id = $2`
		args = append(args, userIDs[0])
	}
	query += ` ORDER BY idx`
	rows, err := db.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("get chunks: %w", err)
	}
	defer rows.Close()

	var chunks []types.ChunkRef
	for rows.Next() {
		var c types.ChunkRef
		if err := rows.Scan(&c.ChunkID, &c.FileID, &c.UserID, &c.Index, &c.Size, &c.SHA256,
			&c.Platform, &c.Account, &c.Repo, &c.RemotePath); err != nil {
			return nil, fmt.Errorf("scan chunk: %w", err)
		}
		chunks = append(chunks, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate chunks: %w", err)
	}
	return chunks, nil
}

// DeleteFile removes a file from the index and queues its synced chunks for
// deferred remote deletion. It returns the chunk IDs of NOT-yet-synced chunks
// (remote_path = ”): those never reached a platform, so there is nothing to
// queue, but their staged .enc files still sit in the staging dir and the
// caller must remove them (best-effort) or they leak server disk forever.
func (db *DB) DeleteFile(ctx context.Context, userID, fileID string) ([]string, error) {
	tx, err := db.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback(ctx)

	// Decrement repos.used_bytes for each affected repo (before chunks are deleted)
	rows, err := tx.Query(ctx,
		`SELECT repo, SUM(size) FROM chunks
		 WHERE file_id = $1 AND user_id = $2 AND remote_path != ''
		 GROUP BY repo`,
		fileID, userID,
	)
	if err != nil {
		return nil, fmt.Errorf("aggregate chunk sizes: %w", err)
	}
	type repoUsage struct {
		repoURL string
		size    int64
	}
	var decrements []repoUsage
	for rows.Next() {
		var ru repoUsage
		if err := rows.Scan(&ru.repoURL, &ru.size); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan repo usage: %w", err)
		}
		decrements = append(decrements, ru)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate repo usage: %w", err)
	}

	for _, d := range decrements {
		if _, err := tx.Exec(ctx,
			`UPDATE repos SET used_bytes = GREATEST(used_bytes - $1, 0)
			 WHERE url = $2 AND user_id = $3`,
			d.size, d.repoURL, userID,
		); err != nil {
			return nil, fmt.Errorf("decrement repo usage: %w", err)
		}
	}

	// Move chunks that have (or may have) a platform blob to pending_deletions
	// before removing them. A chunk is deletable if it synced (remote_path set)
	// OR if it was planned for upload (planned_remote_path set), the latter
	// covers the crash window where Upload succeeded but the remote_path write
	// didn't, which would otherwise strand an untrackable blob. The effective
	// path prefers the confirmed remote_path and falls back to the planned one.
	// Deleting a planned-but-never-uploaded path is a harmless no-op.
	if _, err := tx.Exec(ctx,
		`INSERT INTO pending_deletions (user_id, platform, account, repo, remote_path)
		 SELECT user_id, platform, account, repo, `+deletionLocatorExpr+` FROM chunks
		 WHERE file_id = $1 AND user_id = $2 AND `+deletionLocatorExpr+` IS NOT NULL`,
		fileID, userID,
	); err != nil {
		return nil, fmt.Errorf("queue deletions: %w", err)
	}

	// Collect the unsynced chunk IDs so the caller can remove their staged files.
	stagedRows, err := tx.Query(ctx,
		`SELECT chunk_id FROM chunks WHERE file_id = $1 AND user_id = $2 AND remote_path = ''`,
		fileID, userID,
	)
	if err != nil {
		return nil, fmt.Errorf("list staged chunks: %w", err)
	}
	var staged []string
	for stagedRows.Next() {
		var id string
		if err := stagedRows.Scan(&id); err != nil {
			stagedRows.Close()
			return nil, fmt.Errorf("scan staged chunk: %w", err)
		}
		staged = append(staged, id)
	}
	stagedRows.Close()
	if err := stagedRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate staged chunks: %w", err)
	}

	if _, err := tx.Exec(ctx, `DELETE FROM chunks WHERE file_id = $1 AND user_id = $2`, fileID, userID); err != nil {
		return nil, fmt.Errorf("delete chunks: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM files WHERE id = $1 AND user_id = $2`, fileID, userID); err != nil {
		return nil, fmt.Errorf("delete file: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit: %w", err)
	}
	return staged, nil
}

// DeleteFilesBatch deletes many files in a single transaction using set-based SQL,
// returning the number of files actually removed. This replaces the old pattern of
// looping DeleteFile once per id (~7 round-trips * N files, all serial) with a fixed
// ~4 statements regardless of N: the difference between minutes and milliseconds on
// a large multi-select. As with DeleteFile, chunk refs are copied into
// pending_deletions for deferred remote cleanup before the rows are removed.
//
// fileIDs is cast to uuid[] so the uuid = ANY(...) comparisons type-check.
func (db *DB) DeleteFilesBatch(ctx context.Context, userID string, fileIDs []string) (int, []string, error) {
	if len(fileIDs) == 0 {
		return 0, nil, nil
	}

	tx, err := db.pool.Begin(ctx)
	if err != nil {
		return 0, nil, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback(ctx)

	// Decrement repos.used_bytes for every affected repo in one statement.
	if _, err := tx.Exec(ctx,
		`UPDATE repos r SET used_bytes = GREATEST(r.used_bytes - agg.total, 0)
		 FROM (
		     SELECT repo, SUM(size) AS total FROM chunks
		     WHERE user_id = $1 AND file_id = ANY($2::uuid[]) AND remote_path != ''
		     GROUP BY repo
		 ) agg
		 WHERE r.url = agg.repo AND r.user_id = $1`,
		userID, fileIDs,
	); err != nil {
		return 0, nil, fmt.Errorf("decrement repo usage: %w", err)
	}

	// Queue remote chunk deletions before deleting the chunk rows. A chunk is
	// deletable if it synced (remote_path set) or was planned for upload
	// (planned_remote_path set: covers the crash window); the effective path
	// prefers remote_path and falls back to the planned one.
	if _, err := tx.Exec(ctx,
		`INSERT INTO pending_deletions (user_id, platform, account, repo, remote_path)
		 SELECT user_id, platform, account, repo, `+deletionLocatorExpr+` FROM chunks
		 WHERE user_id = $1 AND file_id = ANY($2::uuid[]) AND `+deletionLocatorExpr+` IS NOT NULL`,
		userID, fileIDs,
	); err != nil {
		return 0, nil, fmt.Errorf("queue deletions: %w", err)
	}

	// Collect unsynced chunk IDs (never reached a platform) so the caller can
	// remove their staged .enc files, mirrors DeleteFile's single-file cleanup.
	stagedRows, err := tx.Query(ctx,
		`SELECT chunk_id FROM chunks WHERE user_id = $1 AND file_id = ANY($2::uuid[]) AND remote_path = ''`,
		userID, fileIDs,
	)
	if err != nil {
		return 0, nil, fmt.Errorf("list staged chunks: %w", err)
	}
	var staged []string
	for stagedRows.Next() {
		var id string
		if err := stagedRows.Scan(&id); err != nil {
			stagedRows.Close()
			return 0, nil, fmt.Errorf("scan staged chunk: %w", err)
		}
		staged = append(staged, id)
	}
	stagedRows.Close()
	if err := stagedRows.Err(); err != nil {
		return 0, nil, fmt.Errorf("iterate staged chunks: %w", err)
	}

	if _, err := tx.Exec(ctx,
		`DELETE FROM chunks WHERE user_id = $1 AND file_id = ANY($2::uuid[])`,
		userID, fileIDs,
	); err != nil {
		return 0, nil, fmt.Errorf("delete chunks: %w", err)
	}

	tag, err := tx.Exec(ctx,
		`DELETE FROM files WHERE user_id = $1 AND id = ANY($2::uuid[])`,
		userID, fileIDs,
	)
	if err != nil {
		return 0, nil, fmt.Errorf("delete files: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, nil, fmt.Errorf("commit: %w", err)
	}
	return int(tag.RowsAffected()), staged, nil
}

// PendingDeletion represents a chunk queued for remote deletion.
// UserID is "" for orphaned items whose user has since been deleted (the FK
// sets user_id NULL on user deletion) and for anonymous-send chunk deletions;
// the worker falls back to the global adapter set for those.
type PendingDeletion struct {
	ID         int64
	UserID     string
	Platform   string
	Account    string
	Repo       string
	RemotePath string
	Attempts   int
}

// GetPendingDeletions returns up to `limit` pending deletions with fewer than maxAttempts.
//
// Ordered by attempts first (then age): this rotates a persistently-failing item to
// the back of the queue so the drain loop keeps making forward progress on fresh items
// instead of re-fetching and re-failing the same oldest batch every pass (head-of-line
// blocking). It also matches the (attempts, created_at) index for an index-ordered scan.
func (db *DB) GetPendingDeletions(ctx context.Context, limit, maxAttempts int) ([]PendingDeletion, error) {
	return db.getPendingDeletionsRange(ctx, limit, 0, maxAttempts)
}

// GetStalePendingDeletions is the slow retry lane: items that already exhausted
// the fast worker's attempt budget (attempts >= minAttempts) but are still under
// the hard cap. The 6-hourly cleanup batch gives these a second chance, e.g. a
// platform outage that outlasted the fast retries, instead of stranding the
// remote blob forever after 5 quick failures.
func (db *DB) GetStalePendingDeletions(ctx context.Context, limit, minAttempts, maxAttempts int) ([]PendingDeletion, error) {
	return db.getPendingDeletionsRange(ctx, limit, minAttempts, maxAttempts)
}

func (db *DB) getPendingDeletionsRange(ctx context.Context, limit, minAttempts, maxAttempts int) ([]PendingDeletion, error) {
	rows, err := db.pool.Query(ctx,
		`SELECT id, COALESCE(user_id::text, ''), platform, account, repo, remote_path, attempts
		 FROM pending_deletions WHERE attempts >= $1 AND attempts < $2
		 ORDER BY attempts ASC, created_at ASC LIMIT $3`,
		minAttempts, maxAttempts, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("get pending deletions: %w", err)
	}
	defer rows.Close()

	var items []PendingDeletion
	for rows.Next() {
		var d PendingDeletion
		if err := rows.Scan(&d.ID, &d.UserID, &d.Platform, &d.Account, &d.Repo, &d.RemotePath, &d.Attempts); err != nil {
			return nil, fmt.Errorf("scan pending deletion: %w", err)
		}
		items = append(items, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate deletions: %w", err)
	}
	return items, nil
}

// MarkDeletionDone removes a completed deletion from the queue.
func (db *DB) MarkDeletionDone(ctx context.Context, id int64) error {
	_, err := db.pool.Exec(ctx, `DELETE FROM pending_deletions WHERE id = $1`, id)
	return err
}

// MarkDeletionFailed increments the attempt count and records the error.
func (db *DB) MarkDeletionFailed(ctx context.Context, id int64, errMsg string) error {
	_, err := db.pool.Exec(ctx,
		`UPDATE pending_deletions SET attempts = attempts + 1, last_error = $1 WHERE id = $2`,
		errMsg, id,
	)
	return err
}

// SyncQueueStats is a snapshot of the background sync and deletion queues.
type SyncQueueStats struct {
	Pending          int64
	Abandoned        int64
	Uncommitted      int64
	PendingDeletions int64
}

// SyncQueueStats counts chunks waiting to sync, chunks that hit maxAttempts
// without syncing, pushed-but-unverified chunks, and queued remote deletions.
func (db *DB) SyncQueueStats(ctx context.Context, maxAttempts int) (SyncQueueStats, error) {
	var st SyncQueueStats
	err := db.pool.QueryRow(ctx,
		`SELECT
		     COUNT(*) FILTER (WHERE remote_path = '' AND sync_attempts < $1),
		     COUNT(*) FILTER (WHERE remote_path = '' AND sync_attempts >= $1),
		     COUNT(*) FILTER (WHERE remote_path <> '' AND committed = FALSE),
		     (SELECT COUNT(*) FROM pending_deletions)
		 FROM chunks`, maxAttempts,
	).Scan(&st.Pending, &st.Abandoned, &st.Uncommitted, &st.PendingDeletions)
	if err != nil {
		return st, fmt.Errorf("sync queue stats: %w", err)
	}
	return st, nil
}

// PendingDeletionCount returns how many deletions are queued.
func (db *DB) PendingDeletionCount(ctx context.Context) (int, error) {
	var count int
	err := db.pool.QueryRow(ctx, `SELECT COUNT(*) FROM pending_deletions`).Scan(&count)
	return count, err
}

// InsertRepo adds a repo to the pool.
func (db *DB) InsertRepo(ctx context.Context, userID string, r *types.RepoInfo) error {
	_, err := db.pool.Exec(ctx,
		`INSERT INTO repos (id, user_id, platform, account, name, url, used_bytes, max_bytes, active)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		r.ID, userID, r.Platform, r.Account, r.Name, r.URL, r.UsedBytes, r.MaxBytes, r.Active,
	)
	if err != nil {
		return fmt.Errorf("insert repo: %w", err)
	}
	return nil
}

// GetActiveRepo returns the current active repo for a platform and account for a user.
func (db *DB) GetActiveRepo(ctx context.Context, userID, platform, account string) (*types.RepoInfo, error) {
	row := db.pool.QueryRow(ctx,
		`SELECT id, user_id, platform, account, name, url, used_bytes, max_bytes, active
		 FROM repos WHERE user_id = $1 AND platform = $2 AND account = $3 AND active = TRUE LIMIT 1`,
		userID, platform, account,
	)

	r := &types.RepoInfo{}
	err := row.Scan(&r.ID, &r.UserID, &r.Platform, &r.Account, &r.Name, &r.URL, &r.UsedBytes, &r.MaxBytes, &r.Active)
	if err != nil {
		return nil, fmt.Errorf("get active repo: %w", err)
	}
	return r, nil
}

// UpdateRepoUsage updates the used_bytes for a repo.
func (db *DB) UpdateRepoUsage(ctx context.Context, repoID string, usedBytes int64) error {
	_, err := db.pool.Exec(ctx, `UPDATE repos SET used_bytes = $1 WHERE id = $2`, usedBytes, repoID)
	if err != nil {
		return fmt.Errorf("update repo usage: %w", err)
	}
	return nil
}

// DeactivateRepo marks a repo as inactive (full).
func (db *DB) DeactivateRepo(ctx context.Context, repoID string) error {
	_, err := db.pool.Exec(ctx, `UPDATE repos SET active = FALSE WHERE id = $1`, repoID)
	if err != nil {
		return fmt.Errorf("deactivate repo: %w", err)
	}
	return nil
}

// ListRepos returns all repos for a user, optionally filtered by platform.
func (db *DB) ListRepos(ctx context.Context, userID, platform string) ([]types.RepoInfo, error) {
	query := `SELECT id, user_id, platform, account, name, url, used_bytes, max_bytes, active FROM repos WHERE user_id = $1`
	args := []interface{}{userID}
	if platform != "" {
		query += ` AND platform = $2`
		args = append(args, platform)
	}
	query += ` ORDER BY active DESC, name`

	rows, err := db.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list repos: %w", err)
	}
	defer rows.Close()

	var repos []types.RepoInfo
	for rows.Next() {
		var r types.RepoInfo
		if err := rows.Scan(&r.ID, &r.UserID, &r.Platform, &r.Account, &r.Name, &r.URL, &r.UsedBytes, &r.MaxBytes, &r.Active); err != nil {
			return nil, fmt.Errorf("scan repo: %w", err)
		}
		repos = append(repos, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate repos: %w", err)
	}
	return repos, nil
}

// UpdateFileStatus updates the status of a file ('uploading' or 'complete').
func (db *DB) UpdateFileStatus(ctx context.Context, fileID, status string) error {
	_, err := db.pool.Exec(ctx, `UPDATE files SET status = $1 WHERE id = $2`, status, fileID)
	if err != nil {
		return fmt.Errorf("update file status: %w", err)
	}
	return nil
}

// ListIncompleteFiles returns all files with status='uploading'.
func (db *DB) ListIncompleteFiles(ctx context.Context) ([]types.FileMetadata, error) {
	rows, err := db.pool.Query(ctx,
		`SELECT id, user_id, original_name, original_size, compressed_size, encrypted_size, chunk_count, sha256, salt, iv, wrapped_cek, status, created_at
		 FROM files WHERE status = 'uploading' ORDER BY created_at DESC`,
	)
	if err != nil {
		return nil, fmt.Errorf("list incomplete files: %w", err)
	}
	defer rows.Close()

	var files []types.FileMetadata
	for rows.Next() {
		var f types.FileMetadata
		if err := rows.Scan(&f.ID, &f.UserID, &f.OriginalName, &f.OriginalSize, &f.CompressedSize,
			&f.EncryptedSize, &f.ChunkCount, &f.SHA256, &f.Salt, &f.IV, &f.WrappedCEK, &f.Status, &f.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan incomplete file: %w", err)
		}
		files = append(files, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate incomplete files: %w", err)
	}
	return files, nil
}

// UpdateChunkRemotePath sets the remote_path for a chunk after successful upload.
// UpdateChunkRemotePath sets the remote_path for a chunk after successful upload
// and returns the number of rows updated. Zero means the chunk row is gone:
// typically because the file was purged while the upload was in flight, which
// the sync worker treats as a signal to queue the just-uploaded blob for deletion
// instead of leaking it.
func (db *DB) UpdateChunkRemotePath(ctx context.Context, chunkID, remotePath string) (int64, error) {
	tag, err := db.pool.Exec(ctx, `UPDATE chunks SET remote_path = $1 WHERE chunk_id = $2`, remotePath, chunkID)
	if err != nil {
		return 0, fmt.Errorf("update chunk remote path: %w", err)
	}
	return tag.RowsAffected(), nil
}

// QueueChunkDeletion enqueues a single remote blob for asynchronous deletion.
// Used by the sync worker when an upload lands but its chunk row has vanished
// (purged mid-flight), so the orphaned blob is still cleaned up. remotePath must
// be a real platform locator (never a Telegram planned filename).
func (db *DB) QueueChunkDeletion(ctx context.Context, userID, platform, account, repo, remotePath string) error {
	if remotePath == "" {
		return nil
	}
	var uid interface{}
	if userID != "" {
		uid = userID
	}
	_, err := db.pool.Exec(ctx,
		`INSERT INTO pending_deletions (user_id, platform, account, repo, remote_path)
		 VALUES ($1, $2, $3, $4, $5)`,
		uid, platform, account, repo, remotePath,
	)
	if err != nil {
		return fmt.Errorf("queue chunk deletion: %w", err)
	}
	return nil
}

// KnownRemotePaths returns the set of remote paths the DB legitimately accounts
// for in a repo: every chunk's confirmed remote_path (or, if not yet synced, its
// planned_remote_path), plus anything already queued in pending_deletions for
// that repo. A blob physically present on the platform but NOT in this set is an
// orphan, nothing in the DB references it and nothing is scheduled to remove it.
// Used by the report-only reconciliation sweep. pending_deletions is matched by
// (platform, account, repo) because its user_id can be NULL (account-deleted or
// anonymous-send items).
func (db *DB) KnownRemotePaths(ctx context.Context, userID, platform, account, repoURL string) (map[string]bool, error) {
	known := make(map[string]bool)

	chunkRows, err := db.pool.Query(ctx,
		`SELECT COALESCE(NULLIF(remote_path, ''), planned_remote_path) FROM chunks
		 WHERE user_id = $1 AND repo = $2
		   AND COALESCE(NULLIF(remote_path, ''), planned_remote_path) <> ''`,
		userID, repoURL,
	)
	if err != nil {
		return nil, fmt.Errorf("query chunk paths: %w", err)
	}
	for chunkRows.Next() {
		var p string
		if err := chunkRows.Scan(&p); err != nil {
			chunkRows.Close()
			return nil, fmt.Errorf("scan chunk path: %w", err)
		}
		known[p] = true
	}
	chunkRows.Close()
	if err := chunkRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate chunk paths: %w", err)
	}

	pendRows, err := db.pool.Query(ctx,
		`SELECT remote_path FROM pending_deletions WHERE platform = $1 AND account = $2 AND repo = $3`,
		platform, account, repoURL,
	)
	if err != nil {
		return nil, fmt.Errorf("query pending deletion paths: %w", err)
	}
	for pendRows.Next() {
		var p string
		if err := pendRows.Scan(&p); err != nil {
			pendRows.Close()
			return nil, fmt.Errorf("scan pending path: %w", err)
		}
		known[p] = true
	}
	pendRows.Close()
	if err := pendRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate pending paths: %w", err)
	}

	return known, nil
}

// SetPlannedRemotePath records the disguised path the sync worker is ABOUT to
// upload a chunk to, before the upload call. Because remote_path is only written
// after a successful upload, this is the only durable record of a blob written in
// the crash window between adapter.Upload succeeding and UpdateChunkRemotePath
// committing: deletion falls back to it so such a blob is still purgeable.
func (db *DB) SetPlannedRemotePath(ctx context.Context, chunkID, plannedPath string) error {
	_, err := db.pool.Exec(ctx,
		`UPDATE chunks SET planned_remote_path = $1 WHERE chunk_id = $2`, plannedPath, chunkID)
	if err != nil {
		return fmt.Errorf("set planned remote path: %w", err)
	}
	return nil
}

// InsertFileWithChunks atomically inserts a file and its chunk placeholders in a single transaction.
func (db *DB) InsertFileWithChunks(ctx context.Context, userID string, f *types.FileMetadata, chunks []*types.ChunkRef) error {
	tx, err := db.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback(ctx)

	status := f.Status
	if status == "" {
		status = types.StatusComplete
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO files (id, user_id, original_name, encrypted_name, original_size, compressed_size, encrypted_size, chunk_count, sha256, sha256_scheme, salt, iv, wrapped_cek, status)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)`,
		f.ID, userID, f.OriginalName, f.EncryptedName, f.OriginalSize, f.CompressedSize, f.EncryptedSize,
		f.ChunkCount, f.SHA256, sha256SchemeOrDefault(f.SHA256Scheme), f.Salt, f.IV, f.WrappedCEK, status,
	); err != nil {
		return fmt.Errorf("insert file: %w", err)
	}

	if len(chunks) > 0 {
		query := `INSERT INTO chunks (chunk_id, file_id, user_id, idx, size, sha256, platform, account, repo, remote_path) VALUES `
		args := make([]interface{}, 0, len(chunks)*10)
		for i, c := range chunks {
			if i > 0 {
				query += ","
			}
			base := i * 10
			query += fmt.Sprintf("($%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d)",
				base+1, base+2, base+3, base+4, base+5, base+6, base+7, base+8, base+9, base+10)
			args = append(args, c.ChunkID, c.FileID, userID, c.Index, c.Size, c.SHA256, c.Platform, c.Account, c.Repo, c.RemotePath)
		}
		if _, err := tx.Exec(ctx, query, args...); err != nil {
			return fmt.Errorf("insert chunks: %w", err)
		}
	}

	return tx.Commit(ctx)
}

// GetPendingChunksForFile returns chunks with empty remote_path (not yet uploaded).
func (db *DB) GetPendingChunksForFile(ctx context.Context, fileID string) ([]types.ChunkRef, error) {
	rows, err := db.pool.Query(ctx,
		`SELECT chunk_id, file_id, user_id, idx, size, sha256, platform, account, repo, remote_path
		 FROM chunks WHERE file_id = $1 AND remote_path = '' ORDER BY idx`, fileID,
	)
	if err != nil {
		return nil, fmt.Errorf("get pending chunks: %w", err)
	}
	defer rows.Close()

	var chunks []types.ChunkRef
	for rows.Next() {
		var c types.ChunkRef
		if err := rows.Scan(&c.ChunkID, &c.FileID, &c.UserID, &c.Index, &c.Size, &c.SHA256,
			&c.Platform, &c.Account, &c.Repo, &c.RemotePath); err != nil {
			return nil, fmt.Errorf("scan pending chunk: %w", err)
		}
		chunks = append(chunks, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate pending chunks: %w", err)
	}
	return chunks, nil
}

// --- Upload Session Queries (client-side encryption) ---

// CreateUploadSession creates a new upload session and returns its ID.
func (db *DB) CreateUploadSession(ctx context.Context, s *types.UploadSession) (string, error) {
	return insertUploadSession(ctx, db.pool, s)
}

func insertUploadSession(ctx context.Context, q relayQuerier, s *types.UploadSession) (string, error) {
	var id string
	err := q.QueryRow(ctx,
		`INSERT INTO upload_sessions (user_id, file_id, filename, encrypted_name, original_size, salt, sha256, sha256_scheme, chunk_count, chunk_size, platform, account, repo_id, repo_url, mode, client, relay_reserve)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17)
		 RETURNING id`,
		s.UserID, s.FileID, s.Filename, s.EncryptedName, s.OriginalSize, s.Salt, s.SHA256, sha256SchemeOrDefault(s.SHA256Scheme), s.ChunkCount, s.ChunkSize,
		s.Platform, s.Account, s.RepoID, s.RepoURL, uploadModeOrDefault(s.Mode), s.Client, s.RelayReserve,
	).Scan(&id)
	if err != nil {
		return "", fmt.Errorf("create upload session: %w", err)
	}
	return id, nil
}

// GetUploadSession retrieves an upload session by ID, scoped to a user.
func (db *DB) GetUploadSession(ctx context.Context, sessionID, userID string) (*types.UploadSession, error) {
	s := &types.UploadSession{}
	err := db.pool.QueryRow(ctx,
		`SELECT id, user_id, file_id, filename, encrypted_name, original_size, salt, sha256, sha256_scheme, chunk_count, chunk_size,
		        platform, account, repo_id, repo_url, mode, uploaded_chunks, status, created_at, expires_at, relay_reserve
		 FROM upload_sessions WHERE id = $1 AND user_id = $2`,
		sessionID, userID,
	).Scan(&s.ID, &s.UserID, &s.FileID, &s.Filename, &s.EncryptedName, &s.OriginalSize, &s.Salt, &s.SHA256, &s.SHA256Scheme, &s.ChunkCount, &s.ChunkSize,
		&s.Platform, &s.Account, &s.RepoID, &s.RepoURL, &s.Mode, &s.UploadedChunks, &s.Status, &s.CreatedAt, &s.ExpiresAt, &s.RelayReserve)
	if err != nil {
		return nil, fmt.Errorf("get upload session: %w", err)
	}
	return s, nil
}

// FindActiveUploadSession returns the newest active, unexpired upload session
// for the exact file identity (user + content sha256 + original size), or an
// error wrapping pgx.ErrNoRows when none exists. The join to files guarantees
// the session's file row still exists (i.e. the session is actually resumable).
// This is what makes upload resume server-authoritative: a re-init of the same
// file from any device lands back on the original session, and therefore the
// original platform: with no client-side state needed.
func (db *DB) FindActiveUploadSession(ctx context.Context, userID, sha256 string, originalSize int64) (*types.UploadSession, error) {
	s := &types.UploadSession{}
	err := db.pool.QueryRow(ctx,
		`SELECT us.id, us.user_id, us.file_id, us.filename, us.encrypted_name, us.original_size, us.salt, us.sha256, us.sha256_scheme,
		        us.chunk_count, us.chunk_size, us.platform, us.account, us.repo_id, us.repo_url, us.mode,
		        us.uploaded_chunks, us.status, us.created_at, us.expires_at
		 FROM upload_sessions us
		 JOIN files f ON f.id = us.file_id
		 WHERE us.user_id = $1 AND f.sha256 = $2 AND us.original_size = $3
		   AND us.status = 'active' AND us.expires_at > NOW()
		 ORDER BY us.created_at DESC
		 LIMIT 1`,
		userID, sha256, originalSize,
	).Scan(&s.ID, &s.UserID, &s.FileID, &s.Filename, &s.EncryptedName, &s.OriginalSize, &s.Salt, &s.SHA256, &s.SHA256Scheme,
		&s.ChunkCount, &s.ChunkSize, &s.Platform, &s.Account, &s.RepoID, &s.RepoURL, &s.Mode,
		&s.UploadedChunks, &s.Status, &s.CreatedAt, &s.ExpiresAt)
	if err != nil {
		return nil, fmt.Errorf("find active upload session: %w", err)
	}
	return s, nil
}

// ListActiveUploadSessions returns a user's not-yet-complete, unexpired upload
// sessions: the data behind the "unfinished uploads" UI (filename, platform,
// progress, expiry). Newest first. Selects only display fields (no salt/sha256).
func (db *DB) ListActiveUploadSessions(ctx context.Context, userID string) ([]types.UploadSession, error) {
	rows, err := db.pool.Query(ctx,
		`SELECT id, file_id, filename, encrypted_name, original_size, platform, account, chunk_count, chunk_size, uploaded_chunks, created_at, expires_at
		 FROM upload_sessions
		 WHERE user_id = $1 AND status = 'active' AND expires_at > NOW()
		 ORDER BY created_at DESC`,
		userID,
	)
	if err != nil {
		return nil, fmt.Errorf("list active upload sessions: %w", err)
	}
	defer rows.Close()

	var sessions []types.UploadSession
	for rows.Next() {
		var s types.UploadSession
		if err := rows.Scan(&s.ID, &s.FileID, &s.Filename, &s.EncryptedName, &s.OriginalSize, &s.Platform, &s.Account,
			&s.ChunkCount, &s.ChunkSize, &s.UploadedChunks, &s.CreatedAt, &s.ExpiresAt); err != nil {
			return nil, fmt.Errorf("scan upload session: %w", err)
		}
		sessions = append(sessions, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate upload sessions: %w", err)
	}
	return sessions, nil
}

// IncrementSessionChunks atomically increments the uploaded_chunks counter and
// returns the new count, so concurrent uploaders can compute progress from the
// post-increment value instead of a stale read. Each chunk also pushes the
// session's expiry out to 7 days from now, so an upload that keeps progressing
// never expires under it.
func (db *DB) IncrementSessionChunks(ctx context.Context, sessionID string) (int, error) {
	var uploaded int
	err := db.pool.QueryRow(ctx,
		`UPDATE upload_sessions SET uploaded_chunks = uploaded_chunks + 1, last_active_at = NOW(),
		        expires_at = GREATEST(expires_at, NOW() + INTERVAL '7 days')
		 WHERE id = $1 RETURNING uploaded_chunks`,
		sessionID,
	).Scan(&uploaded)
	if err != nil {
		return 0, fmt.Errorf("increment session chunks: %w", err)
	}
	return uploaded, nil
}

// UpdateUploadSessionRepo repoints an active session at a different repo. Used
// by the presign self-heal when the platform has removed the session's repo out
// from under it (e.g. HuggingFace deleting a repo): the session rotates to a
// fresh pool repo and its remaining chunks upload there.
func (db *DB) UpdateUploadSessionRepo(ctx context.Context, sessionID, repoID, repoURL string) error {
	_, err := db.pool.Exec(ctx,
		`UPDATE upload_sessions SET repo_id = $2, repo_url = $3 WHERE id = $1`,
		sessionID, repoID, repoURL,
	)
	if err != nil {
		return fmt.Errorf("update upload session repo: %w", err)
	}
	return nil
}

// CompleteUploadSession marks a session as complete.
func (db *DB) CompleteUploadSession(ctx context.Context, sessionID string) error {
	_, err := db.pool.Exec(ctx,
		`WITH done AS (UPDATE upload_sessions SET status = 'complete' WHERE id = $1 RETURNING id)
		 DELETE FROM upload_presigns WHERE session_id IN (SELECT id FROM done)`,
		sessionID,
	)
	if err != nil {
		return fmt.Errorf("complete upload session: %w", err)
	}
	return nil
}

// CancelUploadSession marks a session as cancelled.
func (db *DB) CancelUploadSession(ctx context.Context, sessionID string) error {
	_, err := db.pool.Exec(ctx,
		`UPDATE upload_sessions SET status = 'cancelled' WHERE id = $1`,
		sessionID,
	)
	if err != nil {
		return fmt.Errorf("cancel upload session: %w", err)
	}
	return nil
}

// GetUploadedChunkIndices returns the indices of chunks already uploaded for a session's file.
func (db *DB) GetUploadedChunkIndices(ctx context.Context, fileID string) ([]int, error) {
	rows, err := db.pool.Query(ctx,
		`SELECT idx FROM chunks WHERE file_id = $1 AND remote_path != '' ORDER BY idx`, fileID,
	)
	if err != nil {
		return nil, fmt.Errorf("get uploaded chunk indices: %w", err)
	}
	defer rows.Close()

	var indices []int
	for rows.Next() {
		var idx int
		if err := rows.Scan(&idx); err != nil {
			return nil, fmt.Errorf("scan chunk index: %w", err)
		}
		indices = append(indices, idx)
	}
	return indices, rows.Err()
}

// GetTotalChunkSize returns the sum of all chunk sizes for a file.
func (db *DB) GetTotalChunkSize(ctx context.Context, fileID string) (int64, error) {
	var total int64
	err := db.pool.QueryRow(ctx,
		`SELECT COALESCE(SUM(size), 0) FROM chunks WHERE file_id = $1 AND remote_path != ''`,
		fileID,
	).Scan(&total)
	return total, err
}

// CountActiveUploadSessions returns the number of active upload sessions for a user.
func (db *DB) CountActiveUploadSessions(ctx context.Context, userID string) (int, error) {
	var count int
	err := db.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM upload_sessions WHERE user_id = $1 AND status = 'active' AND expires_at > NOW()`,
		userID,
	).Scan(&count)
	return count, err
}

// CleanupExpiredUploadSessions cancels expired active sessions and hard-deletes
// their orphaned 'uploading' files: queueing every already-synced chunk into
// pending_deletions FIRST (all in one transaction), exactly like DeleteFile.
// Without the queueing step, the chunks.file_id CASCADE silently erased the only
// reference to chunks the sync worker had already pushed to the platforms,
// orphaning them there forever.
//
// Returns the number of sessions cancelled plus the chunk IDs of UNsynced
// chunks (remote_path = ”): those never left the server, so the caller must
// remove their staged .enc files from the staging dir (best-effort).
func (db *DB) CleanupExpiredUploadSessions(ctx context.Context) (int, []string, error) {
	tx, err := db.pool.Begin(ctx)
	if err != nil {
		return 0, nil, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback(ctx)

	// Mark expired sessions as cancelled
	tag, err := tx.Exec(ctx,
		`UPDATE upload_sessions SET status = 'cancelled' WHERE status = 'active' AND expires_at < NOW()`,
	)
	if err != nil {
		return 0, nil, fmt.Errorf("cleanup expired sessions: %w", err)
	}
	count := int(tag.RowsAffected())

	// The affected file set: still-'uploading' files whose session is cancelled
	// and expired. Deliberately the same predicate as the old DELETE (not just
	// this pass's UPDATE) so leftovers from earlier releases get cleaned too.
	const expiredFiles = `SELECT id FROM files WHERE status = 'uploading' AND id IN (
		SELECT file_id FROM upload_sessions WHERE status = 'cancelled' AND expires_at < NOW()
	)`

	// Decrement repos.used_bytes for the synced chunks, matching DeleteFile.
	if _, err := tx.Exec(ctx,
		`UPDATE repos r SET used_bytes = GREATEST(r.used_bytes - agg.total, 0)
		 FROM (
		     SELECT user_id, repo, SUM(size) AS total FROM chunks
		     WHERE file_id IN (`+expiredFiles+`) AND remote_path != ''
		     GROUP BY user_id, repo
		 ) agg
		 WHERE r.url = agg.repo AND r.user_id = agg.user_id`,
	); err != nil {
		return 0, nil, fmt.Errorf("decrement repo usage: %w", err)
	}

	// Queue chunks with a real-or-planned platform blob for remote deletion
	// BEFORE the file delete cascades the chunk rows away. Falling back to
	// planned_remote_path covers the crash window (Upload succeeded, remote_path
	// not yet written) so an abandoned-session blob is never stranded.
	if _, err := tx.Exec(ctx,
		`INSERT INTO pending_deletions (user_id, platform, account, repo, remote_path)
		 SELECT user_id, platform, account, repo, `+deletionLocatorExpr+` FROM chunks
		 WHERE file_id IN (`+expiredFiles+`) AND `+deletionLocatorExpr+` IS NOT NULL`,
	); err != nil {
		return 0, nil, fmt.Errorf("queue deletions: %w", err)
	}

	// Collect unsynced chunk IDs so the caller can remove their staged files.
	rows, err := tx.Query(ctx,
		`SELECT chunk_id FROM chunks WHERE file_id IN (`+expiredFiles+`) AND remote_path = ''`,
	)
	if err != nil {
		return 0, nil, fmt.Errorf("list staged chunks: %w", err)
	}
	var staged []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, nil, fmt.Errorf("scan staged chunk: %w", err)
		}
		staged = append(staged, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, nil, fmt.Errorf("iterate staged chunks: %w", err)
	}

	// Delete the orphaned files; chunks cascade via chunks.file_id.
	if _, err := tx.Exec(ctx, `DELETE FROM files WHERE id IN (`+expiredFiles+`)`); err != nil {
		return 0, nil, fmt.Errorf("delete expired files: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, nil, fmt.Errorf("commit: %w", err)
	}
	return count, staged, nil
}

// InsertClientChunk inserts a chunk uploaded by the client (already encrypted).
// Returns inserted=false when a row for this (file_id, idx) already exists, a
// racy duplicate PUT, so the caller can avoid double-counting uploaded_chunks.
// Relies on the uq_chunks_file_idx unique index (see schema.go). A chunk that
// would take the file past maxTotal is refused with ErrChunkExceedsDeclaredSize.
func (db *DB) InsertClientChunk(ctx context.Context, userID string, c *types.ChunkRef, maxTotal int64) (bool, error) {
	// committed=FALSE: this is the DIRECT-upload path (HuggingFace), where the
	// client PUT the LFS blob but no tree-pointer commit exists yet. The sync
	// worker's reconcile pass commits it and flips committed=TRUE only after
	// verifying the object is actually present on the platform, so a chunk is
	// never recorded durable on an uncommitted blob (the silent-loss bug).
	inserted, err := db.insertChunkWithinBudget(ctx, userID, c, false, maxTotal)
	if err != nil {
		return false, fmt.Errorf("insert client chunk: %w", err)
	}
	return inserted, nil
}

// GetChunkByIndex returns a single chunk by file ID and index (including pending-sync chunks).
func (db *DB) GetChunkByIndex(ctx context.Context, fileID string, index int, userIDs ...string) (*types.ChunkRef, error) {
	c := &types.ChunkRef{}
	query := `SELECT chunk_id, file_id, user_id, idx, size, sha256, platform, account, repo, remote_path, compressed, committed
		 FROM chunks WHERE file_id = $1 AND idx = $2`
	args := []interface{}{fileID, index}
	if len(userIDs) > 0 && userIDs[0] != "" {
		query += ` AND user_id = $3`
		args = append(args, userIDs[0])
	}
	err := db.pool.QueryRow(ctx, query, args...,
	).Scan(&c.ChunkID, &c.FileID, &c.UserID, &c.Index, &c.Size, &c.SHA256, &c.Platform, &c.Account, &c.Repo, &c.RemotePath, &c.Compressed, &c.Committed)
	if err != nil {
		return nil, fmt.Errorf("get chunk by index: %w", err)
	}
	return c, nil
}

// GetReceivedChunkIndices returns the DISTINCT indices of all chunks received for
// a file (including pending sync). DISTINCT is load-bearing: there is no
// UNIQUE(file_id, idx) constraint, so a racing duplicate PUT can insert a second
// row for the same index. A raw row count would then either (a) exceed ChunkCount
// and FALSELY fail completion ("not all chunks have been uploaded"), or (b) mask a
// genuinely-missing index and FALSELY pass completion on a corrupt file.
func (db *DB) GetReceivedChunkIndices(ctx context.Context, fileID string) ([]int, error) {
	rows, err := db.pool.Query(ctx,
		`SELECT DISTINCT idx FROM chunks WHERE file_id = $1 ORDER BY idx`, fileID,
	)
	if err != nil {
		return nil, fmt.Errorf("get received chunk indices: %w", err)
	}
	defer rows.Close()

	var indices []int
	for rows.Next() {
		var idx int
		if err := rows.Scan(&idx); err != nil {
			return nil, fmt.Errorf("scan chunk index: %w", err)
		}
		indices = append(indices, idx)
	}
	return indices, rows.Err()
}

// GetTotalReceivedChunkSize returns the sum of all chunk sizes for a file (including pending).
func (db *DB) GetTotalReceivedChunkSize(ctx context.Context, fileID string) (int64, error) {
	var total int64
	err := db.pool.QueryRow(ctx,
		`SELECT COALESCE(SUM(size), 0) FROM chunks WHERE file_id = $1`, fileID,
	).Scan(&total)
	return total, err
}

// GetPendingChunks returns chunks that have been received but not yet synced to
// the git platform and are still under the retry cap. Chunks at or above
// maxAttempts are skipped so a permanently-broken chunk (e.g. missing staging
// file) doesn't starve the queue or loop forever. Fewer-attempt chunks are
// returned first so a single stuck chunk can't block fresh ones.
func (db *DB) GetPendingChunks(ctx context.Context, limit, maxAttempts int) ([]types.ChunkRef, error) {
	rows, err := db.pool.Query(ctx,
		`SELECT chunk_id, file_id, user_id, idx, size, sha256, platform, account, repo, remote_path, planned_remote_path, compressed, sync_attempts
		 FROM chunks WHERE remote_path = '' AND sync_attempts < $1
		   AND (next_attempt_at IS NULL OR next_attempt_at <= NOW())
		 ORDER BY sync_attempts, chunk_id LIMIT $2`, maxAttempts, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("get pending chunks: %w", err)
	}
	defer rows.Close()

	var chunks []types.ChunkRef
	for rows.Next() {
		var c types.ChunkRef
		if err := rows.Scan(&c.ChunkID, &c.FileID, &c.UserID, &c.Index, &c.Size, &c.SHA256,
			&c.Platform, &c.Account, &c.Repo, &c.RemotePath, &c.PlannedRemotePath, &c.Compressed, &c.SyncAttempts); err != nil {
			return nil, fmt.Errorf("scan pending chunk: %w", err)
		}
		chunks = append(chunks, c)
	}
	return chunks, rows.Err()
}

// GetUncommittedChunks returns chunks that were uploaded (remote_path set) but
// whose platform commit has NOT been verified yet (committed = FALSE) and are
// still under the retry cap. This is the reconcile worker's work-list: for
// HuggingFace, the LFS blob exists but the tree pointer must still be committed
// and confirmed. Fewer-attempt chunks first so one stuck chunk can't starve fresh
// ones. Disjoint from GetPendingChunks (which requires remote_path = ”).
func (db *DB) GetUncommittedChunks(ctx context.Context, limit, maxAttempts int) ([]types.ChunkRef, error) {
	rows, err := db.pool.Query(ctx,
		`SELECT chunk_id, file_id, user_id, idx, size, sha256, platform, account, repo, remote_path, compressed, sync_attempts
		 FROM chunks WHERE committed = FALSE AND remote_path <> '' AND sync_attempts < $1
		   AND (next_attempt_at IS NULL OR next_attempt_at <= NOW())
		 ORDER BY sync_attempts, chunk_id LIMIT $2`, maxAttempts, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("get uncommitted chunks: %w", err)
	}
	defer rows.Close()

	var chunks []types.ChunkRef
	for rows.Next() {
		var c types.ChunkRef
		if err := rows.Scan(&c.ChunkID, &c.FileID, &c.UserID, &c.Index, &c.Size, &c.SHA256,
			&c.Platform, &c.Account, &c.Repo, &c.RemotePath, &c.Compressed, &c.SyncAttempts); err != nil {
			return nil, fmt.Errorf("scan uncommitted chunk: %w", err)
		}
		chunks = append(chunks, c)
	}
	return chunks, rows.Err()
}

// GetUncommittedChunksForFile returns the uploaded-but-not-yet-committed chunks
// of a single file: used to commit + verify a file's chunks synchronously on
// upload-complete, before the reconcile loop would otherwise get to them.
func (db *DB) GetUncommittedChunksForFile(ctx context.Context, fileID string) ([]types.ChunkRef, error) {
	rows, err := db.pool.Query(ctx,
		`SELECT chunk_id, file_id, user_id, idx, size, sha256, platform, account, repo, remote_path, compressed, sync_attempts
		 FROM chunks WHERE file_id = $1 AND committed = FALSE AND remote_path <> ''`, fileID,
	)
	if err != nil {
		return nil, fmt.Errorf("get uncommitted chunks for file: %w", err)
	}
	defer rows.Close()

	var chunks []types.ChunkRef
	for rows.Next() {
		var c types.ChunkRef
		if err := rows.Scan(&c.ChunkID, &c.FileID, &c.UserID, &c.Index, &c.Size, &c.SHA256,
			&c.Platform, &c.Account, &c.Repo, &c.RemotePath, &c.Compressed, &c.SyncAttempts); err != nil {
			return nil, fmt.Errorf("scan uncommitted chunk: %w", err)
		}
		chunks = append(chunks, c)
	}
	return chunks, rows.Err()
}

// MarkChunksCommitted flips committed=TRUE for the given chunks, called ONLY
// after the reconcile has confirmed each object is actually present on the
// platform. Idempotent; a no-op on an empty list.
func (db *DB) MarkChunksCommitted(ctx context.Context, chunkIDs []string) error {
	if len(chunkIDs) == 0 {
		return nil
	}
	_, err := db.pool.Exec(ctx,
		`UPDATE chunks SET committed = TRUE WHERE chunk_id = ANY($1)`, chunkIDs)
	if err != nil {
		return fmt.Errorf("mark chunks committed: %w", err)
	}
	return nil
}

// IncrementChunkSyncAttempts bumps the retry counter for a chunk after a failed
// sync or commit attempt and schedules the next attempt retryIn from now, so the
// worker backs off instead of re-selecting the chunk immediately. Once it reaches
// the cap the chunk is no longer returned by GetPendingChunks.
func (db *DB) IncrementChunkSyncAttempts(ctx context.Context, chunkID string, retryIn time.Duration) error {
	_, err := db.pool.Exec(ctx,
		`UPDATE chunks SET sync_attempts = sync_attempts + 1,
		        next_attempt_at = NOW() + make_interval(secs => $2)
		 WHERE chunk_id = $1`, chunkID, retryIn.Seconds())
	if err != nil {
		return fmt.Errorf("increment chunk sync attempts: %w", err)
	}
	return nil
}

// DeferChunkStagedElsewhere postpones a pending chunk whose staged bytes are not
// on this host (another instance took the upload), without spending a retry,
// while its file is younger than lostAfter. Returns false once the file is
// older: by then no host still holds the bytes, and the caller counts the
// attempt as failed.
func (db *DB) DeferChunkStagedElsewhere(ctx context.Context, chunkID string, retryIn, lostAfter time.Duration) (bool, error) {
	tag, err := db.pool.Exec(ctx,
		`UPDATE chunks c SET next_attempt_at = NOW() + make_interval(secs => $2)
		 FROM files f
		 WHERE c.chunk_id = $1 AND f.id = c.file_id
		   AND f.created_at > NOW() - make_interval(secs => $3)`,
		chunkID, retryIn.Seconds(), lostAfter.Seconds(),
	)
	if err != nil {
		return false, fmt.Errorf("defer chunk staged elsewhere: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// CountStuckChunks returns the number of chunks that have hit the retry cap
// without syncing: used for surfacing data-loss risk in logs/metrics.
func (db *DB) CountStuckChunks(ctx context.Context, maxAttempts int) (int, error) {
	var n int
	err := db.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM chunks WHERE remote_path = '' AND sync_attempts >= $1`, maxAttempts,
	).Scan(&n)
	return n, err
}

// GetChunkByID returns a single chunk by its ID (regardless of sync status).
func (db *DB) GetChunkByID(ctx context.Context, chunkID string) (*types.ChunkRef, error) {
	c := &types.ChunkRef{}
	err := db.pool.QueryRow(ctx,
		`SELECT chunk_id, file_id, user_id, idx, size, sha256, platform, account, repo, remote_path, compressed, committed
		 FROM chunks WHERE chunk_id = $1`, chunkID,
	).Scan(&c.ChunkID, &c.FileID, &c.UserID, &c.Index, &c.Size, &c.SHA256, &c.Platform, &c.Account, &c.Repo, &c.RemotePath, &c.Compressed, &c.Committed)
	if err != nil {
		return nil, fmt.Errorf("get chunk by id: %w", err)
	}
	return c, nil
}

// FilterExistingChunkIDs returns the subset of the candidate chunk IDs that
// still have a chunks row. Used by the boot-time staging sweeper to tell live
// staged files apart from orphans left behind by cancel/purge/expiry paths
// that deleted the DB rows without touching the staging dir.
func (db *DB) FilterExistingChunkIDs(ctx context.Context, chunkIDs []string) (map[string]bool, error) {
	existing := make(map[string]bool, len(chunkIDs))
	if len(chunkIDs) == 0 {
		return existing, nil
	}
	rows, err := db.pool.Query(ctx,
		`SELECT chunk_id FROM chunks WHERE chunk_id = ANY($1::uuid[])`, chunkIDs,
	)
	if err != nil {
		return nil, fmt.Errorf("filter existing chunk ids: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan chunk id: %w", err)
		}
		existing[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate chunk ids: %w", err)
	}
	return existing, nil
}

// CleanExpiredSessions deletes expired upload sessions and their associated incomplete data.
func (db *DB) CleanExpiredSessions(ctx context.Context) (int, error) {
	tag, err := db.pool.Exec(ctx,
		`DELETE FROM upload_sessions WHERE status = 'active' AND expires_at < NOW()`,
	)
	if err != nil {
		return 0, fmt.Errorf("clean expired sessions: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// aesGCMEnvelope is the fixed overhead each stored chunk adds to its payload:
// the 12-byte IV plus the 16-byte tag (docs/CRYPTO_FORMAT.md).
const aesGCMEnvelope = 28

// UpdateFileSizesFromChunks sets a file's encrypted and compressed sizes from the
// chunk rows the server stored, ignoring whatever the client reported. A stored
// chunk is its payload (zstd output when compressed, else the plaintext) plus the
// envelope, so compressed_size is the stored total minus the envelope per chunk.
func (db *DB) UpdateFileSizesFromChunks(ctx context.Context, fileID string) (int64, error) {
	var encrypted int64
	err := db.pool.QueryRow(ctx,
		`WITH s AS (SELECT COALESCE(SUM(size), 0) AS total, COUNT(*) AS n FROM chunks WHERE file_id = $1)
		 UPDATE files SET encrypted_size = s.total, compressed_size = GREATEST(s.total - $2 * s.n, 0)
		 FROM s WHERE files.id = $1
		 RETURNING files.encrypted_size`,
		fileID, int64(aesGCMEnvelope),
	).Scan(&encrypted)
	if err != nil {
		return 0, fmt.Errorf("update file sizes from chunks: %w", err)
	}
	return encrypted, nil
}

// ── Share queries ──

// GetFileByIDUnsafe returns file metadata without user scoping (for share and
// space access). Trashed files are excluded: once the owner deletes a file, no
// link or space member can read it, and restoring it brings access back.
func (db *DB) GetFileByIDUnsafe(ctx context.Context, fileID string) (*types.FileMetadata, error) {
	f := &types.FileMetadata{}
	err := db.pool.QueryRow(ctx,
		`SELECT id, user_id, original_name, encrypted_name, original_size, compressed_size, encrypted_size, chunk_count, sha256, sha256_scheme, salt, iv, wrapped_cek, status, created_at
		 FROM files WHERE id = $1 AND deleted_at IS NULL`, fileID,
	).Scan(&f.ID, &f.UserID, &f.OriginalName, &f.EncryptedName, &f.OriginalSize, &f.CompressedSize,
		&f.EncryptedSize, &f.ChunkCount, &f.SHA256, &f.SHA256Scheme, &f.Salt, &f.IV, &f.WrappedCEK, &f.Status, &f.CreatedAt)
	if err != nil {
		return nil, fmt.Errorf("get file by id (unsafe): %w", err)
	}
	return f, nil
}

// CreateShare inserts a new share link.
func (db *DB) CreateShare(ctx context.Context, s *types.ShareLink) error {
	_, err := db.pool.Exec(ctx,
		`INSERT INTO shares (id, file_id, user_id, token, password_hash, wrapped_cek, enc_name, expires_at, max_downloads)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		s.ID, s.FileID, s.UserID, s.Token, s.PasswordHash, s.WrappedCEK, s.EncName, s.ExpiresAt, s.MaxDownloads,
	)
	if err != nil {
		return fmt.Errorf("create share: %w", err)
	}
	return nil
}

// GetShareByToken retrieves a share by its public token.
func (db *DB) GetShareByToken(ctx context.Context, token string) (*types.ShareLink, error) {
	s := &types.ShareLink{}
	err := db.pool.QueryRow(ctx,
		`SELECT id, file_id, user_id, token, password_hash, wrapped_cek, enc_name, expires_at, `+shareCapSQL+`, download_count, revoked, created_at
		 FROM shares WHERE token = $1`, token,
	).Scan(&s.ID, &s.FileID, &s.UserID, &s.Token, &s.PasswordHash, &s.WrappedCEK, &s.EncName, &s.ExpiresAt, &s.MaxDownloads, &s.DownloadCount, &s.Revoked, &s.CreatedAt)
	if err != nil {
		return nil, fmt.Errorf("get share by token: %w", err)
	}
	s.HasPassword = s.PasswordHash != ""
	return s, nil
}

// ListSharesByUser returns all shares for a user, optionally filtered by file.
func (db *DB) ListSharesByUser(ctx context.Context, userID, fileID string) ([]types.ShareLink, error) {
	query := `SELECT id, file_id, user_id, token, password_hash, expires_at, ` + shareCapSQL + `, download_count, revoked, created_at
	          FROM shares WHERE user_id = $1`
	args := []interface{}{userID}

	if fileID != "" {
		query += ` AND file_id = $2`
		args = append(args, fileID)
	}
	query += ` ORDER BY created_at DESC`

	rows, err := db.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list shares: %w", err)
	}
	defer rows.Close()

	var shares []types.ShareLink
	for rows.Next() {
		var s types.ShareLink
		if err := rows.Scan(&s.ID, &s.FileID, &s.UserID, &s.Token, &s.PasswordHash, &s.ExpiresAt, &s.MaxDownloads, &s.DownloadCount, &s.Revoked, &s.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan share: %w", err)
		}
		s.HasPassword = s.PasswordHash != ""
		shares = append(shares, s)
	}
	return shares, nil
}

// RevokeShare marks a share as revoked.
func (db *DB) RevokeShare(ctx context.Context, userID, shareID string) error {
	tag, err := db.pool.Exec(ctx,
		`UPDATE shares SET revoked = TRUE WHERE id = $1 AND user_id = $2`, shareID, userID,
	)
	if err != nil {
		return fmt.Errorf("revoke share: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("share not found")
	}
	return nil
}

// CompleteShareDownload records one finished download for a public file link,
// keyed by the ticket nonce so retries count once. It reports whether the
// download was counted; the increment is skipped once the cap is already met.
func (db *DB) CompleteShareDownload(ctx context.Context, shareID, nonce string) (DownloadCompletion, error) {
	return db.completeDownload(ctx, "shares", shareCapSQL, shareID, nonce)
}
