package index

import (
	"context"
	"fmt"
	"strconv"

	"github.com/zcrypt/zcrypt/types"
)

const shareTicketRetention = "2 days"

// A stored max_downloads of 0 predates the mandatory cap and reads as the
// default, so no link is unlimited.
var (
	shareCapSQL       = `COALESCE(NULLIF(shares.max_downloads, 0), ` + strconv.Itoa(types.DefaultMaxLinkDownloads) + `)`
	folderShareCapSQL = `COALESCE(NULLIF(folder_shares.max_downloads, 0), ` + strconv.Itoa(types.DefaultMaxLinkDownloads) + ` * GREATEST(1,
		(SELECT COUNT(*) FROM folder_share_files n WHERE n.folder_share_id = folder_shares.id)))`
)

// DownloadCompletion is the outcome of completing a ticketed link download.
type DownloadCompletion int

const (
	// DownloadCounted means this call counted the download.
	DownloadCounted DownloadCompletion = iota
	// DownloadAlreadyCounted means the nonce was completed earlier.
	DownloadAlreadyCounted
	// DownloadCapReached means the link's download cap blocked the count.
	DownloadCapReached
)

func (db *DB) completeDownload(ctx context.Context, table, capSQL, shareID, nonce string) (DownloadCompletion, error) {
	tx, err := db.pool.Begin(ctx)
	if err != nil {
		return DownloadCapReached, fmt.Errorf("begin complete download: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	_, _ = tx.Exec(ctx, `DELETE FROM share_download_tickets WHERE created_at < NOW() - INTERVAL '`+shareTicketRetention+`'`)

	tag, err := tx.Exec(ctx,
		`INSERT INTO share_download_tickets (nonce) VALUES ($1) ON CONFLICT DO NOTHING`, nonce)
	if err != nil {
		return DownloadCapReached, fmt.Errorf("record download ticket: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return DownloadAlreadyCounted, nil
	}

	tag, err = tx.Exec(ctx,
		`UPDATE `+table+` SET download_count = download_count + 1
		 WHERE id = $1 AND download_count < `+capSQL, shareID)
	if err != nil {
		return DownloadCapReached, fmt.Errorf("increment downloads: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return DownloadCapReached, fmt.Errorf("commit complete download: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return DownloadCapReached, nil
	}
	return DownloadCounted, nil
}

// ShareDownloadTicketUsed reports whether a ticket nonce was already redeemed.
func (db *DB) ShareDownloadTicketUsed(ctx context.Context, nonce string) (bool, error) {
	var used bool
	err := db.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM share_download_tickets WHERE nonce = $1)`, nonce).Scan(&used)
	if err != nil {
		return false, fmt.Errorf("check download ticket: %w", err)
	}
	return used, nil
}

// RecordShareTicketChunk notes that a chunk was served under a ticket and
// returns how many distinct chunks that ticket has now been served.
func (db *DB) RecordShareTicketChunk(ctx context.Context, nonce string, idx int) (int, error) {
	_, _ = db.pool.Exec(ctx, `DELETE FROM share_ticket_chunks WHERE created_at < NOW() - INTERVAL '`+shareTicketRetention+`'`)
	if _, err := db.pool.Exec(ctx,
		`INSERT INTO share_ticket_chunks (nonce, idx) VALUES ($1, $2) ON CONFLICT DO NOTHING`, nonce, idx); err != nil {
		return 0, fmt.Errorf("record ticket chunk: %w", err)
	}
	var n int
	if err := db.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM share_ticket_chunks WHERE nonce = $1`, nonce).Scan(&n); err != nil {
		return 0, fmt.Errorf("count ticket chunks: %w", err)
	}
	return n, nil
}
