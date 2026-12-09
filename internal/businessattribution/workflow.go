package businessattribution

import (
	"fmt"
	"strings"
)

// PrepareReminder builds exactly one unsent reminder for rows that are still
// awaiting a reply or claim. The caller must not invoke this repeatedly; the
// second call fails closed.
func (e *Engine) PrepareReminder(batchID string) (*Reminder, error) {
	batch, err := e.batch(batchID)
	if err != nil {
		return nil, err
	}
	if batch.ActiveMessage() == nil {
		return nil, workflowError(CodeInvalidInput, "group message must be generated before a reminder")
	}
	if batch.Reminder != nil {
		return nil, workflowError(CodeReminderLimit, "batch reminder was already prepared once", batch.Reminder.ID)
	}
	missing := batch.unresolvedRows()
	if len(missing) == 0 {
		return nil, workflowError(CodeInvalidInput, "batch has no unresolved rows")
	}
	segments, mentions, warnings := batch.renderSegmentsForRows(missing)
	lines := []string{fmt.Sprintf("【业绩归属催办｜%s】", batch.ID)}
	for _, segment := range segments {
		atNames := make([]string, 0, len(segment.Mentions))
		for _, mention := range segment.Mentions {
			atNames = append(atNames, "@"+mention.Name)
		}
		lines = append(lines, strings.Join(atNames, " "))
		for _, seq := range segment.RowSeqs {
			if row := batch.findRow(seq); row != nil {
				lines = append(lines, row.DisplayLine())
			}
		}
	}
	lines = append(lines, GroupReplyFooter)

	now := e.now()
	seqs := make([]int, 0, len(missing))
	for _, row := range missing {
		seqs = append(seqs, row.Seq)
	}
	message := GroupMessage{
		ID:             fmt.Sprintf("%s-reminder-v1", batch.ID),
		BatchID:        batch.ID,
		Version:        1,
		ConversationID: batch.Source.GroupConversationID,
		BotName:        BotName,
		Text:           strings.Join(lines, "\n"),
		Mentions:       mentions,
		Segments:       segments,
		Sendable:       len(warnings) == 0,
		Warnings:       warnings,
		CreatedAt:      now,
		Sent:           false,
	}
	batch.Reminder = &Reminder{
		ID:           message.ID,
		GroupMessage: message,
		MissingSeqs:  seqs,
		PreparedAt:   now,
		Sent:         false,
	}
	batch.markStatus()
	batch.addAudit(now, "reminder_prepared", fmt.Sprintf(
		"reminder_id=%s missing_seqs=%v sendable=%t", message.ID, seqs, message.Sendable,
	))
	e.State.UpdatedAt = now
	return batch.Reminder, nil
}

// BuildShujianPackage creates the early escalation package once, or refreshes
// it after more replies arrive. It never sends the package or final text.
func (e *Engine) BuildShujianPackage(batchID string) (*ShujianPackage, error) {
	batch, err := e.batch(batchID)
	if err != nil {
		return nil, err
	}
	if batch.ActiveMessage() == nil {
		return nil, workflowError(CodeInvalidInput, "group message must be generated before the Shujian package")
	}
	if batch.ShujianConfirmation != nil {
		return nil, workflowError(CodeInvalidInput, "cannot rebuild a package after Shujian confirmation")
	}
	missingRows := batch.unresolvedRows()
	if len(missingRows) > 0 && batch.Reminder == nil {
		return nil, workflowError(CodeReminderRequired, "prepare the single reminder before escalating unresolved rows to Shujian")
	}

	now := e.now()
	items := make([]FinalItem, 0, len(batch.Rows))
	missing := make([]MissingItem, 0, len(missingRows))
	for _, row := range batch.Rows {
		result := row.ResultLabel()
		if row.Status != RowConfirmed {
			switch {
			case row.Status == RowPendingClaim:
				result = "待认领"
				missing = append(missing, MissingItem{Seq: row.Seq, Region: row.Region, Reason: "负责人不明，尚未认领"})
			case row.Status == RowClaimed:
				result = fmt.Sprintf("%s认领待确认", row.Owner)
				missing = append(missing, MissingItem{Seq: row.Seq, Region: row.Region, Owner: row.Owner, Reason: "已认领但尚未确认建议销售"})
			default:
				result = fmt.Sprintf("待%s确认", row.Owner)
				missing = append(missing, MissingItem{Seq: row.Seq, Region: row.Region, Owner: row.Owner, Reason: "负责人尚未回复"})
			}
		}
		items = append(items, FinalItem{
			Seq:               row.Seq,
			Region:            row.Region,
			InternalKey:       row.InternalKey,
			Project:           row.Project,
			Partner:           row.Partner,
			SuggestedSales:    row.SuggestedSales,
			Owner:             row.Owner,
			OwnerSource:       row.OwnerSource,
			Status:            row.Status,
			Result:            result,
			SigningAllocation: cloneAllocations(row.SigningAllocation),
			ReceiptAllocation: cloneAllocations(row.ReceiptAllocation),
		})
	}
	pkg := &ShujianPackage{
		ID:                fmt.Sprintf("%s-shujian-package", batch.ID),
		BatchID:           batch.ID,
		GeneratedAt:       now,
		Items:             items,
		ManagerReplies:    append([]GroupReply(nil), batch.Replies...),
		Conflicts:         append([]string(nil), batch.Conflicts...),
		Missing:           missing,
		ProposedFinalText: buildFinalText(items),
		CanConfirm:        len(missing) == 0,
	}
	batch.ShujianPackage = pkg
	batch.markStatus()
	batch.addAudit(now, "shujian_package_generated", fmt.Sprintf(
		"missing=%d conflicts=%d can_confirm=%t", len(missing), len(batch.Conflicts), pkg.CanConfirm,
	))
	e.State.UpdatedAt = now
	return pkg, nil
}

func buildFinalText(items []FinalItem) string {
	lines := []string{fmt.Sprintf("%d个订单业绩归属确认如下：", len(items))}
	for _, item := range items {
		lines = append(lines, fmt.Sprintf("%d %s（%s）→ %s", item.Seq, item.Project, item.Partner, item.Result))
	}
	return strings.Join(lines, "\n")
}

// ConfirmShujian records Shujian's confirmation and produces the final text.
// It does not send the text and does not write Wanzhong or DingTalk data.
func (e *Engine) ConfirmShujian(batchID, actor, messageID, text string) (*Batch, error) {
	batch, err := e.batch(batchID)
	if err != nil {
		return nil, err
	}
	if batch.ShujianPackage == nil {
		return nil, workflowError(CodeInvalidInput, "Shujian package must be generated before confirmation")
	}
	canonicalActor := batch.canonicalPerson(actor, "")
	if canonicalActor != ShujianName {
		return nil, workflowError(CodeInvalidInput, "only 束箭 can confirm the package", canonicalActor)
	}
	if strings.TrimSpace(messageID) == "" {
		return nil, workflowError(CodeInvalidInput, "Shujian confirmation message_id is required")
	}
	if strings.TrimSpace(text) != "确认" {
		return nil, workflowError(CodeInvalidInput, "Shujian confirmation text must be exactly 确认")
	}
	if !batch.allRowsResolved() {
		return nil, workflowError(CodeUnresolved, "cannot confirm while rows are still unresolved", fmt.Sprintf(
			"unresolved=%d", len(batch.unresolvedRows()),
		))
	}
	refreshed, err := e.BuildShujianPackage(batchID)
	if err != nil {
		return nil, err
	}
	now := e.now()
	batch.ShujianConfirmation = &ShujianConfirmation{
		Actor:     canonicalActor,
		MessageID: strings.TrimSpace(messageID),
		Text:      strings.TrimSpace(text),
		At:        now,
	}
	batch.FinalText = refreshed.ProposedFinalText
	batch.addAudit(now, "shujian_confirmed", fmt.Sprintf(
		"actor=%s message_id=%s final_text_generated=true external_send=false",
		canonicalActor, strings.TrimSpace(messageID),
	))
	batch.markStatus()
	e.State.UpdatedAt = now
	return batch, nil
}
