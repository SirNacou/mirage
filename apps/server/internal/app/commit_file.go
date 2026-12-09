package app

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/SirNacou/mirage/apps/server/internal/domain"
	"github.com/SirNacou/mirage/apps/server/internal/infra/db/gen/models"
	"github.com/SirNacou/mirage/packages/sync-core/chunker"
	"github.com/SirNacou/mirage/packages/sync-core/protocol"
	"github.com/aarondl/opt/omit"
	"github.com/stephenafamo/bob"
	"github.com/stephenafamo/bob/dialect/psql"
	"github.com/stephenafamo/bob/dialect/psql/im"
	"github.com/stephenafamo/bob/types"
)

type CommitFileCommand struct {
	RootID       string
	RelativePath string
	Size         int64
	MtimeUnix    int64
	IsDeleted    bool
	Chunks       []chunker.ChunkMeta
}

type CommitFileHandler struct {
	exec bob.Executor
}

func NewCommitFileHandler(exec bob.Executor) *CommitFileHandler {
	return &CommitFileHandler{exec: exec}
}

func (h *CommitFileHandler) Handle(ctx context.Context, cmd CommitFileCommand) (int64, error) {
	safePath, err := domain.ParseSafeRelPath(cmd.RelativePath)
	if err != nil {
		return 0, err
	}

	if err := domain.ValidateManifest(cmd.Size, cmd.IsDeleted, cmd.Chunks); err != nil {
		return 0, err
	}

	if len(cmd.Chunks) > 0 {
		hashes := make([]string, 0, len(cmd.Chunks))
		seen := make(map[string]struct{}, len(cmd.Chunks))
		for _, chunk := range cmd.Chunks {
			hash, err := domain.ParseBlockHash(chunk.Hash)
			if err != nil {
				return 0, err
			}
			if _, exists := seen[hash.String()]; !exists {
				seen[hash.String()] = struct{}{}
				hashes = append(hashes, hash.String())
			}
		}

		rows, err := models.Chunks.Query(
			models.SelectWhere.Chunks.Hash.In(hashes...),
		).All(ctx, h.exec)
		if err != nil {
			return 0, fmt.Errorf("load committed blocks: %w", err)
		}
		available := make(map[string]int64, len(rows))
		for _, row := range rows {
			available[row.Hash] = row.Size
		}
		if err := domain.ValidateManifestBlocks(cmd.Chunks, available); err != nil {
			return 0, err
		}
	}

	rootID := protocol.NormalizeRootID(cmd.RootID)

	chunks := cmd.Chunks
	if chunks == nil {
		chunks = []chunker.ChunkMeta{}
	}
	chunksJSON, err := json.Marshal(chunks)
	if err != nil {
		return 0, err
	}

	file, err := models.Files.Insert(
		&models.FileSetter{
			RootID:       omit.From(rootID),
			RelativePath: omit.From(safePath.String()),
			Size:         omit.From(cmd.Size),
			MtimeUnix:    omit.From(cmd.MtimeUnix),
			IsDeleted:    omit.From(cmd.IsDeleted),
			Chunks:       omit.From(types.NewJSON(json.RawMessage(chunksJSON))),
		},
		im.OnConflict(models.Files.Columns.RootID.Name(), models.Files.Columns.RelativePath.Name()).
			DoUpdate(
				im.SetExcluded(
					models.Files.Columns.Size.Name(),
					models.Files.Columns.MtimeUnix.Name(),
					models.Files.Columns.IsDeleted.Name(),
					models.Files.Columns.Chunks.Name(),
				),
				im.SetCol(models.Files.Columns.SyncSeq.Name()).
					To(psql.Raw("nextval('global_sync_seq')")),
				im.SetCol(models.Files.Columns.UpdatedAt.Name()).To(psql.Raw("NOW()")),
			),
		im.Returning(models.Files.Columns.SyncSeq),
	).One(ctx, h.exec)
	if err != nil {
		return 0, err
	}

	return file.SyncSeq, nil
}
