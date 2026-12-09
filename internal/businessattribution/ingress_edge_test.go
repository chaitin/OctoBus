package businessattribution

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestIngressConfigValidationAggregatesFailures(t *testing.T) {
	ingress := &PrivateBatchIngress{}
	_, err := ingress.Handle(context.Background(), PrivateMessageEvent{})
	if err == nil || ErrorCode(err) != CodeInvalidInput {
		t.Fatalf("config err=%v", err)
	}
	for _, want := range []string{
		"authorized sender id",
		"trigger TTL",
		"minimum OCR confidence",
		"group conversation id",
		"image downloader",
		"OCR provider",
		"OCR table schema",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("config err missing %q: %v", want, err)
		}
	}
}

func TestNormalizeEventValidation(t *testing.T) {
	for _, event := range []PrivateMessageEvent{
		{},
		{ConversationID: "c", SenderID: "s", MessageID: "m", MessageType: "unknown"},
	} {
		if err := normalizeEvent(&event, testNow, NewIngressState()); err == nil {
			t.Fatalf("event %+v should fail", event)
		}
	}
	event := PrivateMessageEvent{ConversationID: "c", SenderID: "s", MessageID: "m", MessageType: "text"}
	if err := normalizeEvent(&event, testNow, NewIngressState()); err != nil {
		t.Fatal(err)
	}
	if event.EventID != "m" || event.Ordinal != 1 || event.ReceivedAt.IsZero() {
		t.Fatalf("normalized=%+v", event)
	}
}

func TestExpiredTriggerCanBeReplacedByNewExactTrigger(t *testing.T) {
	ingress := testIngress(ingressOCRDocument())
	if _, err := ingress.Handle(context.Background(), ingressTextEvent("trigger-old", 1)); err != nil {
		t.Fatal(err)
	}
	newTrigger := ingressTextEvent("trigger-new", 2)
	newTrigger.ReceivedAt = testNow.Add(2 * time.Minute)
	result, err := ingress.Handle(context.Background(), newTrigger)
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != IngressArmed || result.Pending == nil || result.Pending.MessageID != "trigger-new" {
		t.Fatalf("result=%+v", result)
	}
}

func TestIngressDownloadAndOCRErrors(t *testing.T) {
	ingress := testIngress(ingressOCRDocument())
	ingress.Downloader = staticImageDownloader{err: errors.New("download failed")}
	_, _ = ingress.Handle(context.Background(), ingressTextEvent("download-error-trigger", 1))
	if _, err := ingress.Handle(context.Background(), ingressImageEvent("download-error-image", 2)); err == nil || !strings.Contains(err.Error(), "download failed") {
		t.Fatalf("download err=%v", err)
	}

	ingress = testIngress(ingressOCRDocument())
	ingress.OCR = staticOCR{err: errors.New("ocr failed")}
	_, _ = ingress.Handle(context.Background(), ingressTextEvent("ocr-error-trigger", 1))
	if _, err := ingress.Handle(context.Background(), ingressImageEvent("ocr-error-image", 2)); err == nil || !strings.Contains(err.Error(), "ocr failed") {
		t.Fatalf("ocr err=%v", err)
	}
}

func TestTableSchemaAndObservationValidation(t *testing.T) {
	schemas := []TableSchema{
		{Columns: []TableColumn{{Key: "seq", Header: ""}}},
		{Columns: []TableColumn{{Key: "unknown", Header: "未知"}}},
		{Columns: []TableColumn{{Key: "seq", Header: "序号"}, {Key: "seq", Header: "序号2"}, {Key: "region", Header: "区域"}, {Key: "project", Header: "项目"}, {Key: "partner", Header: "伙伴"}}},
	}
	for _, schema := range schemas {
		if err := validateTableSchema(schema); err == nil {
			t.Fatalf("schema %+v should fail", schema)
		}
	}

	badObservations := []OCRObservation{
		{Text: "", Confidence: .9, X: .1, Y: .1, Width: .1, Height: .1},
		{Text: "x", Confidence: 2, X: .1, Y: .1, Width: .1, Height: .1},
		{Text: "x", Confidence: .9, X: -.1, Y: .1, Width: .1, Height: .1},
		{Text: "x", Confidence: .9, X: .95, Y: .1, Width: .1, Height: .1},
	}
	for _, observation := range badObservations {
		if err := validateObservation(observation); err == nil {
			t.Fatalf("observation %+v should fail", observation)
		}
	}

	badSeq := ingressOCRDocument()
	for i := range badSeq.Observations {
		if badSeq.Observations[i].Text == "1" {
			badSeq.Observations[i].Text = "x"
		}
	}
	if _, err := ExtractTable(badSeq, ingressTableSchema(), 2, .9); err == nil || !strings.Contains(err.Error(), "invalid sequence") {
		t.Fatalf("invalid seq err=%v", err)
	}
}

func TestParseDingTalkPictureContentErrors(t *testing.T) {
	for _, raw := range []string{`"not-json"`, `{`, `{}`} {
		if _, err := parseDingTalkPictureContent(json.RawMessage(raw)); err == nil {
			t.Fatalf("raw %s should fail", raw)
		}
	}
	if _, err := parseDingTalkPictureContent(nil); err == nil {
		t.Fatal("nil content should fail")
	}
}

func TestCopyLocalImagePublicPath(t *testing.T) {
	image, err := CopyLocalImage("testdata/ocr-table.png", filepath.Join(t.TempDir(), "images"), DefaultMaxImageBytes)
	if err != nil {
		t.Fatal(err)
	}
	if image.SHA256 == "" || image.ContentType != "image/png" {
		t.Fatalf("image=%+v", image)
	}
}

func TestIngressStateNilSave(t *testing.T) {
	if err := SaveIngressState(filepath.Join(t.TempDir(), "state.json"), nil); err == nil {
		t.Fatal("nil ingress state should fail")
	}
}

func TestCLIIngestFailurePaths(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "app.json")
	ingress := filepath.Join(dir, "ingress.json")
	profile := filepath.Join(dir, "profile.json")
	event := filepath.Join(dir, "event.json")
	if err := os.WriteFile(profile, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runAttribution(t, "--state", state, "ingest", "--profile", profile, "--event", event); err == nil {
		t.Fatal("malformed profile should fail")
	}
	writeJSONForTest(t, profile, IngressProfile{
		IngressConfig: IngressConfig{
			AuthorizedSenderIDs:  []string{"wang-id"},
			GroupConversationID:  "group",
			TriggerTTLSeconds:    60,
			MinimumOCRConfidence: .9,
		},
		Table:        ingressTableSchema(),
		OCRCommand:   []string{"unused"},
		ImageDir:     filepath.Join(dir, "images"),
		BatchProfile: BatchProfile{},
	})
	if _, err := runAttribution(t, "--state", state, "ingest", "--profile", profile, "--event", filepath.Join(dir, "missing.json")); err == nil {
		t.Fatal("missing event should fail")
	}
	writeJSONForTest(t, event, ingressTextEvent("cli-validation-trigger", 1))
	if _, err := runAttribution(t, "--state", state, "ingest", "--profile", profile, "--ingress-state", ingress, "--event", event); err != nil {
		t.Fatal(err)
	}
	next := filepath.Join(dir, "next.json")
	nextEvent := ingressTextEvent("cli-validation-next", 2)
	nextEvent.Text = "not the trigger"
	writeJSONForTest(t, next, nextEvent)
	if _, err := runAttribution(t, "--state", state, "ingest", "--profile", profile, "--ingress-state", ingress, "--event", next); err == nil || ErrorCode(err) != CodeIngressRejected {
		t.Fatalf("rejected event err=%v", err)
	}
}

func TestDingTalkDownloaderURLValidationAndTokenErrors(t *testing.T) {
	downloader := &DingTalkImageDownloader{}
	if base, err := downloader.apiBase(); err != nil || base != defaultDingTalkAPIBase {
		t.Fatalf("default base=%q err=%v", base, err)
	}
	downloader.APIBase = "not a url"
	if _, err := downloader.apiBase(); err == nil {
		t.Fatal("invalid base should fail")
	}
	downloader.APIBase = "http://example.com"
	if _, err := downloader.apiBase(); err == nil {
		t.Fatal("http base should fail by default")
	}
	downloader.AllowHTTP = true
	if _, err := downloader.apiBase(); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{"", "not a url", "ftp://example.com/file"} {
		if err := downloader.validateDownloadURL(raw); err == nil {
			t.Fatalf("url %q should fail", raw)
		}
	}
	if err := downloader.validateDownloadURL("http://example.com/file"); err != nil {
		t.Fatal(err)
	}
	if err := downloader.validateDownloadURL("https://example.com/file"); err != nil {
		t.Fatal(err)
	}

	badStatusServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no", http.StatusBadGateway)
	}))
	defer badStatusServer.Close()
	downloader = &DingTalkImageDownloader{APIBase: badStatusServer.URL, AllowHTTP: true, HTTPClient: badStatusServer.Client(), ClientID: "id", ClientSecret: "secret"}
	if _, err := downloader.token(context.Background()); err == nil {
		t.Fatal("token non-2xx should fail")
	}

	emptyTokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"expireIn": 3600})
	}))
	defer emptyTokenServer.Close()
	downloader = &DingTalkImageDownloader{APIBase: emptyTokenServer.URL, AllowHTTP: true, HTTPClient: emptyTokenServer.Client(), ClientID: "id", ClientSecret: "secret"}
	if _, err := downloader.token(context.Background()); err == nil {
		t.Fatal("empty token should fail")
	}

	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"accessToken": "token", "expireIn": 3600})
	}))
	defer tokenServer.Close()
	downloader = &DingTalkImageDownloader{APIBase: tokenServer.URL, AllowHTTP: true, HTTPClient: tokenServer.Client(), ClientID: "id", ClientSecret: "secret"}
	if token, err := downloader.token(context.Background()); err != nil || token != "token" {
		t.Fatalf("token=%q err=%v", token, err)
	}
}

func TestDingTalkDownloadResponseErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1.0/oauth2/accessToken":
			_ = json.NewEncoder(w).Encode(map[string]any{"accessToken": "token", "expireIn": 3600})
		case "/v1.0/robot/messageFiles/download":
			_ = json.NewEncoder(w).Encode(map[string]string{"downloadUrl": "ftp://example.com/image"})
		}
	}))
	defer server.Close()
	downloader := &DingTalkImageDownloader{
		ClientID: "id", ClientSecret: "secret", RobotCode: "robot",
		APIBase: server.URL, AllowHTTP: true, HTTPClient: server.Client(), ImageDir: t.TempDir(),
	}
	if _, err := downloader.Download(context.Background(), PrivateMessageEvent{PictureDownloadCode: "code"}); err == nil || !strings.Contains(err.Error(), "must use https") {
		t.Fatalf("download URL err=%v", err)
	}
}

func TestLoadIngressStateMalformedAndDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadIngressState(path); err == nil {
		t.Fatal("malformed state should fail")
	}
	if err := os.WriteFile(path, []byte(`{"schema_version":1,"pending":null,"last_ordinal":null,"handled_event_ids":null}`), 0o600); err != nil {
		t.Fatal(err)
	}
	state, err := LoadIngressState(path)
	if err != nil {
		t.Fatal(err)
	}
	if state.Pending == nil || state.LastOrdinal == nil || state.HandledEventIDs == nil {
		t.Fatalf("defaults missing: %+v", state)
	}
}

func TestTriggerCountRejectsZero(t *testing.T) {
	if _, ok := triggerCount("束箭师傅好，当前有【0】个万众订单未确认业绩归属销售，麻烦方便的时候确认一下，明细见下图"); ok {
		t.Fatal("zero trigger count should fail")
	}
}

func TestOCRCommandNoEngineAndLargeOutput(t *testing.T) {
	noEngine := writeExecutable(t, "#!/bin/sh\nprintf '{\"observations\":[]}'\n")
	if _, err := (CommandOCRProvider{Command: []string{noEngine}}).Recognize(context.Background(), DownloadedImage{Path: "/tmp/image"}); err == nil || !strings.Contains(err.Error(), "no engine") {
		t.Fatalf("no engine err=%v", err)
	}
	large := writeExecutable(t, "#!/bin/sh\nhead -c 4200000 /dev/zero | tr '\\0' x\n")
	if _, err := (CommandOCRProvider{Command: []string{large}}).Recognize(context.Background(), DownloadedImage{Path: "/tmp/image"}); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("large output err=%v", err)
	}
}

func TestImageStorageFailureBranches(t *testing.T) {
	if _, err := copyImageFile("", t.TempDir(), 1024); err == nil {
		t.Fatal("empty local path should fail")
	}
	if _, err := copyImageFile(filepath.Join(t.TempDir(), "missing.png"), t.TempDir(), 1024); err == nil {
		t.Fatal("missing local path should fail")
	}
	parentFile := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(parentFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	imageBytes, err := os.ReadFile("testdata/ocr-table.png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := storeImageBytes(imageBytes, filepath.Join(parentFile, "images"), DefaultMaxImageBytes); err == nil {
		t.Fatal("image directory under file should fail")
	}
}

func TestAssemblerAdditionalValidation(t *testing.T) {
	resolver := StaticSuggestionResolver{Rules: []SalesSuggestionRule{{
		Partner: "伙伴", Project: "项目", Sales: "销售", Source: "readonly", Evidence: "e",
	}}}
	if _, err := AssembleImportInput(context.Background(), BatchDraft{}, BatchProfile{}, resolver); err == nil {
		t.Fatal("empty draft should fail")
	}
	draft := BatchDraft{BatchID: "b", ExpectedRows: 1, Rows: []OCRFieldRow{{Seq: 1, Partner: "伙伴", Project: "项目"}}}
	if _, err := AssembleImportInput(context.Background(), draft, BatchProfile{}, nil); err == nil {
		t.Fatal("nil resolver should fail")
	}
	if _, err := (StaticSuggestionResolver{Rules: []SalesSuggestionRule{{Partner: "伙伴", Project: "项目"}}}).Resolve(context.Background(), draft.Rows[0]); err == nil {
		t.Fatal("incomplete suggestion should fail")
	}
}

func TestExtractTableEmptyInputsAndWrongName(t *testing.T) {
	if _, err := ExtractTable(OCRDocument{Engine: "ocr"}, ingressTableSchema(), 2, .9); err == nil {
		t.Fatal("no observations should fail")
	}
	if _, err := ExtractTable(ingressOCRDocument(), ingressTableSchema(), 0, .9); err == nil {
		t.Fatal("zero expected rows should fail")
	}
	ingress := testIngress(ingressOCRDocument())
	event := ingressTextEvent("wrong-name", 1)
	event.SenderName = "其他"
	result, err := ingress.Handle(context.Background(), event)
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != IngressIgnored {
		t.Fatalf("wrong name outcome=%s", result.Outcome)
	}
}
