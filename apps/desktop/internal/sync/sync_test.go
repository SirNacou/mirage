package sync

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SirNacou/mirage/apps/desktop/internal/client"
	"github.com/SirNacou/mirage/apps/desktop/internal/model"
	"github.com/SirNacou/mirage/packages/sync-core/chunker"
	"github.com/SirNacou/mirage/packages/sync-core/protocol"
	"github.com/zeebo/blake3"
)

type memorySyncStore struct {
	lastSeq     int64
	files       map[string]model.FileRecord
	failUpserts int
}

func newMemorySyncStore() *memorySyncStore {
	return &memorySyncStore{files: make(map[string]model.FileRecord)}
}

func (s *memorySyncStore) GetLastSyncSeq(context.Context) (int64, error) {
	return s.lastSeq, nil
}

func (s *memorySyncStore) SetLastSyncSeq(_ context.Context, seq int64) error {
	s.lastSeq = seq
	return nil
}

func (s *memorySyncStore) GetFile(_ context.Context, relPath string) (*model.FileRecord, error) {
	rec, exists := s.files[relPath]
	if !exists {
		return nil, nil
	}
	return &rec, nil
}

func (s *memorySyncStore) ListFiles(context.Context) ([]model.FileRecord, error) {
	files := make([]model.FileRecord, 0, len(s.files))
	for _, file := range s.files {
		files = append(files, file)
	}
	return files, nil
}

func (s *memorySyncStore) UpsertFile(_ context.Context, rec model.FileRecord) error {
	if s.failUpserts > 0 {
		s.failUpserts--
		return errors.New("injected upsert failure")
	}
	s.files[rec.RelativePath] = rec
	return nil
}

func (s *memorySyncStore) DeleteFile(_ context.Context, relPath string) error {
	delete(s.files, relPath)
	return nil
}

type memorySyncClient struct {
	changes protocol.SyncChangesResp
	blocks  map[string][]byte
	commits []client.CommitFileReq
	nextSeq int64
}

func (c *memorySyncClient) ListChanges(context.Context, string, int64) (protocol.SyncChangesResp, error) {
	return c.changes, nil
}

func (c *memorySyncClient) DownloadBlock(_ context.Context, hash string, dst io.Writer) error {
	data, exists := c.blocks[hash]
	if !exists {
		return fmt.Errorf("unknown block %s", hash)
	}
	_, err := dst.Write(data)
	return err
}

func (c *memorySyncClient) CheckBlocks(_ context.Context, hashes []string) ([]string, error) {
	return hashes, nil
}

func (c *memorySyncClient) UploadBlock(_ context.Context, _ string, _ []byte) error {
	return nil
}

func (c *memorySyncClient) CommitFile(_ context.Context, req client.CommitFileReq) (int64, error) {
	c.commits = append(c.commits, req)
	c.nextSeq++
	return c.nextSeq, nil
}

func TestPullPreservesLocalEditAsConflictCopy(t *testing.T) {
	root := t.TempDir()
	localPath := filepath.Join(root, "notes.txt")
	if err := os.WriteFile(localPath, []byte("local edit"), 0o600); err != nil {
		t.Fatal(err)
	}

	store := newMemorySyncStore()
	store.files["notes.txt"] = fileRecord("notes.txt", []byte("base"), 1)
	store.failUpserts = 1
	client := clientWithRemoteChange("notes.txt", []byte("remote"), 2, false)

	puller := NewPuller(root, "root", client, store)
	if _, err := puller.PullOnce(context.Background()); err == nil {
		t.Fatal("expected injected state write failure")
	}
	if _, matches, err := localFileMatchesManifest(
		localPath,
		client.changes.Changes[0].Size,
		client.changes.Changes[0].Chunks,
	); err != nil || !matches {
		t.Fatalf("applied remote file match = %v, error %v", matches, err)
	}
	if _, err := puller.PullOnce(context.Background()); err != nil {
		t.Fatal(err)
	}

	assertFileContents(t, localPath, "remote")
	conflicts, err := filepath.Glob(localPath + ".conflict-*")
	if err != nil {
		t.Fatal(err)
	}
	if len(conflicts) != 1 {
		t.Fatalf("found %d conflict copies, want 1", len(conflicts))
	}
	assertFileContents(t, conflicts[0], "local edit")
}

func TestPullPreservesLocalEditWhenRemoteDeletesFile(t *testing.T) {
	root := t.TempDir()
	localPath := filepath.Join(root, "notes.txt")
	if err := os.WriteFile(localPath, []byte("local edit"), 0o600); err != nil {
		t.Fatal(err)
	}
	store := newMemorySyncStore()
	store.files["notes.txt"] = fileRecord("notes.txt", []byte("base"), 1)
	client := clientWithRemoteChange("notes.txt", nil, 2, true)

	puller := NewPuller(root, "root", client, store)
	if _, err := puller.PullOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(localPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("original file stat error = %v, want not-exist", err)
	}
	conflicts, err := filepath.Glob(localPath + ".conflict-*")
	if err != nil {
		t.Fatal(err)
	}
	if len(conflicts) != 1 {
		t.Fatalf("found %d conflict copies, want 1", len(conflicts))
	}
	assertFileContents(t, conflicts[0], "local edit")
}

func TestPullPreservesRemoteVersionWhenLocalFileWasDeleted(t *testing.T) {
	root := t.TempDir()
	store := newMemorySyncStore()
	store.lastSeq = 2
	store.files["notes.txt"] = fileRecord("notes.txt", []byte("base"), 1)
	client := clientWithRemoteChange("notes.txt", []byte("remote"), 3, false)

	puller := NewPuller(root, "root", client, store)
	if _, err := puller.PullOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, exists := store.files["notes.txt"]; !exists {
		t.Fatal("local deletion state was replaced")
	}

	conflicts, err := filepath.Glob(filepath.Join(root, "notes.txt.conflict-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(conflicts) != 1 {
		t.Fatalf("found %d remote conflict copies, want 1", len(conflicts))
	}
	assertFileContents(t, conflicts[0], "remote")

	pusher := NewPusher(root, "root", client, store)
	if err := pusher.PushOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if store.lastSeq != 3 {
		t.Fatalf("push advanced pull cursor to %d, want 3", store.lastSeq)
	}

	var pushedConflict, deletedOriginal bool
	for _, commit := range client.commits {
		if strings.HasPrefix(commit.RelativePath, "notes.txt.conflict-") && !commit.IsDeleted {
			pushedConflict = true
		}
		if commit.RelativePath == "notes.txt" && commit.IsDeleted {
			deletedOriginal = true
		}
	}
	if !pushedConflict || !deletedOriginal {
		t.Fatalf("push commits = %+v, want conflict copy and original deletion", client.commits)
	}
}

func TestPushDetectsSameSizeChangesWithinOneSecond(t *testing.T) {
	root := t.TempDir()
	localPath := filepath.Join(root, "notes.txt")
	if err := os.WriteFile(localPath, []byte("edit"), 0o600); err != nil {
		t.Fatal(err)
	}

	baseTime := time.Date(2026, 1, 2, 3, 4, 5, 100_000_000, time.UTC)
	localTime := baseTime.Add(700 * time.Millisecond)
	if err := os.Chtimes(localPath, localTime, localTime); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(localPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.ModTime().Unix() != baseTime.Unix() {
		t.Fatal("test filesystem did not preserve sub-second timestamps")
	}

	store := newMemorySyncStore()
	prev := fileRecord("notes.txt", []byte("base"), 1)
	prev.Size = info.Size()
	prev.MtimeUnixNano = baseTime.UnixNano()
	store.files["notes.txt"] = prev
	client := &memorySyncClient{}

	pusher := NewPusher(root, "root", client, store)
	if err := pusher.PushOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(client.commits) != 1 {
		t.Fatalf("commit count = %d, want 1", len(client.commits))
	}
}

func TestPullRejectsChunkLengthMismatchWithoutReplacingFile(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "notes.txt")
	if err := os.WriteFile(target, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}

	data := []byte("new")
	sum := blake3.Sum256(data)
	hash := fmt.Sprintf("%x", sum)
	puller := NewPuller(root, "root", &memorySyncClient{
		blocks: map[string][]byte{hash: data},
	}, newMemorySyncStore())

	err := puller.writeFileFromChunks(
		context.Background(),
		target,
		4,
		0,
		[]chunker.ChunkMeta{{Hash: hash, Offset: 0, Length: 4}},
	)
	if err == nil {
		t.Fatal("expected a chunk length mismatch error")
	}
	assertFileContents(t, target, "original")
}

func clientWithRemoteChange(relPath string, contents []byte, seq int64, deleted bool) *memorySyncClient {
	client := &memorySyncClient{
		blocks:  make(map[string][]byte),
		nextSeq: 10,
	}
	var chunks []chunker.ChunkMeta
	if !deleted {
		sum := blake3.Sum256(contents)
		hash := fmt.Sprintf("%x", sum)
		client.blocks[hash] = contents
		chunks = []chunker.ChunkMeta{{Hash: hash, Offset: 0, Length: len(contents)}}
	}
	client.changes = protocol.SyncChangesResp{
		LatestSeq: seq,
		Changes: []protocol.FileChangeEvent{{
			SyncSeq:      seq,
			RelativePath: relPath,
			Size:         int64(len(contents)),
			MtimeUnix:    time.Now().Unix(),
			IsDeleted:    deleted,
			Chunks:       chunks,
		}},
	}
	return client
}

func fileRecord(relPath string, contents []byte, seq int64) model.FileRecord {
	manifest, err := chunker.SliceAndHash(strings.NewReader(string(contents)), nil)
	if err != nil {
		panic(err)
	}
	return model.FileRecord{
		RelativePath:  relPath,
		Size:          int64(len(contents)),
		MtimeUnix:     1,
		MtimeUnixNano: time.Unix(1, 0).UnixNano(),
		LastSyncedSeq: seq,
		Chunks:        manifest,
	}
}

func assertFileContents(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("file contents = %q, want %q", got, want)
	}
}
