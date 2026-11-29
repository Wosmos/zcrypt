package index

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/zcrypt/zcrypt/types"
)

// InsertBugReport stores a new bug report. userID and screenshot may be nil.
func (db *DB) InsertBugReport(ctx context.Context, r *types.BugReport, screenshot []byte) error {
	var shot any
	if len(screenshot) > 0 {
		shot = screenshot
	}
	_, err := db.pool.Exec(ctx,
		`INSERT INTO bug_reports (id, user_id, description, screenshot, app_version, platform, route, user_agent, kind, contact_email)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
		r.ID, r.UserID, r.Description, shot, r.AppVersion, r.Platform, r.Route, r.UserAgent, r.Kind, r.ContactEmail,
	)
	if err != nil {
		return fmt.Errorf("insert bug report: %w", err)
	}
	return nil
}

// ListBugReports returns paginated bug reports, newest first. An empty status
// returns every status.
func (db *DB) ListBugReports(ctx context.Context, status string, page ListPage) ([]types.BugReport, int, error) {
	w := &whereBuilder{}
	if status != "" {
		w.add("b.status = " + w.arg(status))
	}
	if page.Search != "" {
		p := w.arg(likePattern(page.Search))
		w.add("(b.description ILIKE " + p + " OR u.email ILIKE " + p + " OR u.username ILIKE " + p + " OR b.contact_email ILIKE " + p + ")")
	}
	from := ` FROM bug_reports b LEFT JOIN users u ON b.user_id = u.id` + w.sql()
	var total int
	if err := db.pool.QueryRow(ctx, `SELECT COUNT(*)`+from, w.args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count bug reports: %w", err)
	}

	rows, err := db.pool.Query(ctx,
		`SELECT b.id, b.user_id, COALESCE(u.email, ''), COALESCE(u.username, ''),
		        b.description, b.screenshot IS NOT NULL, b.app_version, b.platform,
		        b.route, b.user_agent, b.status, b.kind, b.contact_email, b.admin_reply, b.replied_at, b.created_at`+from+
			orderSQL("b.created_at", page.Desc, "b.id")+` LIMIT `+w.arg(page.Limit)+` OFFSET `+w.arg(page.Offset),
		w.args...,
	)
	if err != nil {
		return nil, 0, fmt.Errorf("list bug reports: %w", err)
	}
	defer rows.Close()

	items := []types.BugReport{}
	for rows.Next() {
		var b types.BugReport
		if err := rows.Scan(&b.ID, &b.UserID, &b.Email, &b.Username, &b.Description,
			&b.HasScreenshot, &b.AppVersion, &b.Platform, &b.Route, &b.UserAgent,
			&b.Status, &b.Kind, &b.ContactEmail, &b.AdminReply, &b.RepliedAt, &b.CreatedAt); err != nil {
			return nil, 0, fmt.Errorf("scan bug report: %w", err)
		}
		items = append(items, b)
	}
	return items, total, rows.Err()
}

// UpdateBugReportStatus sets a report's status. It returns false when the id
// matches no report.
func (db *DB) UpdateBugReportStatus(ctx context.Context, id, status string) (bool, error) {
	tag, err := db.pool.Exec(ctx, `UPDATE bug_reports SET status = $2 WHERE id = $1`, id, status)
	if err != nil {
		return false, fmt.Errorf("update bug report: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// GetBugReportScreenshot returns the stored screenshot bytes, or nil when the
// report has none. found is false when the id matches no report.
func (db *DB) GetBugReportScreenshot(ctx context.Context, id string) (data []byte, found bool, err error) {
	err = db.pool.QueryRow(ctx, `SELECT screenshot FROM bug_reports WHERE id = $1`, id).Scan(&data)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("get bug report screenshot: %w", err)
	}
	return data, true, nil
}

// BugReplyTarget is who a reply goes to: an account, a contact email, or neither.
type BugReplyTarget struct {
	UserID       *string
	UserEmail    string
	ContactEmail string
}

// SetBugReportReply stores the admin's reply and clears the reporter's seen
// mark. found is false when the id matches no report.
func (db *DB) SetBugReportReply(ctx context.Context, id, reply string) (target BugReplyTarget, found bool, err error) {
	err = db.pool.QueryRow(ctx,
		`UPDATE bug_reports b SET admin_reply = $2, replied_at = NOW(), reply_seen_at = NULL
		 WHERE b.id = $1
		 RETURNING b.user_id, COALESCE((SELECT email FROM users WHERE id = b.user_id), ''), b.contact_email`,
		id, reply,
	).Scan(&target.UserID, &target.UserEmail, &target.ContactEmail)
	if errors.Is(err, pgx.ErrNoRows) {
		return target, false, nil
	}
	if err != nil {
		return target, false, fmt.Errorf("set bug report reply: %w", err)
	}
	return target, true, nil
}

const bugRepliesLimit = 20

// ListBugReplies returns the user's answered reports, newest reply first.
func (db *DB) ListBugReplies(ctx context.Context, userID string) ([]types.BugReply, error) {
	rows, err := db.pool.Query(ctx,
		`SELECT id, kind, description, admin_reply, status, reply_seen_at IS NOT NULL, created_at, replied_at
		 FROM bug_reports
		 WHERE user_id = $1 AND replied_at IS NOT NULL
		 ORDER BY replied_at DESC LIMIT $2`,
		userID, bugRepliesLimit,
	)
	if err != nil {
		return nil, fmt.Errorf("list bug replies: %w", err)
	}
	defer rows.Close()
	items := []types.BugReply{}
	for rows.Next() {
		var b types.BugReply
		if err := rows.Scan(&b.ID, &b.Kind, &b.Description, &b.Reply, &b.Status, &b.Seen, &b.CreatedAt, &b.RepliedAt); err != nil {
			return nil, fmt.Errorf("scan bug reply: %w", err)
		}
		items = append(items, b)
	}
	return items, rows.Err()
}

// MarkBugRepliesSeen marks every unseen reply to the user's reports as seen.
func (db *DB) MarkBugRepliesSeen(ctx context.Context, userID string) error {
	_, err := db.pool.Exec(ctx,
		`UPDATE bug_reports SET reply_seen_at = NOW()
		 WHERE user_id = $1 AND replied_at IS NOT NULL AND reply_seen_at IS NULL`, userID)
	if err != nil {
		return fmt.Errorf("mark bug replies seen: %w", err)
	}
	return nil
}

// AdminUserIDs returns the ids of every admin account.
func (db *DB) AdminUserIDs(ctx context.Context) ([]string, error) {
	rows, err := db.pool.Query(ctx, `SELECT id FROM users WHERE role = 'admin'`)
	if err != nil {
		return nil, fmt.Errorf("list admins: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan admin id: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// GetBugReportText returns a report's description. found is false when the id
// matches no report.
func (db *DB) GetBugReportText(ctx context.Context, id string) (text string, found bool, err error) {
	err = db.pool.QueryRow(ctx, `SELECT description FROM bug_reports WHERE id = $1`, id).Scan(&text)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("get bug report: %w", err)
	}
	return text, true, nil
}
