package chunker

import (
	"bytes"
	"encoding/hex"
	"testing"

	"github.com/zeebo/blake3"
)

func TestSliceAndHashIncludesFinalShortChunk(t *testing.T) {
	input := []byte("short file")
	var rebuilt bytes.Buffer
	manifest, err := SliceAndHash(bytes.NewReader(input), func(_ ChunkMeta, data []byte) error {
		_, err := rebuilt.Write(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(rebuilt.Bytes(), input) {
		t.Fatalf("reassembled data = %q, want %q", rebuilt.Bytes(), input)
	}
	if len(manifest) != 1 {
		t.Fatalf("chunk count = %d, want 1", len(manifest))
	}

	sum := blake3.Sum256(input)
	if manifest[0].Hash != hex.EncodeToString(sum[:]) ||
		manifest[0].Offset != 0 ||
		manifest[0].Length != len(input) {
		t.Fatalf("manifest = %+v, want one chunk covering the input", manifest)
	}
}

func TestSliceAndHashEmptyFileHasNoChunks(t *testing.T) {
	manifest, err := SliceAndHash(bytes.NewReader(nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(manifest) != 0 {
		t.Fatalf("chunk count = %d, want 0", len(manifest))
	}
}
