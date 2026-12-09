package businessattribution

import (
	"slices"
	"strings"
	"testing"
)

func TestCrossPersonAgreementDoesNotConfirmAnotherOwnersRows(t *testing.T) {
	engine := newTestEngine()
	batch := mustImport(t, engine, singleRowInput("cross-person", "程健"))
	message := mustGenerate(t, engine, batch.ID)

	reply, err := engine.IngestGroupReply(replyInput("reply-zheng", "郑珺", "id-zheng", "同意", message.ID))
	if err != nil {
		t.Fatal(err)
	}
	if reply.Outcome != "rejected" || len(reply.AffectedSeqs) != 0 {
		t.Fatalf("unexpected reply: %+v", reply)
	}
	if batch.Rows[0].Status != RowAwaiting || batch.Rows[0].ConfirmedBy != "" {
		t.Fatalf("non-owner confirmed row: %+v", batch.Rows[0])
	}
	if len(batch.Conflicts) != 1 || !strings.Contains(batch.Conflicts[0], "不能确认他人") {
		t.Fatalf("conflicts=%v", batch.Conflicts)
	}
}

func TestOwnerAgreementConfirmsOnlyOwnRows(t *testing.T) {
	engine := newTestEngine()
	input := twoRowInput("owner-agreement", []string{"程健", "程健"})
	batch := mustImport(t, engine, input)
	message := mustGenerate(t, engine, batch.ID)

	reply, err := engine.IngestGroupReply(replyInput("reply-cheng", "程健", "id-cheng", "同意", message.ID))
	if err != nil {
		t.Fatal(err)
	}
	if reply.Outcome != "agreed" || !slices.Equal(reply.AffectedSeqs, []int{1, 2}) {
		t.Fatalf("reply=%+v", reply)
	}
	for _, row := range batch.Rows {
		if row.Status != RowConfirmed || row.ConfirmedBy != "程健" {
			t.Fatalf("row not confirmed: %+v", row)
		}
	}
}

func TestXiaozhiMapsToAnJinbiaoForAgreement(t *testing.T) {
	engine := newTestEngine()
	input := singleRowInput("xiaozhi-map", "安金彪")
	input.People = []Person{{Name: "安金彪", DingTalkID: "id-an"}}
	batch := mustImport(t, engine, input)
	message := mustGenerate(t, engine, batch.ID)

	reply, err := engine.IngestGroupReply(replyInput("reply-xiaozhi", "小智同学", "", "同意", message.ID))
	if err != nil {
		t.Fatal(err)
	}
	if reply.CanonicalSender != "安金彪" || reply.Outcome != "agreed" {
		t.Fatalf("reply=%+v", reply)
	}
	if batch.Rows[0].Status != RowConfirmed || batch.Rows[0].ConfirmedBy != "安金彪" {
		t.Fatalf("row=%+v", batch.Rows[0])
	}
}

func TestPendingRowClaimThenAgreement(t *testing.T) {
	engine := newTestEngine()
	batch := mustImport(t, engine, singleRowInput("claim-flow", ""))
	message := mustGenerate(t, engine, batch.ID)

	claim, err := engine.IngestGroupReply(replyInput("reply-claim", "程健", "id-cheng", "1由我确认", message.ID))
	if err != nil {
		t.Fatal(err)
	}
	if claim.Outcome != "claimed" || !slices.Equal(claim.AffectedSeqs, []int{1}) {
		t.Fatalf("claim=%+v", claim)
	}
	row := batch.Rows[0]
	if row.Owner != "程健" || row.Status != RowClaimed || row.OwnerSource != "claim" {
		t.Fatalf("row=%+v", row)
	}

	agreement, err := engine.IngestGroupReply(replyInput("reply-agree", "程健", "id-cheng", "同意", message.ID))
	if err != nil {
		t.Fatal(err)
	}
	if agreement.Outcome != "agreed" || batch.Rows[0].Status != RowConfirmed {
		t.Fatalf("agreement=%+v row=%+v", agreement, batch.Rows[0])
	}
}

func TestClaimRejectsNonClaimerAndNonPendingRow(t *testing.T) {
	engine := newTestEngine()
	batch := mustImport(t, engine, singleRowInput("claim-invalid", ""))
	message := mustGenerate(t, engine, batch.ID)

	reply, err := engine.IngestGroupReply(replyInput("reply-not-claimer", "郑珺", "id-zheng", "1由我确认", message.ID))
	if err != nil {
		t.Fatal(err)
	}
	if reply.Outcome != "rejected" || !strings.Contains(reply.Conflicts[0], "不在认领人名单") {
		t.Fatalf("reply=%+v", reply)
	}

	knownEngine := newTestEngine()
	known := mustImport(t, knownEngine, singleRowInput("claim-known", "程健"))
	knownMessage := mustGenerate(t, knownEngine, known.ID)
	knownReply, err := knownEngine.IngestGroupReply(replyInput("reply-known", "程健", "id-cheng", "1由我确认", knownMessage.ID))
	if err != nil {
		t.Fatal(err)
	}
	if knownReply.Outcome != "rejected" || !strings.Contains(knownReply.Conflicts[0], "不是待认领") {
		t.Fatalf("known reply=%+v", knownReply)
	}
}

func TestExceptionAllocationAppliesToSigningAndReceiptOnlyForListedRows(t *testing.T) {
	engine := newTestEngine()
	input := twoRowInput("exception-ok", []string{"郑珺", "郑珺"})
	batch := mustImport(t, engine, input)
	message := mustGenerate(t, engine, batch.ID)

	reply, err := engine.IngestGroupReply(replyInput(
		"reply-exception", "郑珺", "id-zheng", "1给王玉哲70%程弯30%", message.ID,
	))
	if err != nil {
		t.Fatal(err)
	}
	if reply.Outcome != "exception_applied" || !slices.Equal(reply.AffectedSeqs, []int{1, 2}) {
		t.Fatalf("reply=%+v", reply)
	}
	row1, row2 := batch.Rows[0], batch.Rows[1]
	if row1.Status != RowConfirmed || row1.ResultLabel() != "王玉哲70%/程弯30%" {
		t.Fatalf("row1=%+v result=%s", row1, row1.ResultLabel())
	}
	if !slices.Equal(row1.SigningAllocation, row1.ReceiptAllocation) {
		t.Fatalf("allocation not applied to both signing and receipt: signing=%v receipt=%v", row1.SigningAllocation, row1.ReceiptAllocation)
	}
	if row2.Status != RowConfirmed || row2.ResultLabel() != "孙奇" || len(row2.SigningAllocation) != 0 {
		t.Fatalf("unlisted row2=%+v result=%s", row2, row2.ResultLabel())
	}
}

func TestExceptionValidationRejectsBadPercentagesAndCrossOwner(t *testing.T) {
	tests := []struct {
		name       string
		text       string
		senderName string
		senderID   string
		want       string
	}{
		{name: "sum not 100", text: "1给王玉哲80%程弯30%", senderName: "郑珺", senderID: "id-zheng", want: "合计必须为100%"},
		{name: "duplicate allocation", text: "1给王玉哲70%王玉哲30%", senderName: "郑珺", senderID: "id-zheng", want: "重复"},
		{name: "cross owner", text: "1给王玉哲70%程弯30%", senderName: "程健", senderID: "id-cheng", want: "不是序号 1 的负责人"},
		{name: "missing seq", text: "3给王玉哲70%程弯30%", senderName: "郑珺", senderID: "id-zheng", want: "不在本批次"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			engine := newTestEngine()
			batch := mustImport(t, engine, singleRowInput("exception-invalid-"+strings.ReplaceAll(tc.name, " ", "-"), "郑珺"))
			message := mustGenerate(t, engine, batch.ID)
			reply, err := engine.IngestGroupReply(replyInput("reply-"+tc.name, tc.senderName, tc.senderID, tc.text, message.ID))
			if err != nil {
				t.Fatal(err)
			}
			if reply.Outcome != "rejected" || !strings.Contains(reply.Conflicts[0], tc.want) {
				t.Fatalf("reply=%+v want %q", reply, tc.want)
			}
			if batch.Rows[0].Status != RowAwaiting {
				t.Fatalf("invalid exception mutated row: %+v", batch.Rows[0])
			}
		})
	}
}

func TestPlainAgreementRequiresDisambiguationWhenMultipleBatchesAreActive(t *testing.T) {
	engine := newTestEngine()
	batch1 := mustImport(t, engine, singleRowInput("multi-a", "程健"))
	message1 := mustGenerate(t, engine, batch1.ID)
	batch2 := mustImport(t, engine, singleRowInput("multi-b", "郑珺"))
	_ = mustGenerate(t, engine, batch2.ID)

	_, err := engine.IngestGroupReply(replyInput("reply-ambiguous", "程健", "id-cheng", "同意", ""))
	if err == nil || ErrorCode(err) != CodeAmbiguousBatch {
		t.Fatalf("ambiguous err=%v", err)
	}

	reply, err := engine.IngestGroupReply(replyInput("reply-quoted", "程健", "id-cheng", "同意", message1.ID))
	if err != nil {
		t.Fatal(err)
	}
	if reply.Outcome != "agreed" || batch1.Rows[0].Status != RowConfirmed || batch2.Rows[0].Status != RowAwaiting {
		t.Fatalf("quote selected wrong batch: reply=%+v batch1=%+v batch2=%+v", reply, batch1.Rows[0], batch2.Rows[0])
	}
}

func TestReplySelectionAndParsingErrors(t *testing.T) {
	engine := newTestEngine()
	if _, err := engine.IngestGroupReply(GroupReplyInput{}); err == nil || ErrorCode(err) != CodeInvalidReply {
		t.Fatalf("missing input err=%v", err)
	}
	if _, err := engine.IngestGroupReply(replyInput("no-active", "程健", "id-cheng", "同意", "")); err == nil || ErrorCode(err) != CodeNoActiveBatch {
		t.Fatalf("no active err=%v", err)
	}

	batch := mustImport(t, engine, singleRowInput("reply-errors", "程健"))
	message := mustGenerate(t, engine, batch.ID)
	reply, err := engine.IngestGroupReply(replyInput("reply-unknown", "程健", "id-cheng", "收到", message.ID))
	if err != nil {
		t.Fatal(err)
	}
	if reply.Outcome != "ignored" || !strings.Contains(reply.Conflicts[0], "无法识别") {
		t.Fatalf("reply=%+v", reply)
	}
	if _, err := engine.IngestGroupReply(replyInput("reply-unknown", "程健", "id-cheng", "同意", message.ID)); err == nil || ErrorCode(err) != CodeInvalidReply {
		t.Fatalf("duplicate reply err=%v", err)
	}
	if _, err := engine.IngestGroupReply(replyInput("bad-quote", "程健", "id-cheng", "同意", "not-a-batch-message")); err == nil || ErrorCode(err) != CodeInvalidReply {
		t.Fatalf("bad quote err=%v", err)
	}

	if _, err := parseSeqList(""); err == nil {
		t.Fatal("empty sequence list should fail")
	}
	for _, value := range []string{"0", "3-2", "1-999", "x"} {
		if _, err := parseSeqList(value); err == nil {
			t.Fatalf("parseSeqList(%q) should fail", value)
		}
	}
	if _, _, err := parseException("1王玉哲100%"); err == nil {
		t.Fatal("exception without 给 should fail")
	}
	for _, value := range []string{"", "王玉哲", "王玉哲0%程弯100%", "王玉哲100%garbage"} {
		if _, err := parseAllocations(value); err == nil {
			t.Fatalf("parseAllocations(%q) should fail", value)
		}
	}
}

func twoRowInput(batchID string, managers []string) ImportInput {
	input := singleRowInput(batchID, "")
	input.Source.TriggerText = "束箭师傅好，当前有【2】个万众订单未确认业绩归属销售，麻烦方便的时候确认一下，明细见下图"
	input.PartnerMaster = nil
	input.OCR.Rows = append(input.OCR.Rows, OCRRow{
		Seq:                2,
		Region:             "浙江",
		Project:            "第二项目",
		Partner:            "第二伙伴有限公司",
		Confidence:         0.99,
		RawText:            "2 第二项目 第二伙伴有限公司",
		SuggestedSales:     "孙奇",
		SuggestionSource:   "fixture_order",
		SuggestionEvidence: "fixture evidence",
	})
	for i, manager := range managers {
		if manager == "" {
			continue
		}
		input.PartnerMaster = append(input.PartnerMaster, PartnerMasterEntry{FullName: input.OCR.Rows[i].Partner, Manager: manager})
	}
	return input
}
