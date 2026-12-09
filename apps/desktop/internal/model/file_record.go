package model

import "github.com/SirNacou/mirage/packages/sync-core/chunker"

type FileRecord struct {
	RelativePath  string
	Size          int64
	MtimeUnix     int64
	MtimeUnixNano int64
	LastSyncedSeq int64
	Chunks        []chunker.ChunkMeta
}
