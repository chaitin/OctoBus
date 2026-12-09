package businessattribution

import (
	"slices"
	"strings"
	"testing"
)

func TestReminderOnceThenShujianPackageIncludesMissingAndRawReplies(t *testing.T) {
	engine := newTestEngine()
	batch := mustImport(t, engine, loadFixtureInput(t))
	message := mustGenerate(t, engine, batch.ID)

	if _, err := engine.BuildShujianPackage(batch.ID); err == nil || ErrorCode(err) != CodeReminderRequired {
		t.Fatalf("package before reminder err=%v", err)
	}

	chengReply, err := engine.IngestGroupReply(replyInputForConversation(batch.Source.GroupConversationID, "reply-cheng-1", "程健", "id-cheng", "同意", message.ID))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(chengReply.AffectedSeqs, []int{1}) {
		t.Fatalf("Cheng affected rows=%v", chengReply.AffectedSeqs)
	}

	reminder, err := engine.PrepareReminder(batch.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(reminder.MissingSeqs, []int{2, 3, 4, 5, 6}) {
		t.Fatalf("reminder missing=%v", reminder.MissingSeqs)
	}
	if strings.Contains(reminder.GroupMessage.Text, "1 渗透检查") {
		t.Fatalf("reminder repeated confirmed row:\n%s", reminder.GroupMessage.Text)
	}
	if !strings.Contains(reminder.GroupMessage.Text, "@郑珺") {
		t.Fatalf("reminder missing owner mention:\n%s", reminder.GroupMessage.Text)
	}
	if _, err := engine.PrepareReminder(batch.ID); err == nil || ErrorCode(err) != CodeReminderLimit {
		t.Fatalf("second reminder err=%v", err)
	}

	pkg, err := engine.BuildShujianPackage(batch.ID)
	if err != nil {
		t.Fatal(err)
	}
	if pkg.CanConfirm || len(pkg.Missing) != 5 {
		t.Fatalf("package should remain blocked: %+v", pkg)
	}
	if len(pkg.ManagerReplies) != 1 || pkg.ManagerReplies[0].Text != "同意" || pkg.ManagerReplies[0].CanonicalSender != "程健" {
		t.Fatalf("raw manager replies missing: %+v", pkg.ManagerReplies)
	}
	if pkg.ManagerReplies[0].ReceivedAt.IsZero() {
		t.Fatal("manager reply time missing")
	}
	if _, err := engine.ConfirmShujian(batch.ID, ShujianName, "shu-confirm-early", "确认"); err == nil || ErrorCode(err) != CodeUnresolved {
		t.Fatalf("early Shujian confirmation err=%v", err)
	}
}

func TestFinalTextPreservesOriginalSequenceAndOnlyGeneratesAfterAllConfirmed(t *testing.T) {
	engine := newTestEngine()
	batch := mustImport(t, engine, loadFixtureInput(t))
	message := mustGenerate(t, engine, batch.ID)

	if _, err := engine.IngestGroupReply(replyInputForConversation(batch.Source.GroupConversationID, "reply-cheng", "程健", "id-cheng", "同意", message.ID)); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.IngestGroupReply(replyInputForConversation(batch.Source.GroupConversationID, "reply-zheng", "郑珺", "id-zheng", "同意", message.ID)); err != nil {
		t.Fatal(err)
	}
	if !batch.allRowsResolved() {
		t.Fatal("all rows should be resolved")
	}
	pkg, err := engine.BuildShujianPackage(batch.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !pkg.CanConfirm || len(pkg.Missing) != 0 {
		t.Fatalf("package should be confirmable: %+v", pkg)
	}
	for i, item := range pkg.Items {
		if item.Seq != i+1 {
			t.Fatalf("final item order: index=%d seq=%d", i, item.Seq)
		}
	}
	order := []string{"1 渗透检查", "2 无锋AI测试", "3 AI无锋测试", "4 正源同信自用洞鉴项目", "5 无锋AI测试", "6 智顺百智办公测试"}
	last := -1
	for _, want := range order {
		index := strings.Index(pkg.ProposedFinalText, want)
		if index <= last {
			t.Fatalf("final text reordered or missing %q:\n%s", want, pkg.ProposedFinalText)
		}
		last = index
	}

	confirmed, err := engine.ConfirmShujian(batch.ID, ShujianName, "shu-message-1", "确认")
	if err != nil {
		t.Fatal(err)
	}
	if confirmed.Status != BatchShujianConfirmed || confirmed.FinalText != pkg.ProposedFinalText {
		t.Fatalf("confirmation state=%s final_eq=%t", confirmed.Status, confirmed.FinalText == pkg.ProposedFinalText)
	}
	if confirmed.ShujianConfirmation == nil || confirmed.ShujianConfirmation.Actor != ShujianName {
		t.Fatalf("confirmation audit missing: %+v", confirmed.ShujianConfirmation)
	}
	if _, err := engine.PrepareReminder(batch.ID); err == nil {
		t.Fatal("confirmed batch should not create a reminder")
	}
}

func TestShujianConfirmationRefreshesStalePackage(t *testing.T) {
	engine := newTestEngine()
	batch := mustImport(t, engine, loadFixtureInput(t))
	message := mustGenerate(t, engine, batch.ID)
	if _, err := engine.IngestGroupReply(replyInputForConversation(batch.Source.GroupConversationID, "reply-cheng-stale", "程健", "id-cheng", "同意", message.ID)); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.PrepareReminder(batch.ID); err != nil {
		t.Fatal(err)
	}
	stale, err := engine.BuildShujianPackage(batch.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stale.ProposedFinalText, "待郑珺确认") {
		t.Fatalf("stale package not captured: %s", stale.ProposedFinalText)
	}
	if _, err := engine.IngestGroupReply(replyInputForConversation(batch.Source.GroupConversationID, "reply-zheng-stale", "郑珺", "id-zheng", "同意", message.ID)); err != nil {
		t.Fatal(err)
	}
	confirmed, err := engine.ConfirmShujian(batch.ID, ShujianName, "shu-stale-refresh", "确认")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(confirmed.FinalText, "待郑珺确认") {
		t.Fatalf("confirmation used stale package:\n%s", confirmed.FinalText)
	}
	if _, err := engine.BuildShujianPackage(batch.ID); err == nil {
		t.Fatal("package rebuild after confirmation should fail")
	}
	if _, err := engine.GenerateGroupMessage(batch.ID); err == nil {
		t.Fatal("message regeneration after confirmation should fail")
	}
}

func TestWorkflowValidationErrors(t *testing.T) {
	engine := newTestEngine()
	if _, err := engine.PrepareReminder("missing"); err == nil || ErrorCode(err) != CodeInvalidInput {
		t.Fatalf("missing batch err=%v", err)
	}
	batch := mustImport(t, engine, singleRowInput("workflow-errors", "程健"))
	if _, err := engine.PrepareReminder(batch.ID); err == nil || ErrorCode(err) != CodeInvalidInput {
		t.Fatalf("reminder before message err=%v", err)
	}
	if _, err := engine.BuildShujianPackage(batch.ID); err == nil || ErrorCode(err) != CodeInvalidInput {
		t.Fatalf("package before message err=%v", err)
	}
	message := mustGenerate(t, engine, batch.ID)

	if _, err := engine.ConfirmShujian(batch.ID, "郑珺", "m1", "确认"); err == nil || ErrorCode(err) != CodeInvalidInput {
		t.Fatalf("wrong actor err=%v", err)
	}
	if _, err := engine.ConfirmShujian(batch.ID, ShujianName, "m1", "确认"); err == nil || ErrorCode(err) != CodeInvalidInput {
		t.Fatalf("package missing err=%v", err)
	}
	if _, err := engine.IngestGroupReply(replyInput("reply-ok", "程健", "id-cheng", "同意", message.ID)); err != nil {
		t.Fatal(err)
	}
	pkg, err := engine.BuildShujianPackage(batch.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !pkg.CanConfirm {
		t.Fatal("package should be confirmable")
	}
	if _, err := engine.ConfirmShujian(batch.ID, ShujianName, "", "确认"); err == nil {
		t.Fatal("missing message id should fail")
	}
	if _, err := engine.ConfirmShujian(batch.ID, ShujianName, "m2", "同意"); err == nil {
		t.Fatal("wrong confirmation text should fail")
	}
}

func TestReminderCanMentionBothPendingClaimers(t *testing.T) {
	engine := newTestEngine()
	batch := mustImport(t, engine, singleRowInput("pending-reminder", ""))
	_ = mustGenerate(t, engine, batch.ID)
	reminder, err := engine.PrepareReminder(batch.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(reminder.GroupMessage.Text, "@程健 @吴大俊") {
		t.Fatalf("pending reminder mentions:\n%s", reminder.GroupMessage.Text)
	}
	pkg, err := engine.BuildShujianPackage(batch.ID)
	if err != nil {
		t.Fatal(err)
	}
	if pkg.Items[0].Result != "待认领" || pkg.Missing[0].Reason != "负责人不明，尚未认领" {
		t.Fatalf("pending package=%+v missing=%+v", pkg.Items[0], pkg.Missing[0])
	}
}
