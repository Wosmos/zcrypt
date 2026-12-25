package cmd

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/zcrypt/zcrypt/config"
)

// sweepOrphanedStagingFiles removes staged .enc files that no longer have a
// chunks row: orphans accumulated by every historical cancel/purge/expiry
// that deleted DB rows without touching the staging dir. Runs at boot and on
// every cleanup cycle. Chunks that still have a row are never swept, even
// exhausted ones: a requeue after a degraded sync re-reads their staging copy.
// Files younger than an hour are skipped: HandleChunkUpload stages the file
// BEFORE inserting its chunk row, so a very fresh file can be live yet not in
// the DB for a moment.
func (s *Server) sweepOrphanedStagingFiles(ctx context.Context) {
	stagingDir, err := config.StagingDir()
	if err != nil {
		log.Printf("cleanup: staging sweeper: staging dir: %v", err)
		return
	}
	const minAge = time.Hour
	if n := sweepReceiveTemps(stagingDir, minAge); n > 0 {
		log.Printf("cleanup: staging sweeper removed %d abandoned chunk bodies", n)
	}
	entries, err := os.ReadDir(stagingDir)
	if err != nil {
		log.Printf("cleanup: staging sweeper: read dir: %v", err)
		return
	}

	var ids []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".enc") {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".enc")
		// chunk_id is a UUID; anything else isn't ours to judge (and would break
		// the uuid[] cast in the batch lookup).
		if _, err := uuid.Parse(id); err != nil {
			continue
		}
		if info, err := e.Info(); err != nil || time.Since(info.ModTime()) < minAge {
			continue
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return
	}

	removed := 0
	const lookupBatch = 500
	for start := 0; start < len(ids); start += lookupBatch {
		if ctx.Err() != nil {
			return
		}
		end := min(start+lookupBatch, len(ids))
		batch := ids[start:end]
		existing, err := s.db.FilterExistingChunkIDs(ctx, batch)
		if err != nil {
			log.Printf("cleanup: staging sweeper: check chunk ids: %v", err)
			return
		}
		for _, id := range batch {
			if existing[id] {
				continue
			}
			p := filepath.Join(stagingDir, id+".enc")
			if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
				log.Printf("cleanup: staging sweeper: remove %s: %v", p, err)
				continue
			}
			removed++
		}
	}
	if removed > 0 {
		log.Printf("cleanup: staging sweeper removed %d orphaned chunk files", removed)
	}
}
