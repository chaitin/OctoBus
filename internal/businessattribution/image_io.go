package businessattribution

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

const DefaultMaxImageBytes int64 = 20 << 20

func copyImageFile(sourcePath, imageDir string, maxBytes int64) (DownloadedImage, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxImageBytes
	}
	sourcePath = strings.TrimSpace(sourcePath)
	if sourcePath == "" {
		return DownloadedImage{}, workflowError(CodeInvalidInput, "local image path is required")
	}
	file, err := os.Open(sourcePath)
	if err != nil {
		return DownloadedImage{}, fmt.Errorf("open local image: %w", err)
	}
	defer file.Close()
	data, err := readLimited(file, maxBytes)
	if err != nil {
		return DownloadedImage{}, err
	}
	return storeImageBytes(data, imageDir, maxBytes)
}

func storeImageBytes(data []byte, imageDir string, maxBytes int64) (DownloadedImage, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxImageBytes
	}
	if int64(len(data)) > maxBytes {
		return DownloadedImage{}, workflowError(CodeInvalidInput, "image exceeds maximum size", fmt.Sprintf(
			"size=%d max=%d", len(data), maxBytes,
		))
	}
	contentType := http.DetectContentType(data)
	if !isSupportedImageType(contentType) {
		return DownloadedImage{}, workflowError(CodeInvalidInput, "downloaded content is not a supported image", contentType)
	}
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	path, err := privateImageFile(imageDir, digest, contentType)
	if err != nil {
		return DownloadedImage{}, err
	}
	if err := writePrivateFile(path, data); err != nil {
		return DownloadedImage{}, err
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		absolute = path
	}
	return DownloadedImage{
		Path:        absolute,
		SHA256:      digest,
		ContentType: contentType,
		Size:        int64(len(data)),
		Ref:         "sha256:" + digest,
	}, nil
}

func readLimited(reader io.Reader, maxBytes int64) ([]byte, error) {
	limited := io.LimitReader(reader, maxBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("read image: %w", err)
	}
	if int64(len(data)) > maxBytes {
		return nil, workflowError(CodeInvalidInput, "image exceeds maximum size", fmt.Sprintf(
			"max=%d", maxBytes,
		))
	}
	return data, nil
}

func writePrivateFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create private image directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".image-*.tmp")
	if err != nil {
		return fmt.Errorf("create private image temp file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return fmt.Errorf("chmod private image: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return fmt.Errorf("write private image: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("sync private image: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("close private image: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("replace private image: %w", err)
	}
	return nil
}

func isSupportedImageType(contentType string) bool {
	switch strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0])) {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return true
	default:
		return false
	}
}

type LocalImageDownloader struct {
	Path     string
	ImageDir string
	MaxBytes int64
}

func (d LocalImageDownloader) Download(_ context.Context, _ PrivateMessageEvent) (DownloadedImage, error) {
	return copyImageFile(d.Path, d.ImageDir, d.MaxBytes)
}
