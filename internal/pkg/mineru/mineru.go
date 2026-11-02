// Package mineru 对接 MinerU 精准解析 API（token 模式）。
// 端点：POST {base}/extract/task（提交文件 URL）→ task_id；GET {base}/extract/task/{task_id}（轮询）；
// 产出：full_zip_url（内含 full.md + *_content_list.json + images/）。
package mineru

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// Config MinerU 精准解析 API 配置（对应 config.yaml mineru: 段）。
type Config struct {
	Token   string // cfg.MinerU.Token
	BaseURL string // cfg.MinerU.BaseURL，如 https://mineru.net/api/v4
	Model   string // cfg.MinerU.Model，如 vlm
}

// Client MinerU 精准解析 API 客户端。
type Client struct {
	token   string
	base    string
	model   string
	http    *http.Client
	pollInt time.Duration
}

// New 创建 MinerU 客户端。
func New(cfg Config) *Client {
	return &Client{
		token:   cfg.Token,
		base:    cfg.BaseURL,
		model:   cfg.Model,
		http:    &http.Client{Timeout: 30 * time.Second},
		pollInt: 3 * time.Second,
	}
}

// ---- 提交 ----

// Submit 提交文件（我方 OSS 公网 URL）解析任务，返回 task_id。
// POST {base}/extract/task  Header: Authorization: Bearer <token>
// Body: {"url", "model_version", "enable_formula", "enable_table", "data_id"}
func (c *Client) Submit(ctx context.Context, fileURL, dataID string) (string, error) {
	body, _ := json.Marshal(map[string]any{
		"url":             fileURL,
		"model_version":   c.model,
		"enable_formula":  true, // 数学公式 → LaTeX
		"enable_table":    true, // 表格 → HTML
		"data_id":         dataID,
	})
	resp, err := c.postJSON(ctx, "/extract/task", body)
	if err != nil {
		return "", err
	}
	var r struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			TaskID string `json:"task_id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(resp, &r); err != nil {
		return "", fmt.Errorf("mineru submit parse: %w", err)
	}
	if r.Code != 0 || r.Data.TaskID == "" {
		return "", fmt.Errorf("mineru submit failed: code=%d msg=%s", r.Code, r.Msg)
	}
	return r.Data.TaskID, nil
}

// ---- 轮询 ----

// TaskState MinerU 任务状态。
type TaskState struct {
	State      string // pending / running / done / failed
	FullZipURL string // done 时有效
	ErrMsg     string // failed 时有效
}

// Poll 查询任务状态，直到 done/failed 或 ctx 取消。
func (c *Client) Poll(ctx context.Context, taskID string) (*TaskState, error) {
	for {
		st, err := c.Query(ctx, taskID)
		if err != nil {
			return nil, err
		}
		if st.State == "done" || st.State == "failed" {
			return st, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(c.pollInt):
		}
	}
}

// Query 单次查询任务状态。
func (c *Client) Query(ctx context.Context, taskID string) (*TaskState, error) {
	resp, err := c.getJSON(ctx, "/extract/task/"+taskID)
	if err != nil {
		return nil, err
	}
	var r struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			State      string `json:"state"`
			FullZipURL string `json:"full_zip_url"`
			ErrMsg     string `json:"err_msg"`
		} `json:"data"`
	}
	if err := json.Unmarshal(resp, &r); err != nil {
		return nil, fmt.Errorf("mineru query parse: %w", err)
	}
	if r.Code != 0 {
		return nil, fmt.Errorf("mineru query failed: code=%d msg=%s", r.Code, r.Msg)
	}
	return &TaskState{State: r.Data.State, FullZipURL: r.Data.FullZipURL, ErrMsg: r.Data.ErrMsg}, nil
}

// ---- 下载 ----

// DownloadZip 下载解析结果 zip 到 destDir，返回 zip 文件路径。
// 产出物（解压后）：full.md + *_content_list.json + images/。
func (c *Client) DownloadZip(ctx context.Context, fullZipURL, destDir string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fullZipURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("mineru download zip: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("mineru download zip: status %d", resp.StatusCode)
	}
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return "", err
	}
	path := filepath.Join(destDir, "mineru_result.zip")
	f, err := os.Create(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if _, err := io.Copy(f, resp.Body); err != nil {
		return "", err
	}
	return path, nil
}

// ---- 工具 ----

func (c *Client) postJSON(ctx context.Context, path string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.token)
	return c.do(req)
}

func (c *Client) getJSON(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	return c.do(req)
}

func (c *Client) do(req *http.Request) ([]byte, error) {
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("mineru http %d: %s", resp.StatusCode, truncate(string(b), 200))
	}
	return b, nil
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
