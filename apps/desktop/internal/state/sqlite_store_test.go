package state

import (
	"context"
	"testing"

	"github.com/SirNacou/mirage/apps/desktop/internal/model"
)

func TestStorePersistsNanosecondModificationTime(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	record := model.FileRecord{
		RelativePath:  "notes.txt",
		Size:          4,
		MtimeUnix:     1,
		MtimeUnixNano: 1_000_000_123,
		LastSyncedSeq: 2,
	}
	if err := store.UpsertFile(context.Background(), record); err != nil {
		t.Fatal(err)
	}

	got, err := store.GetFile(context.Background(), record.RelativePath)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil {
		t.Fatal("GetFile() returned nil")
	}
	if got.MtimeUnixNano != record.MtimeUnixNano {
		t.Fatalf("mtime unix nanos = %d, want %d", got.MtimeUnixNano, record.MtimeUnixNano)
	}
}
