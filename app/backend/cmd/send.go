package cmd

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/zcrypt/zcrypt/adapters"
	"github.com/zcrypt/zcrypt/auth"
	"github.com/zcrypt/zcrypt/config"
	"github.com/zcrypt/zcrypt/disguise"
	"github.com/zcrypt/zcrypt/index"
	"github.com/zcrypt/zcrypt/types"
)

// maxSendFileSize is the maximum file size for anonymous sends (50 MB).
const maxSendFileSize = 50 * 1024 * 1024

// Rolling 24h byte allowances for Send. An anonymous sender is keyed by its
// coarsened IP; a signed-in sender by user id and is exempt from the IP cap.
const (
	defaultSendAnonDailyBytes = int64(500) * 1024 * 1024
	defaultSendUserDailyBytes = int64(5) * 1024 * 1024 * 1024
)

// sendAnonDailyBytes is the anonymous sender allowance, ZCRYPT_SEND_ANON_DAILY_BYTES
// when set to a positive integer.
func sendAnonDailyBytes() int64 {
	return config.EnvPositiveInt64("ZCRYPT_SEND_ANON_DAILY_BYTES", defaultSendAnonDailyBytes)
}

// sendUserDailyBytes is the signed-in sender allowance, ZCRYPT_SEND_USER_DAILY_BYTES
// when set to a positive integer.
func sendUserDailyBytes() int64 {
	return config.EnvPositiveInt64("ZCRYPT_SEND_USER_DAILY_BYTES", defaultSendUserDailyBytes)
}

// minSendChunkSize bounds how many chunks a send may declare. The real limit on
// stored bytes is the running size cap; this only rejects absurd chunk counts.
const minSendChunkSize = 1 * 1024 * 1024

// maxSendEncryptedSize bounds the stored (encrypted, possibly compressed) bytes
// for an anonymous send. Plaintext is capped at maxSendFileSize; GCM adds 28B per
// chunk, so allow modest headroom over the plaintext cap.
const maxSendEncryptedSize = maxSendFileSize + 4*1024*1024 // 50 MB + 4 MB overhead margin

// HandleSendInit creates a new anonymous send transfer.
// POST /api/send/init
func (s *Server) HandleSendInit(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	var req types.SendInitRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
		return
	}

	if req.Filename == "" || req.OriginalSize <= 0 || req.SHA256 == "" || req.Salt == "" || req.ChunkCount <= 0 {
		http.Error(w, `{"error":"filename, original_size, sha256, salt, and chunk_count are required"}`, http.StatusBadRequest)
		return
	}

	// Validate filename. A sealed name (enc1: + base64) is opaque ciphertext that
	// is only stored and echoed back, and base64 legitimately contains "/".
	if strings.HasPrefix(req.Filename, "enc1:") {
		if len(req.Filename) > 1024 {
			http.Error(w, `{"error":"invalid filename"}`, http.StatusBadRequest)
			return
		}
	} else if strings.Contains(req.Filename, "..") || strings.Contains(req.Filename, "/") ||
		strings.Contains(req.Filename, "\\") || len(req.Filename) > 255 {
		http.Error(w, `{"error":"invalid filename"}`, http.StatusBadRequest)
		return
	}

	// Enforce size limit for anonymous sends
	if req.OriginalSize > maxSendFileSize {
		http.Error(w, `{"error":"file too large, maximum 50 MB for anonymous sends"}`, http.StatusBadRequest)
		return
	}

	// Bound chunk count so a client can't declare a tiny original_size but a huge
	// chunk_count to smuggle unbounded data past the size check above.
	maxChunks := (maxSendEncryptedSize + minSendChunkSize - 1) / minSendChunkSize
	if req.ChunkCount > maxChunks {
		http.Error(w, `{"error":"too many chunks for maximum send size"}`, http.StatusBadRequest)
		return
	}

	// Decode salt
	salt, err := base64.StdEncoding.DecodeString(req.Salt)
	if err != nil || len(salt) != 32 {
		http.Error(w, `{"error":"salt must be 32 bytes base64-encoded"}`, http.StatusBadRequest)
		return
	}

	// Select global adapter for anonymous upload
	adapterKey, _, err := s.selectGlobalAdapter(ctx)
	if err != nil {
		log.Printf("send: no global adapter: %v", err)
		http.Error(w, `{"error":"send storage not available"}`, http.StatusServiceUnavailable)
		return
	}

	parts := strings.SplitN(adapterKey, ":", 2)
	platform := parts[0]
	account := ""
	if len(parts) > 1 {
		account = parts[1]
	}

	// Generate token
	token, err := auth.GenerateRandomToken()
	if err != nil {
		log.Printf("send: generate token: %v", err)
		http.Error(w, `{"error":"internal error"}`, http.StatusInternalServerError)
		return
	}

	// Determine expiry
	expiresHours := 24
	if req.ExpiresHours > 0 && req.ExpiresHours <= 24 {
		expiresHours = req.ExpiresHours
	}

	transferID := uuid.New().String()
	transfer := &types.SendTransfer{
		ID:            transferID,
		Token:         token,
		OriginalName:  req.Filename,
		OriginalSize:  req.OriginalSize,
		ChunkCount:    req.ChunkCount,
		SHA256:        req.SHA256,
		Salt:          salt,
		Status:        types.StatusUploading,
		BurnAfterRead: req.BurnAfterRead,
		ExpiresAt:     time.Now().Add(time.Duration(expiresHours) * time.Hour),
		SenderIP:      anonIP(s.clientIP(r)),
	}

	dailyLimit := sendAnonDailyBytes()
	var relay *index.RelayLimits
	if claims := GetUserClaims(r); claims != nil && !claims.Decoy {
		transfer.UserID = claims.Sub
		dailyLimit = sendUserDailyBytes()
		if !IsAdmin(r) {
			l := relayLimits()
			relay = &l
		}
	}

	if err := s.db.CreateSendTransferCapped(ctx, transfer, dailyLimit, relay); err != nil {
		var exceeded *index.ErrRelayWindowExceeded
		if errors.As(err, &exceeded) {
			writeRelayRefusal(w, exceeded, false)
			return
		}
		if errors.Is(err, index.ErrSendDailyCap) {
			msg := "daily send limit reached"
			if transfer.UserID == "" {
				msg = "daily send limit reached; log in to send more"
			}
			writeJSON(w, http.StatusTooManyRequests, map[string]interface{}{
				"error":          msg,
				"code":           "send_daily_limit",
				"login_required": transfer.UserID == "",
			})
			return
		}
		log.Printf("send: create transfer: %v", err)
		http.Error(w, `{"error":"failed to create transfer"}`, http.StatusInternalServerError)
		return
	}

	s.audit(r, nil, types.AuditSendInit, map[string]interface{}{
		"transfer_id": transferID,
		"filename":    req.Filename,
		"size":        req.OriginalSize,
		"platform":    platform,
		"account":     account,
	})

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"session_id": transferID,
		"token":      token,
		"platform":   platform,
	})
}

// HandleSendChunkUpload receives an encrypted chunk for an anonymous send.
// PUT /api/send/{sid}/chunk/{idx}
func (s *Server) HandleSendChunkUpload(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	sessionID := r.PathValue("sid")
	chunkIndexStr := r.PathValue("idx")
	chunkIndex, err := strconv.Atoi(chunkIndexStr)
	if err != nil {
		http.Error(w, `{"error":"invalid chunk index"}`, http.StatusBadRequest)
		return
	}

	expectedHash := r.Header.Get("X-Chunk-SHA256")
	if expectedHash == "" {
		http.Error(w, `{"error":"X-Chunk-SHA256 header required"}`, http.StatusBadRequest)
		return
	}

	compressed := r.Header.Get("X-Chunk-Compressed") == "true"

	// Validate transfer
	transfer, err := s.db.GetSendTransferByID(ctx, sessionID)
	if err != nil {
		http.Error(w, `{"error":"send session not found"}`, http.StatusNotFound)
		return
	}
	if transfer.Status != types.StatusUploading {
		http.Error(w, `{"error":"send session is not active"}`, http.StatusBadRequest)
		return
	}
	if chunkIndex < 0 || chunkIndex >= transfer.ChunkCount {
		http.Error(w, `{"error":"chunk index out of range"}`, http.StatusBadRequest)
		return
	}

	// Receive the body to disk; it is loaded only once a slot is held, so at
	// most chunkUploadSem chunks sit in memory however many senders are slow.
	stagingDir, err := config.StagingDir()
	if err != nil {
		log.Printf("send: staging dir failed: %v", err)
		http.Error(w, `{"error":"upload failed"}`, http.StatusInternalServerError)
		return
	}
	received, err := receiveChunk(r.Body, stagingDir, int64(maxChunkSize))
	if errors.Is(err, errChunkRead) {
		http.Error(w, `{"error":"failed to read chunk data"}`, http.StatusBadRequest)
		return
	}
	if err != nil {
		log.Printf("send: receive chunk failed: %v", err)
		http.Error(w, `{"error":"upload failed"}`, http.StatusInternalServerError)
		return
	}
	defer received.discard()

	if received.size < 28 { // minimum: 12B IV + 16B tag
		http.Error(w, `{"error":"chunk too small"}`, http.StatusBadRequest)
		return
	}

	actualHash := received.sha256
	if actualHash != expectedHash {
		http.Error(w, `{"error":"chunk hash mismatch"}`, http.StatusBadRequest)
		return
	}

	select {
	case chunkUploadSem <- struct{}{}:
		defer func() { <-chunkUploadSem }()
	case <-ctx.Done():
		http.Error(w, `{"error":"request cancelled"}`, http.StatusServiceUnavailable)
		return
	}

	// Idempotency: check if chunk already uploaded
	existing, _ := s.db.GetSendChunkByIndex(ctx, transfer.ID, chunkIndex)
	if existing != nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"chunk_index": chunkIndex,
			"stored":      true,
			"duplicate":   true,
		})
		return
	}

	// Enforce the cumulative encrypted-size cap. The 50 MB limit at init only
	// checks the client-supplied original_size; sum the actually-stored chunks and
	// reject once this chunk would push the transfer over the ceiling.
	priorBytes, err := s.db.GetTotalSendChunkSize(ctx, transfer.ID)
	if err != nil {
		http.Error(w, `{"error":"failed to verify size"}`, http.StatusInternalServerError)
		return
	}
	if priorBytes+received.size > min(maxSendEncryptedSize, maxEncryptedTotal(transfer.OriginalSize, transfer.ChunkCount)) {
		http.Error(w, `{"error":"send exceeds maximum size"}`, http.StatusRequestEntityTooLarge)
		return
	}

	// Get global adapter
	adapterKey, adapter, err := s.selectGlobalAdapter(ctx)
	if err != nil {
		log.Printf("send: no global adapter for chunk upload: %v", err)
		http.Error(w, `{"error":"storage not available"}`, http.StatusInternalServerError)
		return
	}

	// Get or create send repo
	repoURL, err := s.getSendRepo(ctx, adapter)
	if err != nil {
		log.Printf("send: get send repo: %v", err)
		http.Error(w, `{"error":"storage not available"}`, http.StatusInternalServerError)
		return
	}

	// Generate disguised remote path
	remotePath, err := disguise.ChunkFilename()
	if err != nil {
		log.Printf("send: generate filename: %v", err)
		http.Error(w, `{"error":"upload failed"}`, http.StatusInternalServerError)
		return
	}

	// Acquire per-repo slot
	releaseRepo, err := acquireRepoSlot(ctx, repoURL)
	if err != nil {
		http.Error(w, `{"error":"request cancelled"}`, http.StatusServiceUnavailable)
		return
	}
	defer releaseRepo()

	data, err := os.ReadFile(received.path)
	if err != nil {
		log.Printf("send: read received chunk: %v", err)
		http.Error(w, `{"error":"upload failed"}`, http.StatusInternalServerError)
		return
	}
	sendChunk := types.Chunk{
		Ref: types.ChunkRef{
			FileID:     transfer.ID,
			Index:      chunkIndex,
			Size:       int64(len(data)),
			SHA256:     actualHash,
			RemotePath: remotePath,
		},
		Data: data,
	}
	chunkRef, err := adapter.Upload(ctx, repoURL, sendChunk)
	if err != nil && isRepoNotFound(err) {
		log.Printf("send: stored send repo %s is gone, creating a new one: %v", repoURL, err)
		if serr := s.db.SetSystemSetting(ctx, "send_repo_"+adapter.PlatformName(), ""); serr != nil {
			log.Printf("send: forget dead send repo: %v", serr)
		} else if freshURL, rerr := s.getSendRepo(ctx, adapter); rerr != nil {
			log.Printf("send: create replacement send repo: %v", rerr)
		} else {
			repoURL = freshURL
			chunkRef, err = adapter.Upload(ctx, repoURL, sendChunk)
		}
	}
	if err != nil {
		log.Printf("send: platform upload failed: %v", err)
		http.Error(w, `{"error":"upload to storage failed"}`, http.StatusInternalServerError)
		return
	}

	// Extract platform info from the adapter key resolved above (reuse it:
	// re-selecting here could pick a different adapter or swallow an error,
	// storing a chunk row with an empty platform/account that can't be downloaded).
	parts := strings.SplitN(adapterKey, ":", 2)
	platform := parts[0]
	adapterAccount := ""
	if len(parts) > 1 {
		adapterAccount = parts[1]
	}

	// Store chunk reference
	storedChunk := &types.SendChunk{
		TransferID: transfer.ID,
		Index:      chunkIndex,
		Size:       int64(len(data)),
		SHA256:     actualHash,
		Platform:   platform,
		Account:    adapterAccount,
		Repo:       repoURL,
		RemotePath: chunkRef.RemotePath,
		Compressed: compressed,
	}

	if err := s.db.InsertSendChunk(ctx, storedChunk); err != nil {
		log.Printf("send: store chunk ref: %v", err)
		http.Error(w, `{"error":"failed to store chunk"}`, http.StatusInternalServerError)
		return
	}
	s.recordRelay(ctx, transfer.UserID, int64(len(data)), 0)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"chunk_index": chunkIndex,
		"stored":      true,
	})
}

// HandleSendComplete finalizes an anonymous send transfer.
// POST /api/send/{sid}/complete
func (s *Server) HandleSendComplete(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	sessionID := r.PathValue("sid")

	// Validate transfer
	transfer, err := s.db.GetSendTransferByID(ctx, sessionID)
	if err != nil {
		http.Error(w, `{"error":"send session not found"}`, http.StatusNotFound)
		return
	}
	// A retry after a lost reply: the send is already done, so answer the same.
	if transfer.Status == types.StatusComplete {
		writeJSON(w, http.StatusOK, map[string]interface{}{"token": transfer.Token})
		return
	}
	if transfer.Status != types.StatusUploading {
		http.Error(w, `{"error":"send session is not active"}`, http.StatusBadRequest)
		return
	}

	// Verify all chunks uploaded
	chunkCount, err := s.db.CountSendChunks(ctx, transfer.ID)
	if err != nil {
		log.Printf("send: count chunks: %v", err)
		http.Error(w, `{"error":"failed to verify chunks"}`, http.StatusInternalServerError)
		return
	}
	if chunkCount < transfer.ChunkCount {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("missing chunks: %d/%d uploaded", chunkCount, transfer.ChunkCount))
		return
	}

	// Get total encrypted size and reconcile against the hard cap (defends against
	// any concurrency that slipped past the per-chunk check).
	totalSize, _ := s.db.GetTotalSendChunkSize(ctx, transfer.ID)
	if totalSize > min(maxSendEncryptedSize, maxEncryptedTotal(transfer.OriginalSize, transfer.ChunkCount)) {
		http.Error(w, `{"error":"send exceeds maximum size"}`, http.StatusRequestEntityTooLarge)
		return
	}

	// Update transfer status
	if err := s.db.UpdateSendTransferSize(ctx, transfer.ID, totalSize); err != nil {
		log.Printf("send: update size: %v", err)
	}
	if err := s.db.UpdateSendTransferStatus(ctx, transfer.ID, types.StatusComplete); err != nil {
		log.Printf("send: update status: %v", err)
		http.Error(w, `{"error":"failed to finalize transfer"}`, http.StatusInternalServerError)
		return
	}

	s.audit(r, nil, types.AuditSendComplete, map[string]interface{}{
		"transfer_id": transfer.ID,
		"filename":    transfer.OriginalName,
		"size":        transfer.OriginalSize,
	})

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"token": transfer.Token,
	})
}

// HandleSendCancel abandons a send that has not completed: its stored chunks
// are queued for platform deletion and the transfer row is removed. Like chunk
// upload and complete it is authorised by the secret session id returned at
// init; a signed-in caller must also be the sender when the send has an owner.
// A finished send is not cancellable here.
// DELETE /api/send/{sid}
func (s *Server) HandleSendCancel(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	transfer, err := s.db.GetSendTransferByID(ctx, r.PathValue("sid"))
	if err != nil {
		http.Error(w, `{"error":"send session not found"}`, http.StatusNotFound)
		return
	}
	if claims := GetUserClaims(r); claims != nil && transfer.UserID != "" && claims.Sub != transfer.UserID {
		http.Error(w, `{"error":"not your send"}`, http.StatusForbidden)
		return
	}
	if transfer.Status != types.StatusUploading {
		http.Error(w, `{"error":"send session is not active"}`, http.StatusConflict)
		return
	}
	queued, err := s.db.CancelSendTransfer(ctx, transfer.ID)
	if errors.Is(err, index.ErrSendNotUploading) {
		http.Error(w, `{"error":"send session is not active"}`, http.StatusConflict)
		return
	}
	if err != nil {
		log.Printf("send: cancel transfer: %v", err)
		http.Error(w, `{"error":"failed to cancel"}`, http.StatusInternalServerError)
		return
	}
	if queued > 0 {
		s.signalDeletion()
	}
	w.WriteHeader(http.StatusNoContent)
}

// HandleGetSendInfo returns public info about a send transfer.
// GET /api/send/{token}
func (s *Server) HandleGetSendInfo(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	token := r.PathValue("token")

	transfer, err := s.db.GetSendTransferByToken(ctx, token)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"valid":  false,
			"reason": "transfer not found",
		})
		return
	}

	reason, valid := validateSendTransfer(transfer)
	if !valid {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"valid":  false,
			"reason": reason,
		})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"valid":           true,
		"file_name":       transfer.OriginalName,
		"salt":            transfer.Salt,                     // public KDF salt: lets the link holder open a sealed file_name
		"file_size":       SizeBucket(transfer.OriginalSize), // coarse band on a public endpoint
		"burn_after_read": transfer.BurnAfterRead,
		"expires_at":      transfer.ExpiresAt,
	})
}

// HandleGetSendMeta returns file metadata needed for decryption.
// GET /api/send/{token}/meta
func (s *Server) HandleGetSendMeta(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	token := r.PathValue("token")

	transfer, err := s.db.GetSendTransferByToken(ctx, token)
	if err != nil {
		http.Error(w, `{"error":"transfer not found"}`, http.StatusNotFound)
		return
	}

	reason, valid := validateSendTransfer(transfer)
	if !valid {
		writeError(w, http.StatusGone, reason)
		return
	}

	// Increment download counter
	if err := s.db.IncrementSendDownloads(ctx, transfer.ID); err != nil {
		log.Printf("send: increment downloads: %v", err)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"salt":          base64.StdEncoding.EncodeToString(transfer.Salt),
		"sha256":        transfer.SHA256,
		"chunk_count":   transfer.ChunkCount,
		"original_size": transfer.OriginalSize,
	})
}

// HandleGetSendChunk downloads an encrypted chunk from a send transfer.
// GET /api/send/{token}/chunks/{idx}
func (s *Server) HandleGetSendChunk(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	token := r.PathValue("token")
	chunkIndexStr := r.PathValue("idx")
	chunkIndex, err := strconv.Atoi(chunkIndexStr)
	if err != nil {
		http.Error(w, `{"error":"invalid chunk index"}`, http.StatusBadRequest)
		return
	}

	transfer, err := s.db.GetSendTransferByToken(ctx, token)
	if err != nil {
		http.Error(w, `{"error":"transfer not found"}`, http.StatusNotFound)
		return
	}

	inFlight := *transfer
	if inFlight.DownloadCount > 0 {
		inFlight.DownloadCount--
	}
	reason, valid := validateSendTransfer(&inFlight)
	if !valid {
		writeError(w, http.StatusGone, reason)
		return
	}

	chunk, err := s.db.GetSendChunkByIndex(ctx, transfer.ID, chunkIndex)
	if err != nil {
		http.Error(w, `{"error":"chunk not found"}`, http.StatusNotFound)
		return
	}
	// A signed-in sender's allowance pays for every download of their send.
	if transfer.UserID != "" && !s.relayDownloadAllowed(w, r, transfer.UserID, s.userIsAdmin(ctx, transfer.UserID), true, chunk.Size) {
		return
	}

	// Resolve the adapter that actually stored this chunk (pinned to its
	// platform:account). Picking a random global adapter here can land on a
	// different account whose token can't see this private repo → intermittent 404.
	adapter, err := s.resolveGlobalAdapter(ctx, chunk.Platform, chunk.Account)
	if err != nil {
		log.Printf("send: no global adapter for chunk download (%s:%s): %v", chunk.Platform, chunk.Account, err)
		http.Error(w, `{"error":"storage not available"}`, http.StatusInternalServerError)
		return
	}

	ref := types.ChunkRef{
		Platform:   chunk.Platform,
		Account:    chunk.Account,
		Repo:       chunk.Repo,
		RemotePath: chunk.RemotePath,
	}

	if streamer, ok := adapter.(adapters.ChunkStreamer); ok {
		sendChunkHeaders(w, chunk.SHA256, chunk.Compressed)
		out := &countingWriter{w: w}
		_, err := streamer.DownloadTo(ctx, ref, out)
		if out.n > 0 {
			s.recordRelay(ctx, transfer.UserID, 0, out.n)
		}
		if err != nil {
			if out.n > 0 {
				log.Printf("send: chunk stream failed mid-response: %v", err)
				panic(http.ErrAbortHandler)
			}
			w.Header().Del("X-Chunk-SHA256")
			w.Header().Del("X-Chunk-Compressed")
			s.writeChunkFetchError(ctx, w, adapter, "", &ref, err, "send")
			return
		}
		s.burnIfFullyServed(ctx, transfer, chunkIndex)
		return
	}

	data, err := adapter.Download(ctx, ref)
	if err != nil {
		s.writeChunkFetchError(ctx, w, adapter, "", &ref, err, "send")
		return
	}

	sendChunkHeaders(w, chunk.SHA256, chunk.Compressed)
	n, err := w.Write(data)
	if n > 0 {
		s.recordRelay(ctx, transfer.UserID, 0, int64(n))
	}
	if err != nil {
		return
	}
	s.burnIfFullyServed(ctx, transfer, chunkIndex)
}

func sendChunkHeaders(w http.ResponseWriter, sha string, compressed bool) {
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Chunk-SHA256", sha)
	if compressed {
		w.Header().Set("X-Chunk-Compressed", "true")
	}
}

// burnIfFullyServed deletes a one-shot send (burn-after-read, or one whose
// download limit is reached) once every one of its chunks has been delivered:
// the chunks are queued for platform deletion and the transfer row removed.
// Readers fetch chunks concurrently and out of order, so "the last chunk" is
// judged by distinct chunks served, not by the highest index.
func (s *Server) burnIfFullyServed(ctx context.Context, t *types.SendTransfer, idx int) {
	if !t.BurnAfterRead && (t.MaxDownloads <= 0 || t.DownloadCount < t.MaxDownloads) {
		return
	}
	served, err := s.db.MarkSendChunkServed(ctx, t.ID, idx)
	if err != nil {
		log.Printf("send: track served chunk: %v", err)
		return
	}
	if served < t.ChunkCount {
		return
	}
	queued, err := s.db.DeleteSendTransfer(ctx, t.ID)
	if err != nil {
		log.Printf("send: delete consumed transfer: %v", err)
		return
	}
	if queued > 0 {
		s.signalDeletion()
	}
}

// validateSendTransfer checks if a send transfer is still valid.
func validateSendTransfer(t *types.SendTransfer) (string, bool) {
	if t.Status != types.StatusComplete {
		return "transfer is not ready", false
	}
	if time.Now().After(t.ExpiresAt) {
		return "this link has expired", false
	}
	if t.BurnAfterRead && t.DownloadCount > 0 {
		return "this was a one-time link and has already been accessed", false
	}
	if t.MaxDownloads > 0 && t.DownloadCount >= t.MaxDownloads {
		return "download limit reached", false
	}
	return "", true
}

// getSendRepo returns the repo URL for anonymous sends, creating it if needed.
func (s *Server) getSendRepo(ctx context.Context, adapter adapters.PlatformAdapter) (string, error) {
	// Check if we have a stored send repo
	key := "send_repo_" + adapter.PlatformName()
	repoURL, err := s.db.GetSystemSetting(ctx, key)
	if err == nil && repoURL != "" {
		return repoURL, nil
	}

	// Create a new repo for sends
	repoName := disguise.RepoName(1)
	fullName, err := adapter.CreateRepo(ctx, repoName)
	if err != nil {
		return "", fmt.Errorf("create send repo: %w", err)
	}

	// Store for reuse
	if err := s.db.SetSystemSetting(ctx, key, fullName); err != nil {
		log.Printf("send: store send repo URL: %v", err)
	}

	return fullName, nil
}
