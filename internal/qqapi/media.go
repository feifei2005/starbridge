package qqapi

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"
)

const md5PrefixSize = 10_002_432

type MediaSource struct {
	URL      string
	Data     []byte
	Filename string
}

type cachedMedia struct {
	FileInfo string
	Expires  time.Time
}

func (c *Client) UploadGroupImage(ctx context.Context, groupOpenID string, source MediaSource) (string, error) {
	return c.uploadImage(ctx, "groups", groupOpenID, source)
}

func (c *Client) UploadUserImage(ctx context.Context, userOpenID string, source MediaSource) (string, error) {
	return c.uploadImage(ctx, "users", userOpenID, source)
}

func (c *Client) uploadImage(ctx context.Context, scene, openID string, source MediaSource) (string, error) {
	if source.URL == "" && len(source.Data) == 0 {
		return "", fmt.Errorf("image has neither url nor data")
	}
	key := mediaCacheKey(scene, openID, source)
	if fileInfo, ok := c.cachedFileInfo(key); ok {
		return fileInfo, nil
	}

	var result FileResponse
	var err error
	if source.URL != "" {
		body := map[string]any{"file_type": 1, "url": source.URL, "srv_send_msg": false}
		err = c.doJSON(ctx, http.MethodPost, mediaPath(scene, openID, "files"), body, &result, true)
	} else {
		result, err = c.uploadImageData(ctx, scene, openID, source)
	}
	if err != nil {
		return "", err
	}
	if result.FileInfo == "" {
		return "", fmt.Errorf("qq media upload returned empty file_info")
	}
	c.cacheFileInfo(key, result)
	return result.FileInfo, nil
}

func (c *Client) uploadImageData(ctx context.Context, scene, openID string, source MediaSource) (FileResponse, error) {
	filename := source.Filename
	if filename == "" {
		filename = detectImageFilename(source.Data)
	}
	prefix := source.Data
	if len(prefix) > md5PrefixSize {
		prefix = prefix[:md5PrefixSize]
	}
	prepareBody := map[string]any{
		"file_type": 1,
		"file_size": strconv.Itoa(len(source.Data)),
		"file_name": filename,
		"md5":       hashMD5(source.Data),
		"sha1":      hashSHA1(source.Data),
		"md5_10m":   hashMD5(prefix),
	}
	var prepare UploadPrepareResponse
	if err := c.doJSON(ctx, http.MethodPost, mediaPath(scene, openID, "upload_prepare"), prepareBody, &prepare, true); err != nil {
		return FileResponse{}, err
	}
	blockSize := int64(prepare.BlockSize)
	if prepare.UploadID == "" || blockSize <= 0 || len(prepare.Parts) == 0 {
		return FileResponse{}, fmt.Errorf("invalid qq upload_prepare response")
	}
	if err := c.uploadParts(ctx, scene, openID, source.Data, prepare, blockSize); err != nil {
		return FileResponse{}, err
	}

	var result FileResponse
	if err := c.doJSON(
		ctx,
		http.MethodPost,
		mediaPath(scene, openID, "files"),
		map[string]string{"upload_id": prepare.UploadID},
		&result,
		true,
	); err != nil {
		return FileResponse{}, err
	}
	return result, nil
}

func (c *Client) uploadParts(
	ctx context.Context,
	scene, openID string,
	data []byte,
	prepare UploadPrepareResponse,
	blockSize int64,
) error {
	concurrency := prepare.UploadConfig.Concurrency
	if concurrency < 1 {
		concurrency = 1
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	semaphore := make(chan struct{}, concurrency)
	errCh := make(chan error, len(prepare.Parts))
	var wg sync.WaitGroup
	for _, part := range prepare.Parts {
		part := part
		start, end, err := uploadPartBounds(part.Index, blockSize, int64(len(data)))
		if err != nil {
			return err
		}
		chunk := data[start:end]
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case semaphore <- struct{}{}:
				defer func() { <-semaphore }()
			case <-ctx.Done():
				return
			}
			if err := c.uploadOnePart(ctx, scene, openID, prepare.UploadID, part, chunk, prepare.UploadConfig); err != nil {
				select {
				case errCh <- err:
				default:
				}
				cancel()
			}
		}()
	}
	wg.Wait()
	close(errCh)
	if err := <-errCh; err != nil {
		return err
	}
	return nil
}

func uploadPartBounds(index int, blockSize, fileSize int64) (int64, int64, error) {
	// QQ upload_prepare numbers parts from 1, while byte slices start at 0.
	if index < 1 || blockSize <= 0 || fileSize <= 0 {
		return 0, 0, fmt.Errorf("qq upload part %d has invalid file bounds", index)
	}
	start := (int64(index) - 1) * blockSize
	if start >= fileSize {
		return 0, 0, fmt.Errorf("qq upload part %d is outside file bounds", index)
	}
	end := start + blockSize
	if end > fileSize {
		end = fileSize
	}
	return start, end, nil
}

func (c *Client) uploadOnePart(
	ctx context.Context,
	scene, openID, uploadID string,
	part UploadPart,
	data []byte,
	cfg UploadConfig,
) error {
	retryTimeout := time.Duration(cfg.RetryTimeout) * time.Second
	if retryTimeout <= 0 {
		retryTimeout = 5 * time.Minute
	}
	retryDelay := time.Duration(cfg.RetryDelay) * time.Second
	if retryDelay <= 0 {
		retryDelay = time.Second
	}
	deadline := time.Now().Add(retryTimeout)
	for {
		err := c.putPresignedPart(ctx, part.PresignedURL, data)
		if err == nil {
			body := map[string]any{
				"upload_id":  uploadID,
				"part_index": part.Index,
				"block_size": strconv.Itoa(len(data)),
				"md5":        hashMD5(data),
			}
			err = c.doJSON(ctx, http.MethodPost, mediaPath(scene, openID, "upload_part_finish"), body, nil, true)
		}
		if err == nil {
			return nil
		}
		if time.Now().Add(retryDelay).After(deadline) {
			return fmt.Errorf("upload qq media part %d: %w", part.Index, err)
		}
		timer := time.NewTimer(retryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (c *Client) putPresignedPart(ctx context.Context, endpoint string, data []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.ContentLength = int64(len(data))
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return fmt.Errorf("presigned upload returned http %d: %s", resp.StatusCode, string(body))
	}
	return nil
}

func mediaPath(scene, openID, action string) string {
	return "/v2/" + scene + "/" + url.PathEscape(openID) + "/" + action
}

func mediaCacheKey(scene, openID string, source MediaSource) string {
	if source.URL != "" {
		return scene + "\x00" + openID + "\x00url\x00" + source.URL
	}
	h := sha256.Sum256(source.Data)
	return scene + "\x00" + openID + "\x00sha256\x00" + hex.EncodeToString(h[:])
}

func (c *Client) cachedFileInfo(key string) (string, bool) {
	c.mediaMu.Lock()
	defer c.mediaMu.Unlock()
	entry, ok := c.mediaCache[key]
	if !ok || time.Now().After(entry.Expires) {
		delete(c.mediaCache, key)
		return "", false
	}
	return entry.FileInfo, true
}

func (c *Client) cacheFileInfo(key string, result FileResponse) {
	ttl := time.Duration(result.TTL) * time.Second
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	margin := 30 * time.Second
	if ttl <= margin {
		margin = ttl / 10
	}
	c.mediaMu.Lock()
	c.mediaCache[key] = cachedMedia{FileInfo: result.FileInfo, Expires: time.Now().Add(ttl - margin)}
	c.mediaMu.Unlock()
}

func detectImageFilename(data []byte) string {
	contentType := http.DetectContentType(data)
	switch contentType {
	case "image/jpeg":
		return "starbridge.jpg"
	case "image/gif":
		return "starbridge.gif"
	case "image/webp":
		return "starbridge.webp"
	case "image/bmp":
		return "starbridge.bmp"
	default:
		return "starbridge.png"
	}
}

func hashMD5(data []byte) string {
	sum := md5.Sum(data)
	return hex.EncodeToString(sum[:])
}

func hashSHA1(data []byte) string {
	sum := sha1.Sum(data)
	return hex.EncodeToString(sum[:])
}
