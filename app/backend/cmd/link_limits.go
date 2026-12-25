package cmd

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/zcrypt/zcrypt/types"
)

// A link allows 20 downloads by default, so its own page has no reason to ask
// for it more often than this, however many addresses the requests come from.
const (
	linkFloodLimit  = 60
	linkFloodWindow = 10 * time.Minute
)

// linkLimiters are the per-link limiters: one owner notice per window, and the
// flood cap across all visitors.
type linkLimiters struct {
	notice *rateLimiter
	flood  *rateLimiter
}

func newLinkLimiters() linkLimiters {
	return linkLimiters{
		notice: newRateLimiter(1, 10*time.Minute),
		flood:  newRateLimiter(linkFloodLimit, linkFloodWindow),
	}
}

// LinkFloodMiddleware caps how often one public link (for a folder link, one of
// its files) can be opened across all visitors, before any database read.
func (s *Server) LinkFloodMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return s.ShareRateLimitMiddleware(func(w http.ResponseWriter, r *http.Request) {
		key := r.PathValue("token") + "/" + r.PathValue("fid") + "/" + strconv.FormatBool(strings.HasSuffix(r.URL.Path, "/meta"))
		if !s.devMode && !s.linkLimits.flood.allow(key) {
			w.Header().Set("Retry-After", strconv.Itoa(int(linkFloodWindow.Seconds())))
			writeError(w, http.StatusTooManyRequests, "this link is getting too many requests, try again later")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// linkDownloadCap resolves a new link's download cap: what the owner asked for,
// never above the plan's cap for a link carrying files files.
func (s *Server) linkDownloadCap(ctx context.Context, userID string, requested, files int) int {
	limit := types.DefaultMaxLinkDownloads
	if user, err := s.db.GetUserByID(ctx, userID); err == nil {
		for _, p := range s.loadPlanConfigs(ctx).Plans {
			if p.ID == user.Plan && p.MaxLinkDownloads > 0 {
				limit = p.MaxLinkDownloads
			}
		}
	}
	limit *= files
	if requested > 0 && requested < limit {
		return requested
	}
	return limit
}
