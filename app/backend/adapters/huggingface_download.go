package adapters

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/zcrypt/zcrypt/types"
)

// Download returns a whole chunk in memory.
func (h *HuggingFaceAdapter) Download(ctx context.Context, ref types.ChunkRef) ([]byte, error) {
	return downloadViaStream(ctx, h, ref)
}

// DownloadTo streams a chunk into w as it arrives.
func (h *HuggingFaceAdapter) DownloadTo(ctx context.Context, ref types.ChunkRef, w io.Writer) (int64, error) {
	body, err := h.open(ctx, ref)
	if err != nil {
		return 0, err
	}
	n, err := copyBody(w, body)
	if err != nil {
		return n, fmt.Errorf("read download body: %w", err)
	}
	return n, nil
}

func (h *HuggingFaceAdapter) open(ctx context.Context, ref types.ChunkRef) (io.ReadCloser, error) {
	// Handle legacy chunks that stored only the short repo name (without username prefix)
	repo := ref.Repo
	if !strings.Contains(repo, "/") {
		repo = h.username + "/" + repo
	}
	downloadURL := fmt.Sprintf("%s/%s/resolve/main/%s", hfEndpoint, repo, ref.RemotePath)

	req, err := http.NewRequestWithContext(ctx, "GET", downloadURL, nil)
	if err != nil {
		return nil, fmt.Errorf("create download request: %w", err)
	}
	h.setAuth(req)

	resp, err := h.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download chunk: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf("download chunk %s: %w", ref.RemotePath, ErrNotFound)
		}
		return nil, fmt.Errorf("download returned %d: %s", resp.StatusCode, string(body))
	}
	return resp.Body, nil
}
