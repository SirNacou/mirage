package state

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"os"
	"path/filepath"

	"github.com/SirNacou/mirage/packages/sync-core/chunker"
	"github.com/pressly/goose/v3"
	"github.com/sirnacou/mirage/apps/desktop/internal/state/gen/models"
	"github.com/stephenafamo/bob"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

type LocalFileRecord struct {
	RelativePath  string
	Size          int64
	MtimeUnix     int64
	LastSyncedSeq int64
	Chunks        []chunker.ChunkMeta
}

type Store struct {
	rawDB *sql.DB
	exec  bob.DB
}

func Open(syncRoot string) (*Store, error) {
	metaDir := filepath.Join(syncRoot, ".mirage")
	if err := os.MkdirAll(filepath.Join(metaDir, "tmp"), 0o755); err != nil {
		return nil, fmt.Errorf("create .mirage dir: %w", err)
	}

	dbPath := filepath.Join(metaDir, "state.db")
	rawDB, err := sql.Open("sqlite", dbPath+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	rawDB.SetMaxOpenConns(1)

	goose.SetBaseFS(migrationsFS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		_ = rawDB.Close()
		return nil, err
	}
	if err := goose.Up(rawDB, "migrations"); err != nil {
		_ = rawDB.Close()
		return nil, fmt.Errorf("run sqlite migrations: %w", err)
	}

	return &Store{
		rawDB: rawDB,
		exec:  bob.NewDB(rawDB),
	}, nil
}

func (s *Store) Close() error {
	return s.rawDB.Close()
}

func (s *Store) GetLastSyncSeq(ctx context.Context) (int64, error) {
	cursor, err := models.FindSyncCursor(ctx, s.exec, 1)
	if err != nil {
		return 0, err
	}
	return cursor.LastSyncSeq, nil
}
