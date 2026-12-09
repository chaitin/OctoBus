package businessattribution

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestValidateImportReportsAllMissingSourceFields(t *testing.T) {
	input := ImportInput{OCR: OCRResult{ImageMessageID: "ocr-only"}}
	_, err := newTestEngine().ImportBatch(input)
	if err == nil || ErrorCode(err) != CodeOCRFailClosed {
		t.Fatalf("empty import err=%v", err)
	}
	for _, want := range []string{
		"batch_id is required",
		"source.private must be true",
		"source.private_conversation_id is required",
		"source.sender_id is required",
		"source.sender_name must be 王珺梅",
		"source.trigger_message_id is required",
		"source.image_message_id is required",
		"source.trigger_sequence must be positive",
		"source.image_sequence must immediately follow",
		"source.trigger_text does not match",
		"source.image_ref is required",
		"source.group_conversation_id is required",
		"source.received_at is required",
		"ocr.engine is required",
		"ocr.image_message_id must match",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err missing %q:\n%v", want, err)
		}
	}
}

func TestValidateImportRejectsBadMasterFollowUpAndPeople(t *testing.T) {
	input := singleRowInput("edge-catalogs", "程健")
	input.BatchID = "bad|id"
	input.PartnerMaster = append(input.PartnerMaster,
		PartnerMasterEntry{},
		PartnerMasterEntry{FullName: "测试伙伴有限公司", Manager: "吴大俊"},
	)
	input.FollowUps = []FollowUpRecord{{}, {Partner: "测试伙伴有限公司", Person: "程健"}}
	input.People = append(input.People,
		Person{},
		Person{Name: "程健", DingTalkID: "different-id"},
	)
	_, err := newTestEngine().ImportBatch(input)
	if err == nil || ErrorCode(err) != CodeOCRFailClosed {
		t.Fatalf("err=%v", err)
	}
	for _, want := range []string{
		"batch_id must not contain",
		"partner_master[1].full_name is required",
		"conflicting managers",
		"follow_ups[0] requires",
		"follow_ups[1] requires",
		"people[5].name is required",
		"conflicting DingTalk IDs",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err missing %q:\n%v", want, err)
		}
	}
}

func TestConflictingOwnerEvidenceFailsToPendingClaim(t *testing.T) {
	t.Run("conflicting master manager", func(t *testing.T) {
		input := singleRowInput("conflict-master", "")
		input.PartnerMaster = []PartnerMasterEntry{
			{FullName: "测试伙伴有限公司", Manager: "程健"},
			{FullName: "测试伙伴有限公司", Manager: "郑珺"},
		}
		_, err := newTestEngine().ImportBatch(input)
		if err == nil || !strings.Contains(err.Error(), "conflicting managers") {
			t.Fatalf("master conflict err=%v", err)
		}
	})

	t.Run("tied recent follow ups", func(t *testing.T) {
		input := singleRowInput("conflict-follow-up", "")
		input.FollowUps = []FollowUpRecord{
			{Partner: "测试伙伴有限公司", Person: "程健", At: testNow},
			{Partner: "测试伙伴有限公司", Person: "郑珺", At: testNow},
		}
		batch := mustImport(t, newTestEngine(), input)
		if batch.Rows[0].Status != RowPendingClaim || batch.Rows[0].Owner != "" {
			t.Fatalf("tie should fail closed: %+v", batch.Rows[0])
		}
	})
}

func TestPolicyAndRenderingEdgeBranches(t *testing.T) {
	invalid := singleRowInput("invalid-policy-claimer", "程健")
	invalid.Policy = &Policy{ClaimerNames: []string{""}, MinimumOCRConfidence: 0.9, ClaimReplySuffix: "由我确认"}
	if _, err := newTestEngine().ImportBatch(invalid); err == nil || !strings.Contains(err.Error(), "claimer_names[0] is empty") {
		t.Fatalf("policy err=%v", err)
	}

	engine := newTestEngine()
	batch := mustImport(t, engine, singleRowInput("render-edge", "程健"))
	batch.Rows[0].SuggestedSales = ""
	if _, err := engine.GenerateGroupMessage(batch.ID); err == nil {
		t.Fatal("unsourced sales suggestion should not render")
	}
	batch.Rows = nil
	if _, err := engine.GenerateGroupMessage(batch.ID); err == nil {
		t.Fatal("empty batch should not render")
	}

	row := Row{Seq: 1, Project: "项目", Partner: "伙伴"}
	if got := row.DisplayLine(); !strings.Contains(got, "待补充建议销售") {
		t.Fatalf("display line=%s", got)
	}
	batch.addConflict("")
	batch.addConflict("same")
	batch.addConflict("same")
	if len(batch.Conflicts) != 1 {
		t.Fatalf("conflicts=%v", batch.Conflicts)
	}
}

func TestActiveBatchSelectionSkipsInactiveStates(t *testing.T) {
	engine := newTestEngine()
	batch := mustImport(t, engine, singleRowInput("active-selection", "程健"))
	engine.State.Batches["nil"] = nil
	engine.State.Batches["other"] = nil
	if got := engine.activeBatches("group-fixture"); len(got) != 0 {
		t.Fatalf("batch without message should be inactive: %v", got)
	}
	_ = mustGenerate(t, engine, batch.ID)
	if got := engine.activeBatches("wrong"); len(got) != 0 {
		t.Fatalf("wrong conversation=%v", got)
	}
	if got := engine.activeBatches("group-fixture"); len(got) != 1 {
		t.Fatalf("active=%v", got)
	}
	batch.ShujianConfirmation = &ShujianConfirmation{}
	if got := engine.activeBatches("group-fixture"); len(got) != 0 {
		t.Fatalf("confirmed batch should be inactive: %v", got)
	}
}

func TestMultiplePendingRowsShareOneMentionSegment(t *testing.T) {
	engine := newTestEngine()
	input := twoRowInput("pending-two", nil)
	batch := mustImport(t, engine, input)
	message := mustGenerate(t, engine, batch.ID)
	if len(message.Segments) != 1 || len(message.Segments[0].RowSeqs) != 2 {
		t.Fatalf("segments=%+v", message.Segments)
	}
	if strings.Count(message.Text, "@程健 @吴大俊") != 1 {
		t.Fatalf("pending claim mention repeated:\n%s", message.Text)
	}
}

func TestClaimMalformedAndMissingSequence(t *testing.T) {
	for _, text := range []string{"x由我确认", "2由我确认"} {
		engine := newTestEngine()
		batch := mustImport(t, engine, singleRowInput("claim-edge-"+text[:1], ""))
		message := mustGenerate(t, engine, batch.ID)
		reply, err := engine.IngestGroupReply(replyInput("claim-edge-reply-"+text[:1], "程健", "id-cheng", text, message.ID))
		if err != nil {
			t.Fatal(err)
		}
		if reply.Outcome != "rejected" {
			t.Fatalf("text=%s reply=%+v", text, reply)
		}
	}
}

func TestSaveStateRenameFailure(t *testing.T) {
	dir := t.TempDir()
	destination := filepath.Join(dir, "state.json")
	if err := os.Mkdir(destination, 0o700); err != nil {
		t.Fatal(err)
	}
	err := SaveState(destination, NewState())
	if err == nil || !strings.Contains(err.Error(), "replace attribution state") {
		t.Fatalf("rename failure err=%v", err)
	}
}

func TestStateFutureSchemaAndLoadRoundTripPermissions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "state.json")
	state := NewState()
	state.UpdatedAt = time.Now().UTC()
	if err := SaveState(path, state); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("state directory permissions too broad: %o", info.Mode().Perm())
	}
	if _, err := LoadState(path); err != nil {
		t.Fatal(err)
	}
}
