package cmd

import (
	"context"
	"log"
	"net/http"
	"strconv"

	"github.com/zcrypt/zcrypt/adapters"
	"github.com/zcrypt/zcrypt/types"
)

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
		log.Printf("send: no global adapter for chunk download (%q:%q): %v", chunk.Platform, chunk.Account, err) //nolint:gosec // %q escapes the stored values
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
