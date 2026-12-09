package businessattribution

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type staticImageDownloader struct {
	image DownloadedImage
	err   error
}

func (d staticImageDownloader) Download(context.Context, PrivateMessageEvent) (DownloadedImage, error) {
	return d.image, d.err
}

type staticOCR struct {
	document OCRDocument
	err      error
}

func (o staticOCR) Recognize(context.Context, DownloadedImage) (OCRDocument, error) {
	return o.document, o.err
}

func ingressTableSchema() TableSchema {
	return TableSchema{Columns: []TableColumn{
		{Key: "seq", Header: "序号"},
		{Key: "region", Header: "区域"},
		{Key: "project", Header: "项目"},
		{Key: "partner", Header: "伙伴"},
	}}
}

func ingressOCRDocument() OCRDocument {
	return OCRDocument{
		Engine: "fixture-vision",
		Observations: []OCRObservation{
			{Text: "订单明细", Confidence: .99, X: .30, Y: .94, Width: .10, Height: .04},
			{Text: "序号", Confidence: .99, X: .05, Y: .80, Width: .05, Height: .04},
			{Text: "区域", Confidence: .99, X: .20, Y: .80, Width: .08, Height: .04},
			{Text: "项目", Confidence: .99, X: .40, Y: .80, Width: .08, Height: .04},
			{Text: "伙伴", Confidence: .99, X: .70, Y: .80, Width: .12, Height: .04},
			{Text: "1", Confidence: .99, X: .05, Y: .55, Width: .03, Height: .04},
			{Text: "江苏", Confidence: .98, X: .20, Y: .55, Width: .08, Height: .04},
			{Text: "渗透检查", Confidence: .97, X: .40, Y: .55, Width: .10, Height: .04},
			{Text: "江苏嘉玖信息科技有限公司", Confidence: .96, X: .70, Y: .55, Width: .20, Height: .04},
			{Text: "2", Confidence: .99, X: .05, Y: .35, Width: .03, Height: .04},
			{Text: "浙江", Confidence: .98, X: .20, Y: .35, Width: .08, Height: .04},
			{Text: "无锋AI测试", Confidence: .97, X: .40, Y: .35, Width: .12, Height: .04},
			{Text: "浙江众成科技有限公司", Confidence: .96, X: .70, Y: .35, Width: .20, Height: .04},
		},
	}
}

func testIngress(ocr OCRDocument) *PrivateBatchIngress {
	return &PrivateBatchIngress{
		Config: IngressConfig{
			AuthorizedSenderIDs:              []string{"wang-id"},
			AuthorizedPrivateConversationIDs: []string{"private-wang"},
			GroupConversationID:              "group-attribution",
			TriggerTTL:                       time.Minute,
			MinimumOCRConfidence:             .90,
		},
		State: NewIngressState(),
		Downloader: staticImageDownloader{image: DownloadedImage{
			Path: "/private/image.png", SHA256: strings.Repeat("a", 64), ContentType: "image/png", Size: 100, Ref: "sha256:" + strings.Repeat("a", 64),
		}},
		OCR:   staticOCR{document: ocr},
		Table: ingressTableSchema(),
		Now:   func() time.Time { return testNow },
	}
}

func ingressTextEvent(messageID string, ordinal int64) PrivateMessageEvent {
	return PrivateMessageEvent{
		EventID:        messageID,
		Provider:       "dingtalk-stream",
		ConversationID: "private-wang",
		Private:        true,
		SenderID:       "wang-id",
		SenderName:     WangJiumeiName,
		MessageID:      messageID,
		Ordinal:        ordinal,
		MessageType:    "text",
		Text:           "束箭师傅好，当前有【2】个万众订单未确认业绩归属销售，麻烦方便的时候确认一下，明细见下图",
		ReceivedAt:     testNow,
	}
}

func ingressImageEvent(messageID string, ordinal int64) PrivateMessageEvent {
	return PrivateMessageEvent{
		EventID:             messageID,
		Provider:            "dingtalk-stream",
		ConversationID:      "private-wang",
		Private:             true,
		SenderID:            "wang-id",
		SenderName:          WangJiumeiName,
		MessageID:           messageID,
		Ordinal:             ordinal,
		MessageType:         "picture",
		PictureDownloadCode: "fixture-download-code",
		ReceivedAt:          testNow.Add(2 * time.Second),
	}
}

func TestPrivateIngressArmsOnlyExactAuthorizedPrivateTrigger(t *testing.T) {
	ingress := testIngress(ingressOCRDocument())
	event := ingressTextEvent("trigger-1", 1)
	event.SenderID = "other"
	result, err := ingress.Handle(context.Background(), event)
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != IngressIgnored {
		t.Fatalf("unauthorized outcome=%s", result.Outcome)
	}

	event = ingressTextEvent("trigger-2", 2)
	event.Private = false
	result, err = ingress.Handle(context.Background(), event)
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != IngressIgnored {
		t.Fatalf("group outcome=%s", result.Outcome)
	}

	event = ingressTextEvent("trigger-3", 3)
	event.Text = "看一下截图"
	result, err = ingress.Handle(context.Background(), event)
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != IngressIgnored {
		t.Fatalf("unmatched trigger outcome=%s", result.Outcome)
	}

	result, err = ingress.Handle(context.Background(), ingressTextEvent("trigger-4", 4))
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != IngressArmed || result.Pending == nil || result.Pending.ExpectedRows != 2 {
		t.Fatalf("armed result=%+v", result)
	}
}

func TestPrivateIngressAcceptsOnlyImmediatelyFollowingImage(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		ingress := testIngress(ingressOCRDocument())
		if _, err := ingress.Handle(context.Background(), ingressTextEvent("trigger", 10)); err != nil {
			t.Fatal(err)
		}
		result, err := ingress.Handle(context.Background(), ingressImageEvent("image", 11))
		if err != nil {
			t.Fatal(err)
		}
		if result.Outcome != IngressImageAccepted || result.BatchDraft == nil {
			t.Fatalf("result=%+v", result)
		}
		draft := result.BatchDraft
		if draft.Source.TriggerMessageID != "trigger" || draft.Source.ImageMessageID != "image" || draft.Source.ImageSequence != 11 {
			t.Fatalf("source=%+v", draft.Source)
		}
		if len(draft.Rows) != 2 || draft.Rows[0].Seq != 1 || draft.Rows[1].Seq != 2 {
			t.Fatalf("rows=%+v", draft.Rows)
		}
		if len(ingress.State.Pending) != 0 {
			t.Fatalf("pending not cleared: %+v", ingress.State.Pending)
		}
	})

	t.Run("unrelated text breaks adjacency", func(t *testing.T) {
		ingress := testIngress(ingressOCRDocument())
		_, _ = ingress.Handle(context.Background(), ingressTextEvent("trigger", 20))
		next := ingressTextEvent("other-message", 21)
		next.Text = "稍等"
		result, err := ingress.Handle(context.Background(), next)
		if err != nil {
			t.Fatal(err)
		}
		if result.Outcome != IngressRejected || len(ingress.State.Pending) != 0 {
			t.Fatalf("result=%+v pending=%+v", result, ingress.State.Pending)
		}
	})

	t.Run("different sender rejected", func(t *testing.T) {
		ingress := testIngress(ingressOCRDocument())
		_, _ = ingress.Handle(context.Background(), ingressTextEvent("trigger", 30))
		image := ingressImageEvent("image", 31)
		image.SenderID = "other"
		result, err := ingress.Handle(context.Background(), image)
		if err != nil {
			t.Fatal(err)
		}
		if result.Outcome != IngressRejected {
			t.Fatalf("result=%+v", result)
		}
	})

	t.Run("wrong ordinal rejected", func(t *testing.T) {
		ingress := testIngress(ingressOCRDocument())
		_, _ = ingress.Handle(context.Background(), ingressTextEvent("trigger", 40))
		result, err := ingress.Handle(context.Background(), ingressImageEvent("image", 42))
		if err != nil {
			t.Fatal(err)
		}
		if result.Outcome != IngressRejected {
			t.Fatalf("result=%+v", result)
		}
	})

	t.Run("expired rejected", func(t *testing.T) {
		ingress := testIngress(ingressOCRDocument())
		_, _ = ingress.Handle(context.Background(), ingressTextEvent("trigger", 50))
		image := ingressImageEvent("image", 51)
		image.ReceivedAt = testNow.Add(2 * time.Minute)
		result, err := ingress.Handle(context.Background(), image)
		if err != nil {
			t.Fatal(err)
		}
		if result.Outcome != IngressRejected {
			t.Fatalf("result=%+v", result)
		}
	})

	t.Run("unrelated image ignored without trigger", func(t *testing.T) {
		ingress := testIngress(ingressOCRDocument())
		result, err := ingress.Handle(context.Background(), ingressImageEvent("stray-image", 1))
		if err != nil {
			t.Fatal(err)
		}
		if result.Outcome != IngressIgnored {
			t.Fatalf("result=%+v", result)
		}
	})
}

func TestPrivateIngressDuplicateTriggerDoesNotConsumePending(t *testing.T) {
	ingress := testIngress(ingressOCRDocument())
	trigger := ingressTextEvent("trigger-dup", 1)
	if _, err := ingress.Handle(context.Background(), trigger); err != nil {
		t.Fatal(err)
	}
	result, err := ingress.Handle(context.Background(), trigger)
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != IngressIgnored || result.Reason != "duplicate event" {
		t.Fatalf("duplicate result=%+v", result)
	}
	if len(ingress.State.Pending) != 1 {
		t.Fatal("duplicate trigger cleared pending state")
	}
	if result, err := ingress.Handle(context.Background(), ingressImageEvent("image-after-dup", 2)); err != nil || result.Outcome != IngressImageAccepted {
		t.Fatalf("image result=%+v err=%v", result, err)
	}
}

func TestExtractTableValidation(t *testing.T) {
	if rows, err := ExtractTable(ingressOCRDocument(), ingressTableSchema(), 2, .9); err != nil || len(rows) != 2 {
		t.Fatalf("valid extract rows=%+v err=%v", rows, err)
	}
	tests := []struct {
		name   string
		doc    OCRDocument
		schema TableSchema
		rows   int
		min    float64
		want   string
	}{
		{name: "no engine", doc: OCRDocument{}, schema: ingressTableSchema(), rows: 2, min: .9, want: "engine name"},
		{name: "unknown fields", doc: OCRDocument{Engine: "ocr", UnknownFields: []string{"订单号"}}, schema: ingressTableSchema(), rows: 2, min: .9, want: "unknown fields"},
		{name: "bad schema", doc: ingressOCRDocument(), schema: TableSchema{}, rows: 2, min: .9, want: "table schema"},
		{name: "missing header", doc: withoutObservation(ingressOCRDocument(), "伙伴"), schema: ingressTableSchema(), rows: 2, min: .9, want: "header incomplete"},
		{name: "unsupported header", doc: appendObservation(ingressOCRDocument(), OCRObservation{Text: "订单号", Confidence: .99, X: .85, Y: .80, Width: .08, Height: .04}), schema: ingressTableSchema(), rows: 2, min: .9, want: "unsupported header"},
		{name: "row count", doc: ingressOCRDocument(), schema: ingressTableSchema(), rows: 3, min: .9, want: "row count mismatch"},
		{name: "low confidence", doc: ingressOCRDocument(), schema: ingressTableSchema(), rows: 2, min: .995, want: "confidence"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ExtractTable(tc.doc, tc.schema, tc.rows, tc.min)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err=%v want %q", err, tc.want)
			}
		})
	}

	missingCell := ingressOCRDocument()
	for i := range missingCell.Observations {
		if missingCell.Observations[i].Text == "江苏" {
			missingCell.Observations = append(missingCell.Observations[:i], missingCell.Observations[i+1:]...)
			break
		}
	}
	if _, err := ExtractTable(missingCell, ingressTableSchema(), 2, .9); err == nil || !strings.Contains(err.Error(), "incomplete") {
		t.Fatalf("missing cell err=%v", err)
	}

	duplicate := ingressOCRDocument()
	for i := range duplicate.Observations {
		if duplicate.Observations[i].Text == "2" {
			duplicate.Observations[i].Text = "1"
		}
	}
	if _, err := ExtractTable(duplicate, ingressTableSchema(), 2, .9); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("duplicate err=%v", err)
	}
}

func withoutObservation(doc OCRDocument, text string) OCRDocument {
	for i := range doc.Observations {
		if doc.Observations[i].Text == text {
			doc.Observations = append(doc.Observations[:i], doc.Observations[i+1:]...)
			break
		}
	}
	return doc
}

func appendObservation(doc OCRDocument, observation OCRObservation) OCRDocument {
	doc.Observations = append(doc.Observations, observation)
	return doc
}

func TestParseDingTalkPrivateEvent(t *testing.T) {
	textRaw := []byte(`{
		"msgtype":"text",
		"msgId":"msg-1",
		"conversationId":"private-1",
		"conversationType":"1",
		"senderStaffId":"wang-id",
		"senderNick":"王珺梅",
		"text":{"content":"hello"},
		"robotCode":"robot-1",
		"createAt":1796800000000
	}`)
	event, err := ParseDingTalkPrivateEvent(textRaw, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if !event.Private || event.SenderID != "wang-id" || event.Text != "hello" || event.MessageType != "text" {
		t.Fatalf("text event=%+v", event)
	}

	pictureRaw := []byte(`{
		"msgtype":"picture",
		"msgId":"msg-2",
		"conversationId":"private-1",
		"conversationType":"1",
		"senderStaffId":"wang-id",
		"senderNick":"王珺梅",
		"content":"{\"downloadCode\":\"download-1\",\"pictureDownloadCode\":\"picture-1\"}"
	}`)
	event, err = ParseDingTalkPrivateEvent(pictureRaw, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if event.PictureDownloadCode != "download-1" || event.MessageType != "picture" {
		t.Fatalf("picture event=%+v", event)
	}

	groupRaw := []byte(`{"msgtype":"text","msgId":"m","conversationId":"g","conversationType":"2","senderStaffId":"u","text":{"content":"hello"}}`)
	event, err = ParseDingTalkPrivateEvent(groupRaw, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if event.Private {
		t.Fatal("group event marked private")
	}
	if _, err := ParseDingTalkPrivateEvent([]byte(`{"msgtype":"picture","content":{}}`), testNow); err == nil {
		t.Fatal("empty picture content should fail")
	}
}

func TestAssembleImportInputWithReadOnlySuggestions(t *testing.T) {
	ingress := testIngress(ingressOCRDocument())
	_, _ = ingress.Handle(context.Background(), ingressTextEvent("trigger-assemble", 1))
	result, err := ingress.Handle(context.Background(), ingressImageEvent("image-assemble", 2))
	if err != nil {
		t.Fatal(err)
	}
	profile := BatchProfile{
		PartnerMaster: []PartnerMasterEntry{
			{FullName: "江苏嘉玖信息科技有限公司", Manager: "程健"},
			{FullName: "浙江众成科技有限公司", Manager: "郑珺"},
		},
		People: []Person{{Name: "程健", DingTalkID: "id-cheng"}, {Name: "郑珺", DingTalkID: "id-zheng"}},
	}
	rules := []SalesSuggestionRule{
		{Partner: "江苏嘉玖信息科技有限公司", Project: "渗透检查", Sales: "孙奇", Source: "wanzhong_readonly", Evidence: "order-1"},
		{Partner: "浙江众成科技有限公司", Project: "无锋AI测试", Sales: "程弯", Source: "wanzhong_readonly", Evidence: "order-2"},
	}
	input, err := AssembleImportInput(context.Background(), *result.BatchDraft, profile, StaticSuggestionResolver{Rules: rules})
	if err != nil {
		t.Fatal(err)
	}
	if len(input.OCR.Rows) != 2 || input.OCR.Rows[0].SuggestedSales != "孙奇" || input.Source.ImageMessageID != "image-assemble" {
		t.Fatalf("input=%+v", input)
	}
	engine := newTestEngine()
	batch, err := engine.ImportBatch(input)
	if err != nil {
		t.Fatal(err)
	}
	if len(batch.Rows) != 2 || batch.Rows[0].Owner != "程健" || batch.Rows[1].Owner != "郑珺" {
		t.Fatalf("batch rows=%+v", batch.Rows)
	}

	if _, err := AssembleImportInput(context.Background(), *result.BatchDraft, profile, StaticSuggestionResolver{}); err == nil || !strings.Contains(err.Error(), "no read-only sales suggestion") {
		t.Fatalf("missing suggestion err=%v", err)
	}
	conflicting := append(rules, SalesSuggestionRule{Partner: "江苏嘉玖信息科技有限公司", Project: "渗透检查", Sales: "其他销售", Source: "wanzhong_readonly", Evidence: "order-x"})
	if _, err := AssembleImportInput(context.Background(), *result.BatchDraft, profile, StaticSuggestionResolver{Rules: conflicting}); err == nil || !strings.Contains(err.Error(), "conflicting") {
		t.Fatalf("conflict err=%v", err)
	}
	draft := *result.BatchDraft
	draft.UnknownFields = []string{"未知列"}
	if _, err := AssembleImportInput(context.Background(), draft, profile, StaticSuggestionResolver{Rules: rules}); err == nil || !strings.Contains(err.Error(), "unknown fields") {
		t.Fatalf("unknown err=%v", err)
	}
}

func TestIngressStateSaveLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ingress", "state.json")
	state := NewIngressState()
	state.Pending["private"] = PendingTrigger{ConversationID: "private", MessageID: "m", ExpectedRows: 2, ArmedAt: testNow}
	state.LastOrdinal["private"] = 10
	if err := SaveIngressState(path, state); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadIngressState(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Pending["private"].ExpectedRows != 2 || loaded.LastOrdinal["private"] != 10 {
		t.Fatalf("loaded=%+v", loaded)
	}
	bad := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(bad, []byte(`{"schema_version":99}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadIngressState(bad); err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Fatalf("bad schema err=%v", err)
	}
}

func TestIngressProfileJSONShape(t *testing.T) {
	raw, err := json.Marshal(IngressProfile{
		IngressConfig: IngressConfig{
			AuthorizedSenderIDs:              []string{"id"},
			AuthorizedPrivateConversationIDs: []string{"private"},
			GroupConversationID:              "group",
			TriggerTTLSeconds:                60,
			MinimumOCRConfidence:             .9,
		},
		Table:        ingressTableSchema(),
		OCRCommand:   []string{"ocr"},
		ImageDir:     "images",
		BatchProfile: BatchProfile{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"trigger_ttl_seconds":60`) || strings.Contains(string(raw), `"trigger_ttl"`) {
		t.Fatalf("profile JSON=%s", raw)
	}
}
