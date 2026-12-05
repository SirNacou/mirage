package sync

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/SirNacou/mirage/packages/sync-core/chunker"
	"github.com/SirNacou/mirage/packages/sync-core/protocol"
	"github.com/zeebo/blake3"
)

// BlockFetcher defines the client methods required by the pull loop.
type BlockFetcher interface {
	ListChanges(ctx context.Context, rootID string, since int64) (protocol.SyncChangesResp, error)
	DownloadBlock(ctx context.Context, hash string, dst io.Writer) error
}

// PullStore defines the SQLite state operations required by the pull loop.
type PullStore interface {
	GetLastSyncSeq(ctx context.Context) (int64, error)
	SetLastSyncSeq(ctx context.Context, seq int64) error
	UpsertFile(ctx context.Context, rec FileRecord) error
	DeleteFile(ctx context.Context, relPath string) error
}

// FileRecord mirrors the local_files metadata stored in SQLite.
type FileRecord struct {
	RelativePath  string
	Size          int64
	MtimeUnix     int64
	LastSyncedSeq int64
	Chunks        []chunker.ChunkMeta
}

type Puller struct {
	syncRoot string
	rootID   string
	client   BlockFetcher
	store    PullStore
}

func NewPuller(syncRoot, rootID string, client BlockFetcher, store PullStore) *Puller {
	return &Puller{
		syncRoot: filepath.Clean(syncRoot),
		rootID:   protocol.NormalizeRootID(rootID),
		client:   client,
		store:    store,
	}
}

// PullOnce fetches all remote changes since the stored sequence cursor and applies them in order.
func (p *Puller) PullOnce(ctx context.Context) (int64, error) {
	since, err := p.store.GetLastSyncSeq(ctx)
	if err != nil {
		return 0, fmt.Errorf("get last sync seq: %w", err)
	}

	resp, err := p.client.ListChanges(ctx, p.rootID, since)
	if err != nil {
		return since, fmt.Errorf("list changes since %d: %w", since, err)
	}

	currentSeq := since
	for _, ev := range resp.Changes {
		if err := ctx.Err(); err != nil {
			return currentSeq, err
		}

		if err := p.applyChange(ctx, ev); err != nil {
			return currentSeq, fmt.Errorf(
				"apply change seq=%d path=%q: %w",
				ev.SyncSeq,
				ev.RelativePath,
				err,
			)
		}

		if ev.SyncSeq > currentSeq {
			currentSeq = ev.SyncSeq
			if err := p.store.SetLastSyncSeq(ctx, currentSeq); err != nil {
				return currentSeq, fmt.Errorf("persist sync seq %d: %w", currentSeq, err)
			}
		}
	}

	// Advance cursor to LatestSeq if no individual change carried a higher seq.
	if resp.LatestSeq > currentSeq {
		currentSeq = resp.LatestSeq
		if err := p.store.SetLastSyncSeq(ctx, currentSeq); err != nil {
			return currentSeq, fmt.Errorf("persist latest sync seq %d: %w", currentSeq, err)
		}
	}

	return currentSeq, nil
}

func (p *Puller) applyChange(ctx context.Context, ev protocol.FileChangeEvent) error {
	relSlash, targetPath, err := p.resolveTargetPath(ev.RelativePath)
	if err != nil {
		return err
	}

	if ev.IsDeleted {
		if err := os.Remove(targetPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove deleted file: %w", err)
		}
		return p.store.DeleteFile(ctx, relSlash)
	}

	if err := p.writeFileFromChunks(ctx, targetPath, ev.Size, ev.MtimeUnix, ev.Chunks); err != nil {
		return err
	}

	return p.store.UpsertFile(ctx, FileRecord{
		RelativePath:  relSlash,
		Size:          ev.Size,
		MtimeUnix:     ev.MtimeUnix,
		LastSyncedSeq: ev.SyncSeq,
		Chunks:        ev.Chunks,
	})
}

func (p *Puller) writeFileFromChunks(
	ctx context.Context,
	targetPath string,
	expectedSize int64,
	mtimeUnix int64,
	chunks []chunker.ChunkMeta,
) error {
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
		return fmt.Errorf("create parent dirs: %w", err)
	}

	stagingDir := filepath.Join(p.syncRoot, mirageMetadataDir, mirageTempDir)
	if err := os.MkdirAll(stagingDir, 0o755); err != nil {
		return fmt.Errorf("create staging dir: %w", err)
	}

	tmpFile, err := os.CreateTemp(stagingDir, pullTempFilePattern)
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanup := func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
	}

	var totalWritten int64
	for _, ch := range chunks {
		if err := ctx.Err(); err != nil {
			cleanup()
			return err
		}

		var buf bytes.Buffer
		if err := p.client.DownloadBlock(ctx, ch.Hash, &buf); err != nil {
			cleanup()
			return fmt.Errorf("download chunk %s: %w", ch.Hash, err)
		}

		data := buf.Bytes()
		sum := blake3.Sum256(data)
		actualHash := hex.EncodeToString(sum[:])
		if !strings.EqualFold(actualHash, ch.Hash) {
			cleanup()
			return fmt.Errorf("hash mismatch for chunk %s: got %s", ch.Hash, actualHash)
		}

		if ch.Offset > 0 {
			if _, err := tmpFile.Seek(int64(ch.Offset), io.SeekStart); err != nil {
				cleanup()
				return fmt.Errorf("seek chunk offset %d: %w", ch.Offset, err)
			}
		}

		n, err := tmpFile.Write(data)
		if err != nil {
			cleanup()
			return fmt.Errorf("write chunk %s: %w", ch.Hash, err)
		}
		totalWritten += int64(n)
	}

	if expectedSize > 0 && totalWritten != expectedSize {
		if err := tmpFile.Truncate(expectedSize); err != nil {
			cleanup()
			return fmt.Errorf("truncate staged file to %d: %w", expectedSize, err)
		}
	}

	if err := tmpFile.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("sync staged file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close staged file: %w", err)
	}

	if mtimeUnix > 0 {
		modTime := time.Unix(mtimeUnix, 0)
		_ = os.Chtimes(tmpPath, modTime, modTime)
	}

	if err := os.Rename(tmpPath, targetPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("rename staged file to %s: %w", targetPath, err)
	}

	return nil
}

// resolveTargetPath normalizes a slash-delimited relative path and prevents path traversal.
func (p *Puller) resolveTargetPath(rawRel string) (string, string, error) {
	cleanedSlash := path.Clean("/" + strings.ReplaceAll(rawRel, "\\", "/"))
	relSlash := strings.TrimPrefix(cleanedSlash, "/")
	if relSlash == "" || relSlash == "." {
		return "", "", errors.New("empty relative path")
	}

	target := filepath.Join(p.syncRoot, filepath.FromSlash(relSlash))
	relToRoot, err := filepath.Rel(p.syncRoot, target)
	if err != nil || relToRoot == ".." ||
		strings.HasPrefix(relToRoot, ".."+string(os.PathSeparator)) {
		return "", "", fmt.Errorf("path escapes sync root: %q", rawRel)
	}

	return relSlash, target, nil
}
