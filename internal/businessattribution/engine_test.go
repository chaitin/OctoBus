package businessattribution

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestImportTodaySixRoutesKnownManagersAndPreservesOrder(t *testing.T) {
	engine := newTestEngine()
	batch := mustImport(t, engine, loadFixtureInput(t))

	if batch.Status != BatchImported {
		t.Fatalf("status=%s", batch.Status)
	}
	if len(batch.Rows) != 6 {
		t.Fatalf("rows=%d", len(batch.Rows))
	}
	wantOwners := []string{"程健", "郑珺", "郑珺", "郑珺", "郑珺", "郑珺"}
	for i, row := range batch.Rows {
		if row.Seq != i+1 {
			t.Fatalf("row[%d].seq=%d", i, row.Seq)
		}
		if row.Owner != wantOwners[i] {
			t.Fatalf("seq %d owner=%s want %s", row.Seq, row.Owner, wantOwners[i])
		}
		if row.OwnerSource != "partner_master" {
			t.Fatalf("seq %d owner source=%s", row.Seq, row.OwnerSource)
		}
		wantKey := internalKey(batch.ID, row.Region, row.Seq)
		if row.InternalKey != wantKey || !strings.Contains(row.InternalKey, row.Region) {
			t.Fatalf("seq %d internal key=%q want %q", row.Seq, row.InternalKey, wantKey)
		}
	}

	message := mustGenerate(t, engine, batch.ID)
	if message.BotName != BotName || message.ConversationID != "fixture-group-attribution" {
		t.Fatalf("unexpected message metadata: %+v", message)
	}
	if !message.Sendable || len(message.Warnings) != 0 {
		t.Fatalf("fixture should be sendable: sendable=%t warnings=%v", message.Sendable, message.Warnings)
	}
	if got := mentionNames(message.Mentions); !slices.Equal(got, []string{"程健", "郑珺"}) {
		t.Fatalf("mentions=%v", got)
	}
	wantOrder := []string{"1 渗透检查", "2 无锋AI测试", "3 AI无锋测试", "4 正源同信自用洞鉴项目", "5 无锋AI测试", "6 智顺百智办公测试"}
	last := -1
	for _, want := range wantOrder {
		index := strings.Index(message.Text, want)
		if index < 0 {
			t.Fatalf("message missing %q:\n%s", want, message.Text)
		}
		if index <= last {
			t.Fatalf("message reordered %q:\n%s", want, message.Text)
		}
		last = index
	}
	if !strings.HasSuffix(message.Text, GroupReplyFooter) {
		t.Fatalf("missing exact footer:\n%s", message.Text)
	}
}

func TestOCRValidationFailsClosed(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*ImportInput)
		want   string
	}{
		{
			name: "missing sequence",
			mutate: func(input *ImportInput) {
				input.OCR.Rows = append(input.OCR.Rows[:2], input.OCR.Rows[3:]...)
			},
			want: "missing OCR sequence 3",
		},
		{
			name: "duplicate sequence",
			mutate: func(input *ImportInput) {
				input.OCR.Rows[2].Seq = input.OCR.Rows[1].Seq
			},
			want: "duplicate OCR sequence 2",
		},
		{
			name: "low confidence",
			mutate: func(input *ImportInput) {
				input.OCR.Rows[0].Confidence = 0.94
			},
			want: "confidence",
		},
		{
			name: "unknown OCR field",
			mutate: func(input *ImportInput) {
				input.OCR.Rows[0].UnknownFields = []string{"税务登记号"}
			},
			want: "unknown_fields",
		},
		{
			name: "blank partner",
			mutate: func(input *ImportInput) {
				input.OCR.Rows[0].Partner = " "
			},
			want: "partner is required",
		},
		{
			name: "missing sales source",
			mutate: func(input *ImportInput) {
				input.OCR.Rows[0].SuggestionSource = ""
			},
			want: "suggestion_source is required",
		},
		{
			name: "image not immediately after trigger",
			mutate: func(input *ImportInput) {
				input.Source.ImageSequence++
			},
			want: "immediately follow",
		},
		{
			name: "wrong trigger",
			mutate: func(input *ImportInput) {
				input.Source.TriggerText = "请看截图"
			},
			want: "fixed Wang Jiumei trigger",
		},
		{
			name: "non private",
			mutate: func(input *ImportInput) {
				input.Source.Private = false
			},
			want: "source.private must be true",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			input := cloneInput(t, loadFixtureInput(t))
			tc.mutate(&input)
			_, err := newTestEngine().ImportBatch(input)
			if err == nil {
				t.Fatal("expected validation error")
			}
			if ErrorCode(err) != CodeOCRFailClosed {
				t.Fatalf("code=%s err=%v", ErrorCode(err), err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err=%v want %q", err, tc.want)
			}
		})
	}
}

func TestImportRejectsDuplicateBatchAndInvalidPolicy(t *testing.T) {
	engine := newTestEngine()
	input := loadFixtureInput(t)
	mustImport(t, engine, input)
	if _, err := engine.ImportBatch(input); err == nil || ErrorCode(err) != CodeDuplicateBatch {
		t.Fatalf("duplicate err=%v", err)
	}

	invalid := loadFixtureInput(t)
	invalid.BatchID = "invalid-policy"
	invalid.Policy = &Policy{MinimumOCRConfidence: 2, ClaimerNames: nil, ClaimReplySuffix: ""}
	if _, err := newTestEngine().ImportBatch(invalid); err == nil || ErrorCode(err) != CodeInvalidInput {
		t.Fatalf("policy err=%v", err)
	}
}

func TestFixedManagerWinsOverRecentFollowUp(t *testing.T) {
	input := singleRowInput("fixed-owner", "程健")
	input.FollowUps = []FollowUpRecord{{Partner: "测试伙伴有限公司", Person: "孙奇", At: testNow.Add(-time.Hour)}}
	batch := mustImport(t, newTestEngine(), input)
	if batch.Rows[0].Owner != "程健" || batch.Rows[0].OwnerSource != "partner_master" {
		t.Fatalf("fixed owner not preferred: %+v", batch.Rows[0])
	}
}

func TestRecentFollowUpFallbackAndUnknownOwner(t *testing.T) {
	t.Run("recent follow up", func(t *testing.T) {
		input := singleRowInput("recent-fallback", "其他")
		input.FollowUps = []FollowUpRecord{
			{Partner: "测试伙伴有限公司", Person: "旧跟进人", At: testNow.Add(-2 * time.Hour)},
			{Partner: "测试伙伴有限公司", Person: "程弯", At: testNow.Add(-time.Hour)},
		}
		batch := mustImport(t, newTestEngine(), input)
		row := batch.Rows[0]
		if row.Owner != "程弯" || row.OwnerSource != "recent_follow_up" || row.Status != RowAwaiting {
			t.Fatalf("unexpected fallback row: %+v", row)
		}
	})

	t.Run("no evidence enters pending claim", func(t *testing.T) {
		engine := newTestEngine()
		input := singleRowInput("pending-claim", "")
		batch := mustImport(t, engine, input)
		row := batch.Rows[0]
		if row.Owner != "" || row.Status != RowPendingClaim || !slices.Equal(row.Claimers, []string{"程健", "吴大俊"}) {
			t.Fatalf("unexpected pending row: %+v", row)
		}
		message := mustGenerate(t, engine, batch.ID)
		if !strings.Contains(message.Text, "@程健 @吴大俊") {
			t.Fatalf("pending claim message missing both claimers:\n%s", message.Text)
		}
	})
}

func TestGroupMessageContextSegmentsDoNotReorderInterleavedOwners(t *testing.T) {
	engine := newTestEngine()
	input := loadFixtureInput(t)
	input.BatchID = "interleaved"
	input.Source.TriggerMessageID = "interleaved-trigger"
	input.Source.ImageMessageID = "interleaved-image"
	input.OCR.ImageMessageID = "interleaved-image"
	input.PartnerMaster = []PartnerMasterEntry{
		{FullName: "江苏嘉玖信息科技有限公司", Manager: "程健"},
		{FullName: "浙江众成科技有限公司", Manager: "郑珺"},
		{FullName: "浙江海瑞网络科技有限公司", Manager: "程健"},
		{FullName: "杭州正源同信科技有限公司", Manager: "郑珺"},
		{FullName: "杭州智顺科技有限公司", Manager: "程健"},
	}
	batch := mustImport(t, engine, input)
	message := mustGenerate(t, engine, batch.ID)
	lines := strings.Split(message.Text, "\n")
	var rowLines []string
	for _, line := range lines {
		if len(line) > 0 && line[0] >= '1' && line[0] <= '6' {
			rowLines = append(rowLines, line[:1])
		}
	}
	if got := strings.Join(rowLines, ""); got != "123456" {
		t.Fatalf("row order=%s message:\n%s", got, message.Text)
	}
	if len(message.Segments) != 5 {
		t.Fatalf("segments=%d want 5 contiguous owner runs", len(message.Segments))
	}
}

func TestGroupMessageReportsMissingMentionIDs(t *testing.T) {
	engine := newTestEngine()
	input := singleRowInput("missing-id", "程健")
	input.People = []Person{{Name: "程健"}}
	batch := mustImport(t, engine, input)
	message := mustGenerate(t, engine, batch.ID)
	if message.Sendable {
		t.Fatal("message without a DingTalk ID must not be marked sendable")
	}
	if len(message.Warnings) != 1 || !strings.Contains(message.Warnings[0], "程健") {
		t.Fatalf("warnings=%v", message.Warnings)
	}
}

func mentionNames(mentions []PersonMention) []string {
	out := make([]string, 0, len(mentions))
	for _, mention := range mentions {
		out = append(out, mention.Name)
	}
	return out
}
