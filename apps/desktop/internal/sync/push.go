package sync

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/SirNacou/mirage/apps/desktop/internal/client"
	"github.com/SirNacou/mirage/apps/desktop/internal/model"
	"github.com/SirNacou/mirage/packages/sync-core/chunker"
	"github.com/SirNacou/mirage/packages/sync-core/protocol"
)

const (
	mirageMetadataDir   = ".mirage"
	mirageTempDir       = "tmp"
	pullTempFilePattern = "pull-*.part"
	partialFileSuffix   = ".part"
)

// BlockUploader defines the client methods required by the push loop.
type BlockUploader interface {
	CheckBlocks(ctx context.Context, hashes []string) ([]string, error)
	UploadBlock(ctx context.Context, hash string, data []byte) error
	CommitFile(ctx context.Context, reqBody client.CommitFileReq) (int64, error)
}

// PushStore defines the SQLite state operations required by the push loop.
type PushStore interface {
	ListFiles(ctx context.Context) ([]model.FileRecord, error)
	UpsertFile(ctx context.Context, rec model.FileRecord) error
	DeleteFile(ctx context.Context, relPath string) error
	SetLastSyncSeq(ctx context.Context, seq int64) error
}

type Pusher struct {
	syncRoot string
	rootID   string
	client   BlockUploader
	store    PushStore
}

func NewPusher(syncRoot, rootID string, client BlockUploader, store PushStore) *Pusher {
	return &Pusher{
		syncRoot: filepath.Clean(syncRoot),
		rootID:   protocol.NormalizeRootID(rootID),
		client:   client,
		store:    store,
	}
}

// PushOnce scans the sync root, pushes new/modified files, and commits deletions for missing files.
func (p *Pusher) PushOnce(ctx context.Context) error {
	knownFiles, err := p.store.ListFiles(ctx)
	if err != nil {
		return fmt.Errorf("list local files: %w", err)
	}

	knownByPath := make(map[string]model.FileRecord, len(knownFiles))
	for _, rec := range knownFiles {
		knownByPath[rec.RelativePath] = rec
	}

	seenPaths := make(map[string]struct{})

	err = filepath.WalkDir(p.syncRoot, func(fullPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}

		relToRoot, err := filepath.Rel(p.syncRoot, fullPath)
		if err != nil || relToRoot == "." {
			return nil
		}

		relSlash := filepath.ToSlash(relToRoot)
		if isIgnoredRelPath(relSlash) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		// Skip directories and symlinks in Phase 2 file sync.
		if d.IsDir() || d.Type()&fs.ModeSymlink != 0 {
			return nil
		}

		info, err := d.Info()
		if err != nil {
			return fmt.Errorf("stat %s: %w", relSlash, err)
		}

		seenPaths[relSlash] = struct{}{}
		mtimeUnix := info.ModTime().UTC().Unix()
		size := info.Size()

		if prev, ok := knownByPath[relSlash]; ok {
			if prev.Size == size && prev.MtimeUnix == mtimeUnix {
				return nil
			}
		}

		if err := p.pushFile(ctx, fullPath, relSlash, size, mtimeUnix); err != nil {
			return fmt.Errorf("push file %q: %w", relSlash, err)
		}
		return nil
	})
	if err != nil {
		return err
	}

	// Detect files present in SQLite that no longer exist on disk.
	for relPath, prev := range knownByPath {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, exists := seenPaths[relPath]; exists {
			continue
		}

		if err := p.pushDeletion(ctx, relPath, prev.MtimeUnix); err != nil {
			return fmt.Errorf("push deletion %q: %w", relPath, err)
		}
	}

	return nil
}

func (p *Pusher) pushFile(
	ctx context.Context,
	fullPath, relSlash string,
	size, mtimeUnix int64,
) error {
	f, err := os.Open(fullPath)
	if err != nil {
		return fmt.Errorf("open file: %w", err)
	}
	defer f.Close()

	type chunkPayload struct {
		meta chunker.ChunkMeta
		data []byte
	}

	var payloads []chunkPayload
	hashes := make([]string, 0)

	manifest, err := chunker.SliceAndHash(f, func(meta chunker.ChunkMeta, data []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Copy chunk bytes since chunker implementations may reuse internal buffers across iterations.
		buf := make([]byte, len(data))
		copy(buf, data)
		payloads = append(payloads, chunkPayload{meta: meta, data: buf})
		hashes = append(hashes, meta.Hash)
		return nil
	})
	if err != nil {
		return fmt.Errorf("slice and hash: %w", err)
	}

	if manifest == nil {
		manifest = []chunker.ChunkMeta{}
	}

	missing, err := p.client.CheckBlocks(ctx, hashes)
	if err != nil {
		return fmt.Errorf("check missing blocks: %w", err)
	}

	missingSet := make(map[string]struct{}, len(missing))
	for _, h := range missing {
		missingSet[h] = struct{}{}
	}

	for _, cp := range payloads {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, needUpload := missingSet[cp.meta.Hash]; !needUpload {
			continue
		}
		if err := p.client.UploadBlock(ctx, cp.meta.Hash, cp.data); err != nil {
			return fmt.Errorf("upload block %s: %w", cp.meta.Hash, err)
		}
	}

	seq, err := p.client.CommitFile(ctx, client.CommitFileReq{
		RootID:       p.rootID,
		RelativePath: relSlash,
		Size:         size,
		MtimeUnix:    mtimeUnix,
		IsDeleted:    false,
		Chunks:       manifest,
	})
	if err != nil {
		return fmt.Errorf("commit file: %w", err)
	}

	if err := p.store.UpsertFile(ctx, model.FileRecord{
		RelativePath:  relSlash,
		Size:          size,
		MtimeUnix:     mtimeUnix,
		LastSyncedSeq: seq,
		Chunks:        manifest,
	}); err != nil {
		return fmt.Errorf("upsert local file state: %w", err)
	}

	if seq > 0 {
		if err := p.store.SetLastSyncSeq(ctx, seq); err != nil {
			return fmt.Errorf("update sync seq %d: %w", seq, err)
		}
	}

	return nil
}

func (p *Pusher) pushDeletion(ctx context.Context, relSlash string, prevMtime int64) error {
	seq, err := p.client.CommitFile(ctx, client.CommitFileReq{
		RootID:       p.rootID,
		RelativePath: relSlash,
		Size:         0,
		MtimeUnix:    prevMtime,
		IsDeleted:    true,
		Chunks:       []chunker.ChunkMeta{},
	})
	if err != nil {
		return fmt.Errorf("commit deletion: %w", err)
	}

	if err := p.store.DeleteFile(ctx, relSlash); err != nil {
		return fmt.Errorf("delete local file state: %w", err)
	}

	if seq > 0 {
		if err := p.store.SetLastSyncSeq(ctx, seq); err != nil {
			return fmt.Errorf("update sync seq %d: %w", seq, err)
		}
	}

	return nil
}

func isIgnoredRelPath(relSlash string) bool {
	cleaned := strings.TrimPrefix(path.Clean("/"+strings.ReplaceAll(relSlash, "\\", "/")), "/")
	if cleaned == "" || cleaned == "." {
		return true
	}
	if cleaned == mirageMetadataDir || strings.HasPrefix(cleaned, mirageMetadataDir+"/") {
		return true
	}
	// Only ignore staging part files created during pull assembly.
	if strings.HasPrefix(cleaned, mirageMetadataDir+"/"+mirageTempDir+"/") ||
		strings.HasSuffix(cleaned, partialFileSuffix) {
		return true
	}
	return false
}
