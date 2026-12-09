package businessattribution

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const defaultDingTalkAPIBase = "https://api.dingtalk.com"

type DingTalkImageDownloader struct {
	ClientID     string
	ClientSecret string
	RobotCode    string
	APIBase      string
	HTTPClient   *http.Client
	ImageDir     string
	MaxBytes     int64
	AllowHTTP    bool

	mutex       sync.Mutex
	accessToken string
	tokenExpiry time.Time
}

func (d *DingTalkImageDownloader) Download(ctx context.Context, event PrivateMessageEvent) (DownloadedImage, error) {
	downloadCode := strings.TrimSpace(event.PictureDownloadCode)
	if downloadCode == "" {
		return DownloadedImage{}, workflowError(CodeInvalidInput, "DingTalk picture_download_code is required")
	}
	robotCode := strings.TrimSpace(event.RobotCode)
	if robotCode == "" {
		robotCode = strings.TrimSpace(d.RobotCode)
	}
	if robotCode == "" {
		return DownloadedImage{}, workflowError(CodeInvalidInput, "DingTalk robot_code is required")
	}
	token, err := d.token(ctx)
	if err != nil {
		return DownloadedImage{}, err
	}
	base, err := d.apiBase()
	if err != nil {
		return DownloadedImage{}, err
	}
	requestBody, err := json.Marshal(map[string]string{
		"downloadCode": downloadCode,
		"robotCode":    robotCode,
	})
	if err != nil {
		return DownloadedImage{}, fmt.Errorf("encode DingTalk download request: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1.0/robot/messageFiles/download", bytes.NewReader(requestBody))
	if err != nil {
		return DownloadedImage{}, fmt.Errorf("create DingTalk download request: %w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	request.Header.Set("x-acs-dingtalk-access-token", token)
	response, err := d.httpClient().Do(request)
	if err != nil {
		return DownloadedImage{}, fmt.Errorf("request DingTalk image URL: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return DownloadedImage{}, workflowError(CodeInvalidInput, "DingTalk image URL request failed", fmt.Sprintf("http_status=%d", response.StatusCode))
	}
	var result struct {
		DownloadURL string `json:"downloadUrl"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&result); err != nil {
		return DownloadedImage{}, fmt.Errorf("decode DingTalk download response: %w", err)
	}
	downloadURL := strings.TrimSpace(result.DownloadURL)
	if downloadURL == "" {
		return DownloadedImage{}, workflowError(CodeInvalidInput, "DingTalk download response has no downloadUrl")
	}
	if err := d.validateDownloadURL(downloadURL); err != nil {
		return DownloadedImage{}, err
	}
	imageRequest, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return DownloadedImage{}, fmt.Errorf("create image download request: %w", err)
	}
	imageResponse, err := d.httpClient().Do(imageRequest)
	if err != nil {
		return DownloadedImage{}, fmt.Errorf("download DingTalk image: %w", err)
	}
	defer imageResponse.Body.Close()
	if imageResponse.StatusCode < 200 || imageResponse.StatusCode >= 300 {
		return DownloadedImage{}, workflowError(CodeInvalidInput, "DingTalk image download failed", fmt.Sprintf("http_status=%d", imageResponse.StatusCode))
	}
	maxBytes := d.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxImageBytes
	}
	data, err := readLimited(imageResponse.Body, maxBytes)
	if err != nil {
		return DownloadedImage{}, err
	}
	return storeImageBytes(data, d.ImageDir, maxBytes)
}

func (d *DingTalkImageDownloader) token(ctx context.Context) (string, error) {
	d.mutex.Lock()
	defer d.mutex.Unlock()
	if d.accessToken != "" && time.Now().Before(d.tokenExpiry.Add(-time.Minute)) {
		return d.accessToken, nil
	}
	if strings.TrimSpace(d.ClientID) == "" || strings.TrimSpace(d.ClientSecret) == "" {
		return "", workflowError(CodeInvalidInput, "DingTalk client ID and client secret are required")
	}
	base, err := d.apiBase()
	if err != nil {
		return "", err
	}
	body, err := json.Marshal(map[string]string{
		"appKey":    strings.TrimSpace(d.ClientID),
		"appSecret": strings.TrimSpace(d.ClientSecret),
	})
	if err != nil {
		return "", fmt.Errorf("encode DingTalk token request: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1.0/oauth2/accessToken", bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("create DingTalk token request: %w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	response, err := d.httpClient().Do(request)
	if err != nil {
		return "", fmt.Errorf("request DingTalk access token: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return "", workflowError(CodeInvalidInput, "DingTalk access token request failed", fmt.Sprintf("http_status=%d", response.StatusCode))
	}
	var result struct {
		AccessToken string `json:"accessToken"`
		ExpireIn    int64  `json:"expireIn"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&result); err != nil {
		return "", fmt.Errorf("decode DingTalk token response: %w", err)
	}
	if strings.TrimSpace(result.AccessToken) == "" {
		return "", workflowError(CodeInvalidInput, "DingTalk token response has no accessToken")
	}
	if result.ExpireIn <= 0 {
		result.ExpireIn = 7200
	}
	d.accessToken = result.AccessToken
	d.tokenExpiry = time.Now().Add(time.Duration(result.ExpireIn) * time.Second)
	return d.accessToken, nil
}

func (d *DingTalkImageDownloader) apiBase() (string, error) {
	base := strings.TrimSpace(d.APIBase)
	if base == "" {
		base = defaultDingTalkAPIBase
	}
	parsed, err := url.Parse(base)
	if err != nil || parsed.Host == "" {
		return "", workflowError(CodeInvalidInput, "invalid DingTalk API base URL", base)
	}
	if parsed.Scheme != "https" && !(d.AllowHTTP && parsed.Scheme == "http") {
		return "", workflowError(CodeInvalidInput, "DingTalk API base URL must use https")
	}
	return strings.TrimRight(base, "/"), nil
}

func (d *DingTalkImageDownloader) validateDownloadURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return workflowError(CodeInvalidInput, "invalid DingTalk download URL")
	}
	if parsed.Scheme != "https" && !(d.AllowHTTP && parsed.Scheme == "http") {
		return workflowError(CodeInvalidInput, "DingTalk download URL must use https")
	}
	return nil
}

func (d *DingTalkImageDownloader) httpClient() *http.Client {
	if d.HTTPClient != nil {
		return d.HTTPClient
	}
	return &http.Client{Timeout: 30 * time.Second}
}
