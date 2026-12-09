package businessattribution

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAttributionCLIIngestPrivateTriggerAndImage(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "app-state.json")
	ingressPath := filepath.Join(dir, "ingress-state.json")
	profilePath := filepath.Join(dir, "profile.json")
	triggerPath := filepath.Join(dir, "trigger.json")
	imageEventPath := filepath.Join(dir, "image-event.json")

	documentRaw, err := json.Marshal(ingressOCRDocument())
	if err != nil {
		t.Fatal(err)
	}
	ocrScript := writeExecutable(t, "#!/bin/sh\ncat <<'JSON'\n"+string(documentRaw)+"\nJSON\n")
	profile := IngressProfile{
		IngressConfig: IngressConfig{
			AuthorizedSenderIDs:              []string{"wang-id"},
			AuthorizedPrivateConversationIDs: []string{"private-wang"},
			GroupConversationID:              "group-attribution",
			TriggerTTLSeconds:                60,
			MinimumOCRConfidence:             .90,
		},
		Table:         ingressTableSchema(),
		OCRCommand:    []string{ocrScript},
		ImageDir:      filepath.Join(dir, "images"),
		MaxImageBytes: 1 << 20,
		BatchProfile: BatchProfile{
			PartnerMaster: []PartnerMasterEntry{
				{FullName: "江苏嘉玖信息科技有限公司", Manager: "程健"},
				{FullName: "浙江众成科技有限公司", Manager: "郑珺"},
			},
			People: []Person{{Name: "程健", DingTalkID: "id-cheng"}, {Name: "郑珺", DingTalkID: "id-zheng"}},
		},
		SalesSuggestions: []SalesSuggestionRule{
			{Partner: "江苏嘉玖信息科技有限公司", Project: "渗透检查", Sales: "孙奇", Source: "wanzhong_readonly", Evidence: "order-1"},
			{Partner: "浙江众成科技有限公司", Project: "无锋AI测试", Sales: "程弯", Source: "wanzhong_readonly", Evidence: "order-2"},
		},
	}
	writeJSONForTest(t, profilePath, profile)
	writeJSONForTest(t, triggerPath, ingressTextEvent("cli-trigger", 1))
	writeJSONForTest(t, imageEventPath, ingressImageEvent("cli-image", 2))
	imagePath, err := filepath.Abs("testdata/ocr-table.png")
	if err != nil {
		t.Fatal(err)
	}
	base := []string{
		"--state", statePath,
		"--now", "2026-12-09T01:00:00Z",
		"ingest",
		"--profile", profilePath,
		"--ingress-state", ingressPath,
	}
	out, err := runAttribution(t, append(base, "--json", "--event", triggerPath)...)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `"outcome": "armed"`) {
		t.Fatalf("trigger output=%s", out)
	}
	out, err = runAttribution(t, append(base, "--json", "--event", imageEventPath, "--image", imagePath)...)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `"outcome": "image_accepted"`) || !strings.Contains(out, `"batch"`) {
		t.Fatalf("image output=%s", out)
	}
	state, err := LoadState(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Batches) != 1 {
		t.Fatalf("batches=%+v", state.Batches)
	}
	for _, batch := range state.Batches {
		if len(batch.Rows) != 2 || batch.Source.ImageMessageID != "cli-image" || batch.OCR.Engine != "fixture-vision" {
			t.Fatalf("batch=%+v", batch)
		}
		if batch.Rows[0].Owner != "程健" || batch.Rows[1].Owner != "郑珺" {
			t.Fatalf("owners=%+v", batch.Rows)
		}
	}
}

func TestAttributionCLIIngestRawDingTalkEvents(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "app-state.json")
	ingressPath := filepath.Join(dir, "ingress-state.json")
	profilePath := filepath.Join(dir, "profile.json")
	triggerPath := filepath.Join(dir, "trigger-raw.json")
	imageEventPath := filepath.Join(dir, "image-raw.json")
	documentRaw, err := json.Marshal(ingressOCRDocument())
	if err != nil {
		t.Fatal(err)
	}
	ocrScript := writeExecutable(t, "#!/bin/sh\ncat <<'JSON'\n"+string(documentRaw)+"\nJSON\n")
	profile := IngressProfile{
		IngressConfig: IngressConfig{
			AuthorizedSenderIDs:  []string{"wang-id"},
			GroupConversationID:  "group-attribution",
			TriggerTTLSeconds:    60,
			MinimumOCRConfidence: .90,
		},
		Table:         ingressTableSchema(),
		OCRCommand:    []string{ocrScript},
		ImageDir:      filepath.Join(dir, "images"),
		MaxImageBytes: 1 << 20,
		BatchProfile: BatchProfile{
			PartnerMaster: []PartnerMasterEntry{
				{FullName: "江苏嘉玖信息科技有限公司", Manager: "程健"},
				{FullName: "浙江众成科技有限公司", Manager: "郑珺"},
			},
		},
		SalesSuggestions: []SalesSuggestionRule{
			{Partner: "江苏嘉玖信息科技有限公司", Project: "渗透检查", Sales: "孙奇", Source: "wanzhong_readonly", Evidence: "order-1"},
			{Partner: "浙江众成科技有限公司", Project: "无锋AI测试", Sales: "程弯", Source: "wanzhong_readonly", Evidence: "order-2"},
		},
	}
	writeJSONForTest(t, profilePath, profile)
	triggerRaw := []byte(`{
		"msgtype":"text","msgId":"raw-trigger","conversationId":"private-wang","conversationType":"1",
		"senderStaffId":"wang-id","senderNick":"王珺梅",
		"text":{"content":"束箭师傅好，当前有【2】个万众订单未确认业绩归属销售，麻烦方便的时候确认一下，明细见下图"},
		"robotCode":"robot-code","createAt":1796800000000
	}`)
	imageRaw := []byte(`{
		"msgtype":"picture","msgId":"raw-image","conversationId":"private-wang","conversationType":"1",
		"senderStaffId":"wang-id","senderNick":"王珺梅",
		"content":"{\"downloadCode\":\"download-code\"}",
		"robotCode":"robot-code","createAt":1796800002000
	}`)
	if err := os.WriteFile(triggerPath, triggerRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(imageEventPath, imageRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	imagePath, err := filepath.Abs("testdata/ocr-table.png")
	if err != nil {
		t.Fatal(err)
	}
	base := []string{"--state", statePath, "--now", "2026-12-09T07:06:40Z", "ingest", "--profile", profilePath, "--ingress-state", ingressPath}
	if out, err := runAttribution(t, append(base, "--dingtalk-raw", triggerPath)...); err != nil || !strings.Contains(out, "armed") {
		t.Fatalf("raw trigger out=%s err=%v", out, err)
	}
	ingressState, loadErr := LoadIngressState(ingressPath)
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	if len(ingressState.Pending) != 1 {
		t.Fatalf("pending after trigger=%+v", ingressState.Pending)
	}
	out, err := runAttribution(t, append(base, "--json", "--dingtalk-raw", imageEventPath, "--image", imagePath)...)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `"image_accepted"`) {
		t.Fatalf("raw image output=%s", out)
	}
}

func TestAttributionCLIIngestRejectsUnrelatedImage(t *testing.T) {
	dir := t.TempDir()
	profilePath := filepath.Join(dir, "profile.json")
	profile := IngressProfile{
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
	}
	writeJSONForTest(t, profilePath, profile)
	imageEventPath := filepath.Join(dir, "image.json")
	writeJSONForTest(t, imageEventPath, ingressImageEvent("stray", 1))
	imagePath, err := filepath.Abs("testdata/ocr-table.png")
	if err != nil {
		t.Fatal(err)
	}
	out, err := runAttribution(t,
		"--state", filepath.Join(dir, "app.json"),
		"ingest", "--profile", profilePath,
		"--ingress-state", filepath.Join(dir, "ingress.json"),
		"--event", imageEventPath,
		"--image", imagePath,
	)
	if err != nil {
		t.Fatalf("unrelated image should be ignored, err=%v out=%s", err, out)
	}
	if !strings.Contains(out, "ignored") {
		t.Fatalf("output=%s", out)
	}
}

func writeJSONForTest(t *testing.T, path string, value any) {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestIngressEventTimeOrder(t *testing.T) {
	now := time.Date(2026, 12, 9, 1, 0, 0, 0, time.UTC)
	event := ingressTextEvent("time", 1)
	event.ReceivedAt = now
	if event.ReceivedAt.After(now.Add(time.Second)) {
		t.Fatal("unexpected time")
	}
}
