//go:build integration

package integration_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type bugReplyRow struct {
	ID          string `json:"id"`
	Description string `json:"description"`
	Reply       string `json:"reply"`
	Seen        bool   `json:"seen"`
}

func (ts *testServer) bugReplies(token string) []bugReplyRow {
	ts.t.Helper()
	var out struct {
		Replies []bugReplyRow `json:"replies"`
	}
	resp := ts.GET("/api/feedback/replies", token)
	require.Equal(ts.t, http.StatusOK, resp.StatusCode)
	decodeJSON(ts.t, resp, &out)
	return out.Replies
}

func TestBugReportAlertsAndReplies(t *testing.T) {
	rig := newEventRig(t)
	ts := rig.ts
	ctx := context.Background()
	_, err := ts.db.Pool().Exec(ctx, `DELETE FROM bug_reports`)
	require.NoError(t, err)

	const adminEmail = "reply-admin@example.com"
	_, adminID := rig.user(adminEmail)
	ts.makeAdmin(ctx, adminEmail)
	adminToken := ts.loginToken(adminEmail, "SecurePass@123!")
	reporter, reporterID := rig.user("reply-reporter@example.com")
	other, otherID := rig.user("reply-other@example.com")

	var reportID string
	t.Run("a new report reaches admins on the live stream, and nobody else", func(t *testing.T) {
		resp := ts.POST("/api/feedback/bug", map[string]string{"description": "Upload stops at 40%", "kind": "bug"}, reporter)
		var out struct {
			ID string `json:"id"`
		}
		require.Equal(t, http.StatusCreated, resp.StatusCode)
		decodeJSON(t, resp, &out)
		reportID = out.ID

		e := rig.tap(adminID).wait(t, "bugReported")
		assert.Equal(t, "bug", dataOf(e)["kind"])
		assert.Equal(t, "/admin/reports", e.Payload["url"])
		settle()
		rig.tap(reporterID).never(t, "bugReported")
		rig.tap(otherID).never(t, "bugReported")
	})

	t.Run("nothing to read before a reply", func(t *testing.T) {
		assert.Empty(t, ts.bugReplies(reporter))
	})

	t.Run("only an admin can reply, and the reply must have text", func(t *testing.T) {
		path := "/api/admin/bug-reports/" + reportID + "/reply"
		requireStatus(t, ts.POST(path, map[string]string{"reply": "hi"}, reporter), http.StatusForbidden)
		requireStatus(t, ts.POST(path, map[string]string{"reply": "hi"}, ""), http.StatusUnauthorized)
		requireStatus(t, ts.POST(path, map[string]string{"reply": "   "}, adminToken), http.StatusBadRequest)
		requireStatus(t, ts.POST("/api/admin/bug-reports/00000000-0000-0000-0000-000000000000/reply",
			map[string]string{"reply": "hi"}, adminToken), http.StatusNotFound)
		assert.Empty(t, ts.bugReplies(reporter))
	})

	t.Run("the reply reaches the reporter, unread, and no one else", func(t *testing.T) {
		resp := ts.POST("/api/admin/bug-reports/"+reportID+"/reply", map[string]string{"reply": "  Fixed in the next update.  "}, adminToken)
		var out struct {
			InApp bool `json:"in_app"`
		}
		require.Equal(t, http.StatusOK, resp.StatusCode)
		decodeJSON(t, resp, &out)
		assert.True(t, out.InApp)

		e := rig.tap(reporterID).wait(t, "bugReply")
		assert.Equal(t, reportID, dataOf(e)["id"])
		settle()
		rig.tap(otherID).never(t, "bugReply")

		got := ts.bugReplies(reporter)
		require.Len(t, got, 1)
		assert.Equal(t, reportID, got[0].ID)
		assert.Equal(t, "Upload stops at 40%", got[0].Description)
		assert.Equal(t, "Fixed in the next update.", got[0].Reply)
		assert.False(t, got[0].Seen)
		assert.Empty(t, ts.bugReplies(other))
	})

	t.Run("the admin list carries the reply", func(t *testing.T) {
		var list struct {
			Reports []struct {
				ID         string  `json:"id"`
				AdminReply string  `json:"admin_reply"`
				RepliedAt  *string `json:"replied_at"`
			} `json:"reports"`
		}
		ts.adminGet("/api/admin/bug-reports", adminToken, http.StatusOK, &list)
		require.Len(t, list.Reports, 1)
		assert.Equal(t, "Fixed in the next update.", list.Reports[0].AdminReply)
		assert.NotNil(t, list.Reports[0].RepliedAt)
	})

	t.Run("marking seen is per user, and a new reply is unread again", func(t *testing.T) {
		requireStatus(t, ts.POST("/api/feedback/replies/seen", nil, other), http.StatusOK)
		assert.False(t, ts.bugReplies(reporter)[0].Seen)

		requireStatus(t, ts.POST("/api/feedback/replies/seen", nil, reporter), http.StatusOK)
		assert.True(t, ts.bugReplies(reporter)[0].Seen)

		requireStatus(t, ts.POST("/api/admin/bug-reports/"+reportID+"/reply", map[string]string{"reply": "It is live now."}, adminToken), http.StatusOK)
		got := ts.bugReplies(reporter)
		require.Len(t, got, 1)
		assert.Equal(t, "It is live now.", got[0].Reply)
		assert.False(t, got[0].Seen)
	})

	t.Run("an anonymous report can be answered but has no in-app reader", func(t *testing.T) {
		resp := ts.POST("/api/feedback/bug", map[string]interface{}{
			"description": "The pricing page is unclear", "kind": "idea", "contact_email": "guest@example.com", "elapsed_ms": 5000,
		}, "")
		var created struct {
			ID string `json:"id"`
		}
		require.Equal(t, http.StatusCreated, resp.StatusCode)
		decodeJSON(t, resp, &created)

		resp = ts.POST("/api/admin/bug-reports/"+created.ID+"/reply", map[string]string{"reply": "Thanks, noted."}, adminToken)
		var out struct {
			InApp bool `json:"in_app"`
		}
		require.Equal(t, http.StatusOK, resp.StatusCode)
		decodeJSON(t, resp, &out)
		assert.False(t, out.InApp)
		assert.Equal(t, 1, ts.countScalar(`SELECT count(*) FROM bug_reports WHERE id=$1 AND admin_reply='Thanks, noted.' AND replied_at IS NOT NULL`, created.ID))
	})
}
