package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/SirNacou/mirage/packages/sync-core/chunker"
	"github.com/SirNacou/mirage/packages/sync-core/protocol"
)

type SyncClient struct {
	baseURL string
	http    *http.Client
}

func NewSyncClient(baseURL string) *SyncClient {
	return &SyncClient{
		baseURL: baseURL,
		http: &http.Client{
			Timeout: 60 * time.Second,
		},
	}
}

func (c *SyncClient) CheckBlocks(ctx context.Context, hashes []string) ([]string, error) {
	if len(hashes) == 0 {
		return make([]string, 0, 0), nil
	}

	payload, err := json.Marshal(map[string][]string{"hashes": hashes})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		c.baseURL+"/api/sync/blocks/check",
		bytes.NewReader(payload),
	)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("check blocks: unexpected status %d", resp.StatusCode)
	}

	var out struct {
		Missing []string `json:"missing"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out.Missing, nil
}

func (c *SyncClient) UploadBlock(ctx context.Context, hash string, data []byte) error {
	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodPut,
		c.baseURL+"/api/sync/blocks/"+hash,
		bytes.NewReader(data),
	)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/octet-stream")

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated &&
		resp.StatusCode != http.StatusNoContent &&
		resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("upload block %s: status %d: %s", hash, resp.StatusCode, string(body))
	}
	return nil
}

func (c *SyncClient) DownloadBlock(ctx context.Context, hash string, dst io.Writer) error {
	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodGet,
		c.baseURL+"/api/sync/blocks/"+hash,
		nil,
	)
	if err != nil {
		return err
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download block %s: status %d", hash, resp.StatusCode)
	}

	_, err = io.Copy(dst, resp.Body)
	return err
}

type CommitFileReq struct {
	RootID       string              `json:"root_id"`
	RelativePath string              `json:"relative_path"`
	Size         int64               `json:"size"`
	MtimeUnix    int64               `json:"mtime_unix"`
	IsDeleted    bool                `json:"is_deleted"`
	Chunks       []chunker.ChunkMeta `json:"chunks"`
}

func (c *SyncClient) CommitFile(ctx context.Context, reqBody CommitFileReq) (int64, error) {
	payload, err := json.Marshal(reqBody)
	if err != nil {
		return 0, err
	}

	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		c.baseURL+"/api/sync/files/commit",
		bytes.NewReader(payload),
	)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		return 0, fmt.Errorf(
			"commit file %s: status %d: %s",
			reqBody.RelativePath,
			resp.StatusCode,
			string(body),
		)
	}

	var out struct {
		SyncSeq int64 `json:"sync_seq"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, err
	}
	return out.SyncSeq, nil
}

func (c *SyncClient) ListChanges(
	ctx context.Context,
	rootID string,
	since int64,
) (protocol.SyncChangesResp, error) {
	u, err := url.Parse(c.baseURL + "/api/sync/changes")
	if err != nil {
		return protocol.SyncChangesResp{}, err
	}
	q := u.Query()
	q.Set("root_id", rootID)
	q.Set("since", strconv.FormatInt(since, 10))
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return protocol.SyncChangesResp{}, err
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return protocol.SyncChangesResp{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return protocol.SyncChangesResp{}, fmt.Errorf("list changes: status %d", resp.StatusCode)
	}

	var out protocol.SyncChangesResp
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return protocol.SyncChangesResp{}, err
	}

	return out, nil
}
