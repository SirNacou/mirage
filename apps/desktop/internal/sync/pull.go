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

	"github.com/SirNacou/mirage/apps/desktop/internal/model"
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
	GetFile(ctx context.Context, relPath string) (*model.FileRecord, error)
	SetLastSyncSeq(ctx context.Context, seq int64) error
	UpsertFile(ctx context.Context, rec model.FileRecord) error
	DeleteFile(ctx context.Context, relPath string) error
}

type FileRecord = model.FileRecord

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

	previous, err := p.store.GetFile(ctx, relSlash)
	if err != nil {
		return fmt.Errorf("get local file state: %w", err)
	}
	localExists, localMatches, err := localFileMatches(targetPath, previous)
	if err != nil {
		return err
	}
	remoteMatches := false
	if !ev.IsDeleted {
		_, remoteMatches, err = localFileMatchesManifest(targetPath, ev.Size, ev.Chunks)
		if err != nil {
			return err
		}
	}

	if ev.IsDeleted {
		var conflictPath string
		if localExists && !localMatches {
			conflictPath, err = copyConflictFile(targetPath)
			if err != nil {
				return fmt.Errorf("preserve local conflict: %w", err)
			}
		}
		if err := os.Remove(targetPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			if conflictPath != "" {
				_ = os.Remove(conflictPath)
			}
			return fmt.Errorf("remove deleted file: %w", err)
		}
		return p.store.DeleteFile(ctx, relSlash)
	}

	if remoteMatches {
		return p.recordAppliedFile(ctx, relSlash, targetPath, ev)
	}

	if !localExists && previous != nil {
		conflictPath, err := newConflictPath(targetPath)
		if err != nil {
			return fmt.Errorf("preserve local deletion conflict: %w", err)
		}
		if err := p.writeFileFromChunks(ctx, conflictPath, ev.Size, ev.MtimeUnix, ev.Chunks); err != nil {
			return fmt.Errorf("preserve remote conflict: %w", err)
		}
		return nil
	}

	var conflictPath string
	if localExists && !localMatches {
		conflictPath, err = copyConflictFile(targetPath)
		if err != nil {
			return fmt.Errorf("preserve local conflict: %w", err)
		}
	}

	if err := p.writeFileFromChunks(ctx, targetPath, ev.Size, ev.MtimeUnix, ev.Chunks); err != nil {
		if conflictPath != "" {
			_ = os.Remove(conflictPath)
		}
		return err
	}

	return p.recordAppliedFile(ctx, relSlash, targetPath, ev)
}

func (p *Puller) recordAppliedFile(
	ctx context.Context,
	relSlash, targetPath string,
	ev protocol.FileChangeEvent,
) error {
	info, err := os.Stat(targetPath)
	if err != nil {
		return fmt.Errorf("stat applied file: %w", err)
	}

	return p.store.UpsertFile(ctx, model.FileRecord{
		RelativePath:  relSlash,
		Size:          ev.Size,
		MtimeUnix:     ev.MtimeUnix,
		MtimeUnixNano: info.ModTime().UnixNano(),
		LastSyncedSeq: ev.SyncSeq,
		Chunks:        ev.Chunks,
	})
}

func localFileMatches(targetPath string, previous *model.FileRecord) (bool, bool, error) {
	if previous == nil {
		info, err := os.Stat(targetPath)
		if errors.Is(err, os.ErrNotExist) {
			return false, false, nil
		}
		if err != nil {
			return false, false, fmt.Errorf("stat local file: %w", err)
		}
		if !info.Mode().IsRegular() {
			return true, false, fmt.Errorf("local path is not a regular file: %s", targetPath)
		}
		return true, false, nil
	}
	return localFileMatchesManifest(targetPath, previous.Size, previous.Chunks)
}

func localFileMatchesManifest(
	targetPath string,
	expectedSize int64,
	expectedChunks []chunker.ChunkMeta,
) (bool, bool, error) {
	info, err := os.Stat(targetPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, false, nil
	}
	if err != nil {
		return false, false, fmt.Errorf("stat local file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return true, false, fmt.Errorf("local path is not a regular file: %s", targetPath)
	}
	if info.Size() != expectedSize {
		return true, false, nil
	}

	f, err := os.Open(targetPath)
	if err != nil {
		return false, false, fmt.Errorf("open local file: %w", err)
	}
	defer f.Close()

	manifest, err := chunker.SliceAndHash(f, nil)
	if err != nil {
		return false, false, fmt.Errorf("hash local file: %w", err)
	}
	return true, chunkManifestsEqual(manifest, expectedChunks), nil
}

func chunkManifestsEqual(left, right []chunker.ChunkMeta) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if !strings.EqualFold(left[i].Hash, right[i].Hash) ||
			left[i].Offset != right[i].Offset ||
			left[i].Length != right[i].Length {
			return false
		}
	}
	return true
}

func copyConflictFile(sourcePath string) (string, error) {
	src, err := os.Open(sourcePath)
	if err != nil {
		return "", err
	}
	defer src.Close()

	info, err := src.Stat()
	if err != nil {
		return "", fmt.Errorf("stat conflict source: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("conflict source is not a regular file: %s", sourcePath)
	}

	dst, err := os.CreateTemp(filepath.Dir(sourcePath), filepath.Base(sourcePath)+".conflict-*")
	if err != nil {
		return "", fmt.Errorf("create conflict copy: %w", err)
	}
	dstPath := dst.Name()
	cleanup := func() {
		_ = dst.Close()
		_ = os.Remove(dstPath)
	}

	if _, err := io.Copy(dst, src); err != nil {
		cleanup()
		return "", fmt.Errorf("copy local conflict: %w", err)
	}
	if err := dst.Chmod(info.Mode().Perm()); err != nil {
		cleanup()
		return "", fmt.Errorf("set conflict permissions: %w", err)
	}
	if err := dst.Sync(); err != nil {
		cleanup()
		return "", fmt.Errorf("sync conflict copy: %w", err)
	}
	if err := dst.Close(); err != nil {
		_ = os.Remove(dstPath)
		return "", fmt.Errorf("close conflict copy: %w", err)
	}
	if err := os.Chtimes(dstPath, info.ModTime(), info.ModTime()); err != nil {
		_ = os.Remove(dstPath)
		return "", fmt.Errorf("set conflict modification time: %w", err)
	}
	return dstPath, nil
}

func newConflictPath(targetPath string) (string, error) {
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
		return "", fmt.Errorf("create conflict directory: %w", err)
	}
	f, err := os.CreateTemp(filepath.Dir(targetPath), filepath.Base(targetPath)+".conflict-*")
	if err != nil {
		return "", err
	}
	conflictPath := f.Name()
	if err := f.Close(); err != nil {
		_ = os.Remove(conflictPath)
		return "", err
	}
	if err := os.Remove(conflictPath); err != nil {
		return "", err
	}
	return conflictPath, nil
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
	var expectedOffset int64
	for _, ch := range chunks {
		if err := ctx.Err(); err != nil {
			cleanup()
			return err
		}
		if ch.Offset < 0 || int64(ch.Offset) != expectedOffset || ch.Length <= 0 {
			cleanup()
			return fmt.Errorf("invalid chunk range at offset %d with length %d", ch.Offset, ch.Length)
		}

		var buf bytes.Buffer
		if err := p.client.DownloadBlock(ctx, ch.Hash, &buf); err != nil {
			cleanup()
			return fmt.Errorf("download chunk %s: %w", ch.Hash, err)
		}

		data := buf.Bytes()
		if len(data) != ch.Length {
			cleanup()
			return fmt.Errorf("chunk %s length mismatch: got %d, want %d", ch.Hash, len(data), ch.Length)
		}
		sum := blake3.Sum256(data)
		actualHash := hex.EncodeToString(sum[:])
		if !strings.EqualFold(actualHash, ch.Hash) {
			cleanup()
			return fmt.Errorf("hash mismatch for chunk %s: got %s", ch.Hash, actualHash)
		}

		n, err := tmpFile.Write(data)
		if err != nil {
			cleanup()
			return fmt.Errorf("write chunk %s: %w", ch.Hash, err)
		}
		if n != len(data) {
			cleanup()
			return io.ErrShortWrite
		}
		totalWritten += int64(n)
		expectedOffset += int64(ch.Length)
	}

	if totalWritten != expectedSize {
		cleanup()
		return fmt.Errorf("downloaded file size mismatch: got %d, want %d", totalWritten, expectedSize)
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
		if err := os.Chtimes(tmpPath, modTime, modTime); err != nil {
			_ = os.Remove(tmpPath)
			return fmt.Errorf("set staged file modification time: %w", err)
		}
	}

	if err := replaceFile(tmpPath, targetPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("replace file at %s: %w", targetPath, err)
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
