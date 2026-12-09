package state

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/SirNacou/mirage/apps/desktop/internal/model"
	"github.com/SirNacou/mirage/apps/desktop/internal/state/gen/models"
	"github.com/SirNacou/mirage/packages/sync-core/chunker"
	"github.com/aarondl/opt/omit"
	"github.com/pressly/goose/v3"
	"github.com/stephenafamo/bob"
	"github.com/stephenafamo/bob/dialect/sqlite"
	"github.com/stephenafamo/bob/dialect/sqlite/dm"
	"github.com/stephenafamo/bob/dialect/sqlite/im"
	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

type LocalFileRecord = model.FileRecord

type Store struct {
	rawDB *sql.DB
	exec  bob.DB
}

func OpenStore(syncRoot string) (*Store, error) {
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

func (s *Store) SetLastSyncSeq(ctx context.Context, seq int64) error {
	cursor := &models.SyncCursor{ID: 1}
	return cursor.Update(ctx, s.exec, &models.SyncCursorSetter{
		LastSyncSeq: omit.From(seq),
	})
}

func (s *Store) GetFile(ctx context.Context, relPath string) (*model.FileRecord, error) {
	row, err := models.FindLocalFile(ctx, s.exec, relPath)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	var chunks []chunker.ChunkMeta
	if err := json.Unmarshal([]byte(row.ChunksJSON), &chunks); err != nil {
		return nil, fmt.Errorf("decode chunks for %q: %w", row.RelativePath, err)
	}

	return &model.FileRecord{
		RelativePath:  row.RelativePath,
		Size:          row.Size,
		MtimeUnix:     row.MtimeUnix,
		MtimeUnixNano: row.MtimeUnixNano,
		LastSyncedSeq: row.LastSyncedSeq,
		Chunks:        chunks,
	}, nil
}

func (s *Store) ListAllFiles(ctx context.Context) (map[string]LocalFileRecord, error) {
	files, err := s.ListFiles(ctx)
	if err != nil {
		return nil, err
	}

	res := make(map[string]LocalFileRecord, len(files))
	for _, file := range files {
		res[file.RelativePath] = file
	}
	return res, nil
}

func (s *Store) ListFiles(ctx context.Context) ([]model.FileRecord, error) {
	rows, err := models.LocalFiles.Query().All(ctx, s.exec)
	if err != nil {
		return nil, err
	}

	res := make([]model.FileRecord, 0, len(rows))
	for _, row := range rows {
		var chunks []chunker.ChunkMeta
		if err := json.Unmarshal([]byte(row.ChunksJSON), &chunks); err != nil {
			return nil, fmt.Errorf("decode chunks for %q: %w", row.RelativePath, err)
		}
		res = append(res, model.FileRecord{
			RelativePath:  row.RelativePath,
			Size:          row.Size,
			MtimeUnix:     row.MtimeUnix,
			MtimeUnixNano: row.MtimeUnixNano,
			LastSyncedSeq: row.LastSyncedSeq,
			Chunks:        chunks,
		})
	}
	return res, nil
}

func (s *Store) UpsertFile(ctx context.Context, rec model.FileRecord) error {
	chunksJSON, err := json.Marshal(rec.Chunks)
	if err != nil {
		return err
	}

	_, err = models.LocalFiles.Insert(
		&models.LocalFileSetter{
			RelativePath:  omit.From(rec.RelativePath),
			Size:          omit.From(rec.Size),
			MtimeUnix:     omit.From(rec.MtimeUnix),
			MtimeUnixNano: omit.From(rec.MtimeUnixNano),
			LastSyncedSeq: omit.From(rec.LastSyncedSeq),
			ChunksJSON:    omit.From(string(chunksJSON)),
		},
		im.OnConflict(models.LocalFiles.Columns.RelativePath.Name()).DoUpdate(
			im.SetExcluded(
				models.LocalFiles.Columns.Size.Name(),
				models.LocalFiles.Columns.MtimeUnix.Name(),
				models.LocalFiles.Columns.MtimeUnixNano.Name(),
				models.LocalFiles.Columns.LastSyncedSeq.Name(),
				models.LocalFiles.Columns.ChunksJSON.Name(),
			),
		),
	).Exec(ctx, s.exec)

	return err
}

func (s *Store) DeleteFile(ctx context.Context, relPath string) error {
	_, err := models.LocalFiles.Delete(
		dm.Where(models.LocalFiles.Columns.RelativePath.EQ(sqlite.Arg(relPath))),
	).Exec(ctx, s.exec)
	return err
}
