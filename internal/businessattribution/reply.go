package businessattribution

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

var (
	seqRangePattern      = regexp.MustCompile(`^([0-9]+)(?:\s*[-~至]\s*([0-9]+))?$`)
	allocationPattern    = regexp.MustCompile(`([^0-9%、，,;；:：]+?)\s*([0-9]{1,3})%`)
	sequenceListSplitter = regexp.MustCompile(`[、,，]+`)
)

// IngestGroupReply selects the active batch only when the reply can be bound
// unambiguously. With multiple active batches, QuotedMessageID is mandatory.
func (e *Engine) IngestGroupReply(input GroupReplyInput) (*GroupReply, error) {
	if strings.TrimSpace(input.MessageID) == "" {
		return nil, workflowError(CodeInvalidReply, "reply message_id is required")
	}
	if strings.TrimSpace(input.ConversationID) == "" {
		return nil, workflowError(CodeInvalidReply, "reply conversation_id is required")
	}
	if strings.TrimSpace(input.SenderID) == "" && strings.TrimSpace(input.SenderName) == "" {
		return nil, workflowError(CodeInvalidReply, "reply sender is required")
	}
	if strings.TrimSpace(input.Text) == "" {
		return nil, workflowError(CodeInvalidReply, "reply text is required")
	}

	active := e.activeBatches(input.ConversationID)
	if len(active) == 0 {
		return nil, workflowError(CodeNoActiveBatch, "no active attribution batch for this conversation")
	}
	var batch *Batch
	if quote := strings.TrimSpace(input.QuotedMessageID); quote != "" {
		for _, candidate := range active {
			if batchHasGroupMessage(candidate, quote) {
				batch = candidate
				break
			}
		}
		if batch == nil {
			return nil, workflowError(CodeInvalidReply, "quoted message is not an active 单找找 batch message", quote)
		}
	} else {
		if len(active) > 1 {
			return nil, workflowError(CodeAmbiguousBatch, "multiple active attribution batches; reply must quote the batch message")
		}
		batch = active[0]
	}
	for _, existing := range batch.Replies {
		if existing.MessageID == input.MessageID {
			return nil, workflowError(CodeInvalidReply, "duplicate reply message_id", input.MessageID)
		}
	}

	now := e.now()
	if input.ReceivedAt.IsZero() {
		input.ReceivedAt = now
	} else {
		input.ReceivedAt = input.ReceivedAt.UTC()
	}
	messageID := strings.TrimSpace(input.QuotedMessageID)
	if messageID == "" {
		messageID = batch.ActiveMessage().ID
	}
	canonical := batch.canonicalPerson(input.SenderName, input.SenderID)
	reply := GroupReply{
		ID:              fmt.Sprintf("%s-reply-%s", batch.ID, input.MessageID),
		BatchID:         batch.ID,
		GroupMessageID:  messageID,
		MessageID:       strings.TrimSpace(input.MessageID),
		ConversationID:  strings.TrimSpace(input.ConversationID),
		SenderID:        strings.TrimSpace(input.SenderID),
		SenderName:      strings.TrimSpace(input.SenderName),
		CanonicalSender: canonical,
		Text:            strings.TrimSpace(input.Text),
		QuotedMessageID: strings.TrimSpace(input.QuotedMessageID),
		ReceivedAt:      input.ReceivedAt,
	}

	outcome, affected, conflicts := batch.applyReply(reply, now)
	reply.Outcome = outcome
	reply.AffectedSeqs = affected
	reply.Conflicts = conflicts
	for _, conflict := range conflicts {
		batch.addConflict(conflict)
	}
	batch.Replies = append(batch.Replies, reply)
	batch.markStatus()
	batch.addAudit(now, "manager_reply", fmt.Sprintf(
		"sender=%s canonical=%s outcome=%s seqs=%v message_id=%s",
		reply.SenderName, reply.CanonicalSender, outcome, affected, reply.MessageID,
	))
	e.State.UpdatedAt = now
	return &batch.Replies[len(batch.Replies)-1], nil
}

func (e *Engine) activeBatches(conversationID string) []*Batch {
	conversationID = strings.TrimSpace(conversationID)
	var active []*Batch
	for _, batch := range e.State.Batches {
		if batch == nil || batch.ShujianConfirmation != nil {
			continue
		}
		if strings.TrimSpace(batch.Source.GroupConversationID) != conversationID {
			continue
		}
		if len(batch.GroupMessages) == 0 || len(batch.unresolvedRows()) == 0 {
			continue
		}
		active = append(active, batch)
	}
	sort.Slice(active, func(i, j int) bool { return active[i].ID < active[j].ID })
	return active
}

func batchHasGroupMessage(batch *Batch, messageID string) bool {
	for _, message := range batch.GroupMessages {
		if message.ID == messageID && message.BotName == BotName {
			return true
		}
	}
	return false
}

func (b *Batch) applyReply(reply GroupReply, now time.Time) (string, []int, []string) {
	text := strings.TrimSpace(reply.Text)
	if text == "同意" {
		return b.applyAgreement(reply, now)
	}
	if strings.HasSuffix(text, b.Policy.ClaimReplySuffix) {
		return b.applyClaim(reply, now)
	}
	if strings.Contains(text, "给") {
		return b.applyException(reply, now)
	}
	return "ignored", nil, []string{fmt.Sprintf("无法识别的回复：%s", text)}
}

func (b *Batch) applyAgreement(reply GroupReply, now time.Time) (string, []int, []string) {
	var affected []int
	for i := range b.Rows {
		row := &b.Rows[i]
		if row.Status == RowConfirmed || strings.TrimSpace(row.Owner) != reply.CanonicalSender {
			continue
		}
		confirmRow(row, reply, now, nil)
		affected = append(affected, row.Seq)
	}
	if len(affected) == 0 {
		return "rejected", nil, []string{fmt.Sprintf(
			"%s 不是当前批次未确认行的负责人，不能确认他人业绩归属", reply.CanonicalSender,
		)}
	}
	sort.Ints(affected)
	return "agreed", affected, nil
}

func (b *Batch) applyClaim(reply GroupReply, now time.Time) (string, []int, []string) {
	if !b.isClaimer(reply.CanonicalSender) {
		return "rejected", nil, []string{fmt.Sprintf("%s 不在认领人名单中", reply.CanonicalSender)}
	}
	left := strings.TrimSpace(strings.TrimSuffix(reply.Text, b.Policy.ClaimReplySuffix))
	seqs, err := parseSeqList(left)
	if err != nil {
		return "rejected", nil, []string{fmt.Sprintf("认领序号无效：%v", err)}
	}
	for _, seq := range seqs {
		row := b.findRow(seq)
		if row == nil {
			return "rejected", nil, []string{fmt.Sprintf("认领序号 %d 不在本批次中", seq)}
		}
		if row.Status != RowPendingClaim || row.Owner != "" {
			return "rejected", nil, []string{fmt.Sprintf("序号 %d 当前不是待认领状态", seq)}
		}
	}
	for _, seq := range seqs {
		row := b.findRow(seq)
		row.Owner = reply.CanonicalSender
		row.OwnerSource = "claim"
		row.OwnerEvidence = fmt.Sprintf("群认领回复：%s（%s）", reply.Text, reply.MessageID)
		row.Claimers = nil
		row.Status = RowClaimed
	}
	return "claimed", seqs, nil
}

func (b *Batch) applyException(reply GroupReply, now time.Time) (string, []int, []string) {
	seqs, allocations, err := parseException(reply.Text)
	if err != nil {
		return "rejected", nil, []string{fmt.Sprintf("例外分配无效：%v", err)}
	}
	for _, seq := range seqs {
		row := b.findRow(seq)
		if row == nil {
			return "rejected", nil, []string{fmt.Sprintf("例外序号 %d 不在本批次中", seq)}
		}
		if row.Status == RowConfirmed {
			return "rejected", nil, []string{fmt.Sprintf("序号 %d 已经确认，不能再次覆盖", seq)}
		}
		if strings.TrimSpace(row.Owner) != reply.CanonicalSender {
			return "rejected", nil, []string{fmt.Sprintf(
				"%s 不是序号 %d 的负责人，不能确认或修改该行", reply.CanonicalSender, seq,
			)}
		}
	}

	exceptionSet := map[int]bool{}
	for _, seq := range seqs {
		exceptionSet[seq] = true
	}
	var affected []int
	for i := range b.Rows {
		row := &b.Rows[i]
		if row.Status == RowConfirmed || strings.TrimSpace(row.Owner) != reply.CanonicalSender {
			continue
		}
		if exceptionSet[row.Seq] {
			signing := cloneAllocations(allocations)
			receipt := cloneAllocations(allocations)
			confirmRow(row, reply, now, signing)
			row.ReceiptAllocation = receipt
		} else {
			confirmRow(row, reply, now, nil)
		}
		affected = append(affected, row.Seq)
	}
	sort.Ints(affected)
	return "exception_applied", affected, nil
}

func confirmRow(row *Row, reply GroupReply, now time.Time, allocation []Allocation) {
	row.Status = RowConfirmed
	row.ConfirmedBy = reply.CanonicalSender
	row.ConfirmedReplyID = reply.MessageID
	row.ConfirmedAt = now
	row.SigningAllocation = cloneAllocations(allocation)
	if allocation == nil {
		row.ReceiptAllocation = nil
	}
}

func cloneAllocations(input []Allocation) []Allocation {
	if input == nil {
		return nil
	}
	return append([]Allocation(nil), input...)
}

func parseSeqList(raw string) ([]int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, fmt.Errorf("序号不能为空")
	}
	parts := sequenceListSplitter.Split(raw, -1)
	seen := map[int]bool{}
	var seqs []int
	for _, part := range parts {
		part = strings.TrimSpace(part)
		match := seqRangePattern.FindStringSubmatch(part)
		if match == nil {
			return nil, fmt.Errorf("无法识别序号 %q", part)
		}
		start, _ := strconv.Atoi(match[1])
		end := start
		if match[2] != "" {
			end, _ = strconv.Atoi(match[2])
		}
		if start <= 0 || end < start {
			return nil, fmt.Errorf("序号范围无效 %q", part)
		}
		if end-start > 500 {
			return nil, fmt.Errorf("序号范围过大 %q", part)
		}
		for seq := start; seq <= end; seq++ {
			if seen[seq] {
				return nil, fmt.Errorf("序号 %d 重复", seq)
			}
			seen[seq] = true
			seqs = append(seqs, seq)
		}
	}
	sort.Ints(seqs)
	return seqs, nil
}

func parseException(text string) ([]int, []Allocation, error) {
	parts := strings.SplitN(strings.TrimSpace(text), "给", 2)
	if len(parts) != 2 {
		return nil, nil, fmt.Errorf("缺少“给”")
	}
	seqs, err := parseSeqList(parts[0])
	if err != nil {
		return nil, nil, err
	}
	allocations, err := parseAllocations(parts[1])
	if err != nil {
		return nil, nil, err
	}
	return seqs, allocations, nil
}

func parseAllocations(raw string) ([]Allocation, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, fmt.Errorf("分配对象不能为空")
	}
	matches := allocationPattern.FindAllStringSubmatchIndex(raw, -1)
	if len(matches) == 0 {
		return nil, fmt.Errorf("未找到“姓名+百分比”分配")
	}
	consumed := 0
	total := 0
	seen := map[string]bool{}
	allocations := make([]Allocation, 0, len(matches))
	for _, match := range matches {
		gap := raw[consumed:match[0]]
		if strings.TrimSpace(gap) != "" {
			return nil, fmt.Errorf("分配内容无法识别 %q", gap)
		}
		name := strings.TrimSpace(raw[match[2]:match[3]])
		percent, _ := strconv.Atoi(raw[match[4]:match[5]])
		if !usablePerson(name) {
			return nil, fmt.Errorf("分配对象为空或无效")
		}
		if seen[name] {
			return nil, fmt.Errorf("分配对象 %s 重复", name)
		}
		if percent <= 0 || percent > 100 {
			return nil, fmt.Errorf("%s 的比例必须在 1%% 到 100%% 之间", name)
		}
		seen[name] = true
		total += percent
		allocations = append(allocations, Allocation{Name: name, Percent: percent})
		consumed = match[1]
	}
	if strings.TrimSpace(raw[consumed:]) != "" {
		return nil, fmt.Errorf("分配内容尾部无法识别 %q", strings.TrimSpace(raw[consumed:]))
	}
	if total != 100 {
		return nil, fmt.Errorf("分配合计必须为100%%，当前为%d%%", total)
	}
	return allocations, nil
}
