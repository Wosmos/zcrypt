package adapters

import (
	"bytes"
	"context"
	"io"

	"github.com/zcrypt/zcrypt/types"
)

// downloadViaStream buffers a streamed chunk, for callers that need the whole
// chunk in memory. Sizing the buffer from the recorded size avoids regrowth.
func downloadViaStream(ctx context.Context, s ChunkStreamer, ref types.ChunkRef) ([]byte, error) {
	var buf bytes.Buffer
	if ref.Size > 0 {
		buf.Grow(int(ref.Size))
	}
	if _, err := s.DownloadTo(ctx, ref, &buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// copyBody writes body to w and closes it.
func copyBody(w io.Writer, body io.ReadCloser) (int64, error) {
	defer func() { _ = body.Close() }()
	return io.Copy(w, body)
}
