package businessattribution

import (
	"encoding/json"
	"os"
	"testing"
	"time"
)

var testNow = time.Date(2026, 12, 9, 1, 0, 0, 0, time.UTC)

func loadFixtureInput(t *testing.T) ImportInput {
	t.Helper()
	raw, err := os.ReadFile("testdata/today-six.json")
	if err != nil {
		t.Fatal(err)
	}
	var input ImportInput
	if err := json.Unmarshal(raw, &input); err != nil {
		t.Fatal(err)
	}
	return input
}

func cloneInput(t *testing.T, input ImportInput) ImportInput {
	t.Helper()
	raw, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	var cloned ImportInput
	if err := json.Unmarshal(raw, &cloned); err != nil {
		t.Fatal(err)
	}
	return cloned
}

func newTestEngine() *Engine {
	return NewEngine(NewState()).withFixedNow()
}

func (e *Engine) withFixedNow() *Engine {
	e.Now = func() time.Time { return testNow }
	return e
}

func singleRowInput(batchID, manager string) ImportInput {
	input := ImportInput{
		BatchID: batchID,
		Source: BatchSource{
			PrivateConversationID: "private-wang",
			Private:               true,
			SenderID:              "wang-id",
			SenderName:            WangJiumeiName,
			TriggerMessageID:      batchID + "-trigger",
			TriggerSequence:       10,
			TriggerText:           "束箭师傅好，当前有【1】个万众订单未确认业绩归属销售，麻烦方便的时候确认一下，明细见下图",
			ImageMessageID:        batchID + "-image",
			ImageSequence:         11,
			ImageRef:              "fixture://" + batchID + "/detail.jpg",
			GroupConversationID:   "group-fixture",
			ReceivedAt:            testNow,
		},
		OCR: OCRResult{
			Engine:         "fixture",
			ImageMessageID: batchID + "-image",
			CapturedAt:     testNow,
			Rows: []OCRRow{{
				Seq:                1,
				Region:             "江苏",
				Project:            "测试项目",
				Partner:            "测试伙伴有限公司",
				Confidence:         0.99,
				RawText:            "1 测试项目 测试伙伴有限公司",
				SuggestedSales:     "孙奇",
				SuggestionSource:   "fixture_order",
				SuggestionEvidence: "fixture evidence",
			}},
		},
		People: []Person{
			{Name: "程健", DingTalkID: "id-cheng"},
			{Name: "郑珺", DingTalkID: "id-zheng"},
			{Name: "吴大俊", DingTalkID: "id-wu"},
			{Name: "安金彪", DingTalkID: "id-an", Aliases: []string{"小智同学"}},
			{Name: "束箭", DingTalkID: "id-shu"},
		},
	}
	if manager != "" {
		input.PartnerMaster = []PartnerMasterEntry{{FullName: "测试伙伴有限公司", Manager: manager}}
	}
	return input
}

func mustImport(t *testing.T, engine *Engine, input ImportInput) *Batch {
	t.Helper()
	batch, err := engine.ImportBatch(input)
	if err != nil {
		t.Fatal(err)
	}
	return batch
}

func mustGenerate(t *testing.T, engine *Engine, batchID string) *GroupMessage {
	t.Helper()
	message, err := engine.GenerateGroupMessage(batchID)
	if err != nil {
		t.Fatal(err)
	}
	return message
}

func replyInput(messageID, senderName, senderID, text, quote string) GroupReplyInput {
	return replyInputForConversation("group-fixture", messageID, senderName, senderID, text, quote)
}

func replyInputForConversation(conversationID, messageID, senderName, senderID, text, quote string) GroupReplyInput {
	return GroupReplyInput{
		MessageID:       messageID,
		ConversationID:  conversationID,
		SenderID:        senderID,
		SenderName:      senderName,
		Text:            text,
		QuotedMessageID: quote,
		ReceivedAt:      testNow.Add(time.Minute),
	}
}
