package domain

import (
	"strings"
	"testing"

	"github.com/SirNacou/mirage/packages/sync-core/chunker"
)

func TestValidateManifestBlocks(t *testing.T) {
	hash := strings.Repeat("a", 64)

	tests := []struct {
		name      string
		chunks    []chunker.ChunkMeta
		available map[string]int64
		wantErr   bool
	}{
		{
			name: "all blocks available",
			chunks: []chunker.ChunkMeta{
				{Hash: hash, Offset: 0, Length: 4},
			},
			available: map[string]int64{hash: 4},
		},
		{
			name: "missing block",
			chunks: []chunker.ChunkMeta{
				{Hash: hash, Offset: 0, Length: 4},
			},
			available: map[string]int64{},
			wantErr:   true,
		},
		{
			name: "block length mismatch",
			chunks: []chunker.ChunkMeta{
				{Hash: hash, Offset: 0, Length: 4},
			},
			available: map[string]int64{hash: 5},
			wantErr:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateManifestBlocks(tt.chunks, tt.available)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ValidateManifestBlocks() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}
