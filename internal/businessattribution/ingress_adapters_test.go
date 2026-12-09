package businessattribution

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDingTalkImageDownloaderUsesOfficialFlowAndCachesToken(t *testing.T) {
	imageBytes, err := os.ReadFile("testdata/ocr-table.png")
	if err != nil {
		t.Fatal(err)
	}
	var tokenCalls atomic.Int64
	var fileCalls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1.0/oauth2/accessToken":
			tokenCalls.Add(1)
			if r.Method != http.MethodPost {
				t.Fatalf("token method=%s", r.Method)
			}
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if body["appKey"] != "client-id" || body["appSecret"] != "client-secret" {
				t.Fatalf("token body=%v", body)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"accessToken": "access-token", "expireIn": 3600})
		case "/v1.0/robot/messageFiles/download":
			if r.Header.Get("x-acs-dingtalk-access-token") != "access-token" {
				t.Fatalf("missing access token header")
			}
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if body["downloadCode"] != "download-code" || body["robotCode"] != "robot-code" {
				t.Fatalf("download body=%v", body)
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"downloadUrl": "http://" + r.Host + "/file"})
		case "/file":
			fileCalls.Add(1)
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(imageBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	downloader := &DingTalkImageDownloader{
		ClientID:     "client-id",
		ClientSecret: "client-secret",
		RobotCode:    "robot-code",
		APIBase:      server.URL,
		HTTPClient:   server.Client(),
		ImageDir:     filepath.Join(t.TempDir(), "images"),
		AllowHTTP:    true,
	}
	event := PrivateMessageEvent{PictureDownloadCode: "download-code"}
	first, err := downloader.Download(context.Background(), event)
	if err != nil {
		t.Fatal(err)
	}
	if first.ContentType != "image/png" || first.Size != int64(len(imageBytes)) || !strings.HasPrefix(first.Ref, "sha256:") {
		t.Fatalf("first image=%+v", first)
	}
	sum := sha256.Sum256(imageBytes)
	if first.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("sha=%s", first.SHA256)
	}
	if _, err := os.Stat(first.Path); err != nil {
		t.Fatal(err)
	}
	if _, err := downloader.Download(context.Background(), event); err != nil {
		t.Fatal(err)
	}
	if tokenCalls.Load() != 1 {
		t.Fatalf("token calls=%d want cached 1", tokenCalls.Load())
	}
	if fileCalls.Load() != 2 {
		t.Fatalf("file calls=%d", fileCalls.Load())
	}
}

func TestDingTalkImageDownloaderValidation(t *testing.T) {
	downloader := &DingTalkImageDownloader{}
	if _, err := downloader.Download(context.Background(), PrivateMessageEvent{}); err == nil {
		t.Fatal("missing download code should fail")
	}
	downloader.ClientID = "id"
	downloader.ClientSecret = "secret"
	if _, err := downloader.Download(context.Background(), PrivateMessageEvent{PictureDownloadCode: "code"}); err == nil {
		t.Fatal("missing robot code should fail")
	}
	downloader.RobotCode = "robot"
	if _, err := downloader.Download(context.Background(), PrivateMessageEvent{PictureDownloadCode: "code"}); err == nil {
		t.Fatal("missing token credentials client should fail or require network")
	}
}

func TestImageCopyRejectsOversizeAndNonImage(t *testing.T) {
	imageBytes, err := os.ReadFile("testdata/ocr-table.png")
	if err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(t.TempDir(), "source.png")
	if err := os.WriteFile(source, imageBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	image, err := copyImageFile(source, filepath.Join(t.TempDir(), "images"), int64(len(imageBytes)))
	if err != nil {
		t.Fatal(err)
	}
	if image.ContentType != "image/png" {
		t.Fatalf("content type=%s", image.ContentType)
	}
	if _, err := copyImageFile(source, filepath.Join(t.TempDir(), "images"), 10); err == nil {
		t.Fatal("oversize image should fail")
	}
	textPath := filepath.Join(t.TempDir(), "text.txt")
	if err := os.WriteFile(textPath, []byte("not an image"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := copyImageFile(textPath, filepath.Join(t.TempDir(), "images"), 1024); err == nil || !strings.Contains(err.Error(), "not a supported image") {
		t.Fatalf("non image err=%v", err)
	}
}

func TestCommandOCRProvider(t *testing.T) {
	document := ingressOCRDocument()
	raw, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	script := writeExecutable(t, "#!/bin/sh\ncat <<'JSON'\n"+string(raw)+"\nJSON\n")
	provider := CommandOCRProvider{Command: []string{script}}
	got, err := provider.Recognize(context.Background(), DownloadedImage{Path: "/tmp/image.png", SHA256: "abc", ContentType: "image/png"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Engine != document.Engine || len(got.Observations) != len(document.Observations) {
		t.Fatalf("document=%+v", got)
	}

	bad := writeExecutable(t, "#!/bin/sh\nprintf '{'\n")
	if _, err := (CommandOCRProvider{Command: []string{bad}}).Recognize(context.Background(), DownloadedImage{Path: "/tmp/image.png"}); err == nil || !strings.Contains(err.Error(), "invalid JSON") {
		t.Fatalf("bad JSON err=%v", err)
	}
	fail := writeExecutable(t, "#!/bin/sh\necho ocr-failed >&2\nexit 2\n")
	if _, err := (CommandOCRProvider{Command: []string{fail}}).Recognize(context.Background(), DownloadedImage{Path: "/tmp/image.png"}); err == nil || !strings.Contains(err.Error(), "ocr-failed") {
		t.Fatalf("failed OCR err=%v", err)
	}
	slow := writeExecutable(t, "#!/bin/sh\nsleep 2\n")
	if _, err := (CommandOCRProvider{Command: []string{slow}, Timeout: 10 * time.Millisecond}).Recognize(context.Background(), DownloadedImage{Path: "/tmp/image.png"}); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("timeout err=%v", err)
	}
	if _, err := (CommandOCRProvider{}).Recognize(context.Background(), DownloadedImage{}); err == nil {
		t.Fatal("empty command should fail")
	}
}

func TestAppleVisionOCRAndTableExtraction(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Apple Vision integration only runs on macOS")
	}
	if _, err := exec.LookPath("swift"); err != nil {
		t.Skip("swift is not installed")
	}
	script, err := filepath.Abs("../../scripts/business-attribution/apple_vision_ocr.swift")
	if err != nil {
		t.Fatal(err)
	}
	image, err := copyImageFile("testdata/ocr-table.png", filepath.Join(t.TempDir(), "images"), DefaultMaxImageBytes)
	if err != nil {
		t.Fatal(err)
	}
	document, err := (CommandOCRProvider{Command: []string{"swift", script}, Timeout: 30 * time.Second}).Recognize(context.Background(), image)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := ExtractTable(document, ingressTableSchema(), 2, .5)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].Partner != "江苏嘉玖信息科技有限公司" || rows[1].Partner != "浙江众成科技有限公司" {
		t.Fatalf("rows=%+v", rows)
	}
}

func writeExecutable(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "command.sh")
	if err := os.WriteFile(path, []byte(content), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}
