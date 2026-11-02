package oss

import (
	"bytes"
	"fmt"
	"mime"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aliyun/aliyun-oss-go-sdk/oss"
)

// Config OSS 配置
type Config struct {
	AccessKeyID     string
	AccessKeySecret string
	Bucket          string
	Endpoint        string
	AccelEndpoint   string // 加速端点（可选）
}

// Uploader OSS 文件上传器
type Uploader struct {
	cfg    Config
	client *oss.Client
	bucket *oss.Bucket
}

// NewUploader 初始化 OSS 上传器
func NewUploader(cfg Config) (*Uploader, error) {
	// 创建 OSS 客户端
	client, err := oss.New(cfg.Endpoint, cfg.AccessKeyID, cfg.AccessKeySecret)
	if err != nil {
		return nil, fmt.Errorf("failed to create oss client: %w", err)
	}

	// 获取 Bucket 对象
	bucket, err := client.Bucket(cfg.Bucket)
	if err != nil {
		return nil, fmt.Errorf("failed to get bucket: %w", err)
	}

	return &Uploader{
		cfg:    cfg,
		client: client,
		bucket: bucket,
	}, nil
}

// Upload 上传文件到 OSS，返回文件 URL
// objectKey: OSS 中的对象键（路径），如 "knowledge-bases/kb1/file.docx"
// filePath: 本地文件路径
// 上传时显式设 Content-Type + Content-Disposition:inline，保证浏览器内联显示（而非强制下载）。
func (u *Uploader) Upload(objectKey, filePath string) (string, error) {
	// 打开本地文件
	file, err := os.Open(filePath)
	if err != nil {
		return "", fmt.Errorf("failed to open file: %w", err)
	}
	defer file.Close()

	// 上传到 OSS
	err = u.bucket.PutObject(objectKey, file,
		oss.ContentType(guessContentType(objectKey)),
		oss.ContentDisposition("inline"))
	if err != nil {
		return "", fmt.Errorf("failed to upload to oss: %w", err)
	}

	// 构建 URL（使用标准端点，不使用加速端点用于生成访问 URL）
	// OSS URL 格式：https://bucket.endpoint/objectKey
	// 例如：https://interview-review-2026.oss-cn-beijing.aliyuncs.com/documents/1692547200_file.png

	return buildOSSURL(u.cfg.Bucket, u.cfg.Endpoint, objectKey), nil
}

// UploadWithContent 直接上传内容（字节数据）
func (u *Uploader) UploadWithContent(objectKey string, content []byte) (string, error) {
	err := u.bucket.PutObject(objectKey, bytes.NewReader(content),
		oss.ContentType(guessContentType(objectKey)),
		oss.ContentDisposition("inline"))
	if err != nil {
		return "", fmt.Errorf("failed to upload to oss: %w", err)
	}

	return buildOSSURL(u.cfg.Bucket, u.cfg.Endpoint, objectKey), nil
}

// guessContentType 按对象键扩展名猜测 Content-Type（OSS 默认可能给 octet-stream 导致浏览器下载）。
func guessContentType(objectKey string) string {
	if ct := mime.TypeByExtension(filepath.Ext(objectKey)); ct != "" {
		return ct
	}
	return "application/octet-stream"
}

// buildOSSURL 组装 OSS 公网 URL；对象键路径段做百分号编码（文件名常含空格/中文，
// 原样拼接会产生非法 URL，MinerU 精准 API / 视觉模型无法拉取）。
func buildOSSURL(bucket, endpoint, objectKey string) string {
	// 使用标准端点生成 URL（而不是加速端点），移除 https:// 前缀以便组装
	if len(endpoint) > 8 && endpoint[:8] == "https://" {
		endpoint = endpoint[8:]
	}
	segs := strings.Split(objectKey, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return fmt.Sprintf("https://%s.%s/%s", bucket, endpoint, strings.Join(segs, "/"))
}

// GenerateObjectKey 为原始文件生成 OSS 对象键
// 格式：documents/{timestamp}_{fileName}
// 例如：documents/1692547200_数学笔记.docx
func GenerateObjectKey(kbID uint, fileName string) string {
	timestamp := time.Now().Unix()
	return fmt.Sprintf("documents/%d_%s", timestamp, fileName)
}
