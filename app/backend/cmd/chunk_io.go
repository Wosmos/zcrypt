package cmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/zcrypt/zcrypt/adapters"
	"github.com/zcrypt/zcrypt/types"
)

// receiveTempPrefix names chunk bodies still being received. The staging
// sweeper removes ones left behind by a crash.
const receiveTempPrefix = ".recv-"

// errChunkRead marks a failure reading the client's body, as opposed to
// writing it to disk.
var errChunkRead = errors.New("read chunk body")

type readTracker struct {
	r   io.Reader
	err error
}

func (t *readTracker) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if err != nil && err != io.EOF {
		t.err = err
	}
	return n, err
}

// receivedChunk is an upload body written to a temp file in the staging dir.
type receivedChunk struct {
	path   string
	size   int64
	sha256 string
}

// discard removes the temp file. Safe after a successful rename.
func (c *receivedChunk) discard() { _ = os.Remove(c.path) }

// receiveChunk copies at most limit bytes of body into a temp file in dir,
// hashing them on the way, so an upload is never held in memory whole.
func receiveChunk(body io.Reader, dir string, limit int64) (*receivedChunk, error) {
	f, err := os.CreateTemp(dir, receiveTempPrefix+"*")
	if err != nil {
		return nil, fmt.Errorf("create temp chunk: %w", err)
	}
	h := sha256.New()
	src := &readTracker{r: io.LimitReader(body, limit)}
	n, err := io.Copy(io.MultiWriter(f, h), src)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(f.Name())
		if src.err != nil {
			return nil, fmt.Errorf("%w: %w", errChunkRead, err)
		}
		return nil, fmt.Errorf("write temp chunk: %w", err)
	}
	return &receivedChunk{path: f.Name(), size: n, sha256: hex.EncodeToString(h.Sum(nil))}, nil
}

// openVerifiedChunk opens a stored chunk and confirms it hashes to want by
// streaming it, then rewinds it for serving. A chunk with no recorded hash is
// never trusted.
func openVerifiedChunk(path, want string) (*os.File, int64, error) {
	if want == "" {
		return nil, 0, errors.New("no recorded hash")
	}
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return nil, 0, err
	}
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err == nil && !strings.EqualFold(hex.EncodeToString(h.Sum(nil)), want) {
		err = errors.New("hash mismatch")
	}
	if err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	return f, n, nil
}

// sweepReceiveTemps removes chunk bodies abandoned mid-receive by a crash.
func sweepReceiveTemps(dir string, olderThan time.Duration) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	removed := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), receiveTempPrefix) {
			continue
		}
		if info, err := e.Info(); err != nil || time.Since(info.ModTime()) < olderThan {
			continue
		}
		if os.Remove(filepath.Join(dir, e.Name())) == nil {
			removed++
		}
	}
	return removed
}

// chunkBody is a chunk's ciphertext ready to send: a file on disk, or bytes
// a non-streaming adapter already returned.
type chunkBody struct {
	r    io.Reader
	size int64
	f    *os.File
}

func fileChunkBody(f *os.File, size int64) *chunkBody { return &chunkBody{r: f, size: size, f: f} }

func bytesChunkBody(b []byte) *chunkBody {
	return &chunkBody{r: bytes.NewReader(b), size: int64(len(b))}
}

func (b *chunkBody) close() {
	if b != nil && b.f != nil {
		_ = b.f.Close()
	}
}

// openStagedChunk opens a chunk the sync worker has not pushed yet.
func openStagedChunk(stagingDir, chunkID string) (*os.File, int64, error) {
	f, err := os.Open(filepath.Join(stagingDir, filepath.Base(chunkID)+".enc")) //nolint:gosec // base name of a database UUID
	if err != nil {
		return nil, 0, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	return f, info.Size(), nil
}

// fetchChunkToCache streams a chunk from its platform into the ciphertext
// cache and returns it opened, verified against the recorded hash. It fails
// when the cache is unavailable, so the caller can fall back to memory.
func fetchChunkToCache(ctx context.Context, streamer adapters.ChunkStreamer, chunk types.ChunkRef) (*os.File, int64, error) {
	if chunk.SHA256 == "" {
		return nil, 0, errNoCache
	}
	cache := openChunkCacheWriter(chunk.ChunkID)
	if cache == nil {
		return nil, 0, errNoCache
	}
	hasher := sha256.New()
	if _, err := streamer.DownloadTo(ctx, chunk, io.MultiWriter(cache, hasher)); err != nil {
		cache.discard()
		return nil, 0, err
	}
	if !strings.EqualFold(hex.EncodeToString(hasher.Sum(nil)), chunk.SHA256) {
		cache.discard()
		return nil, 0, fmt.Errorf("sha mismatch for chunk %s", chunk.ChunkID)
	}
	f, n, err := cache.commitAndOpen()
	if err != nil {
		return nil, 0, fmt.Errorf("%w: %w", errNoCache, err)
	}
	return f, n, nil
}

// errNoCache means the chunk could not be staged in the cache; the caller
// fetches it into memory instead.
var errNoCache = errors.New("chunk cache unavailable")
