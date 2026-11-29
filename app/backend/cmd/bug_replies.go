package cmd

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/zcrypt/zcrypt/auth"
)

const (
	bugReplyMax       = 5000
	bugNotifyTimeout  = 5 * time.Second
	eventBugReported  = "bugReported"
	eventBugReply     = "bugReply"
	bugReportsURL     = "/admin/reports"
	bugReplyDashboard = "/dashboard"
)

// notifyAdminsOfReport tells every signed-in admin a new report arrived.
func (s *Server) notifyAdminsOfReport(kind string) {
	s.goBackground(func() {
		ctx, cancel := context.WithTimeout(context.Background(), bugNotifyTimeout)
		defer cancel()
		ids, err := s.db.AdminUserIDs(ctx)
		if err != nil {
			log.Printf("bug report: list admins: %v", err)
			return
		}
		for _, id := range ids {
			s.signalUser(id, userEvent{Type: eventBugReported, Data: map[string]string{"kind": kind}, URL: bugReportsURL})
		}
	})
}

// HandleAdminReplyBugReport stores the admin's reply and tells the reporter:
// in the app for an account, and by email when one is on file.
// POST /api/admin/bug-reports/{id}/reply
func (s *Server) HandleAdminReplyBugReport(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := uuid.Parse(id); err != nil {
		http.Error(w, `{"error":"invalid id"}`, http.StatusBadRequest)
		return
	}
	var req struct {
		Reply string `json:"reply"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"invalid request"}`, http.StatusBadRequest)
		return
	}
	reply, ok := boundedField(req.Reply, bugReplyMax)
	if !ok || reply == "" {
		http.Error(w, `{"error":"reply is required (max 5000 characters)"}`, http.StatusBadRequest)
		return
	}

	report, found, err := s.db.GetBugReportText(r.Context(), id)
	if err != nil {
		internalError(w, "get bug report", err)
		return
	}
	if !found {
		http.Error(w, `{"error":"report not found"}`, http.StatusNotFound)
		return
	}
	target, found, err := s.db.SetBugReportReply(r.Context(), id, reply)
	if err != nil {
		internalError(w, "reply to bug report", err)
		return
	}
	if !found {
		http.Error(w, `{"error":"report not found"}`, http.StatusNotFound)
		return
	}

	if target.UserID != nil {
		s.signalUser(*target.UserID, userEvent{Type: eventBugReply, Data: map[string]string{"id": id}, URL: bugReplyDashboard})
	}
	to := target.UserEmail
	if to == "" {
		to = target.ContactEmail
	}
	emailed := to != "" && s.emailConfigured() != nil
	if emailed {
		s.dispatchNotifications([]auth.OutgoingEmail{auth.BugReplyEmail(to, report, reply, s.baseURL(r))})
	}

	adminID := GetUserID(r)
	s.audit(r, &adminID, "admin_bug_report_reply", map[string]interface{}{"id": id, "emailed": emailed})
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"id":      id,
		"in_app":  target.UserID != nil,
		"emailed": emailed,
	})
}

// HandleListBugReplies returns the caller's answered reports.
// GET /api/feedback/replies
func (s *Server) HandleListBugReplies(w http.ResponseWriter, r *http.Request) {
	replies, err := s.db.ListBugReplies(r.Context(), GetUserID(r))
	if err != nil {
		internalError(w, "list bug replies", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"replies": replies})
}

// HandleSeenBugReplies marks the caller's replies as read.
// POST /api/feedback/replies/seen
func (s *Server) HandleSeenBugReplies(w http.ResponseWriter, r *http.Request) {
	if err := s.db.MarkBugRepliesSeen(r.Context(), GetUserID(r)); err != nil {
		internalError(w, "mark bug replies seen", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"success": true})
}
