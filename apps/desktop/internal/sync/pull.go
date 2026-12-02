package sync

import (
	"context"
	"io"
	"path/filepath"

	"github.com/SirNacou/mirage/packages/sync-core/chunker"
	"github.com/SirNacou/mirage/packages/sync-core/protocol"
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