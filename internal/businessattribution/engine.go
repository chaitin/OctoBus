package businessattribution

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Engine owns a single in-memory state. Persistence is separate so callers can
// use the deterministic core in tests, CLIs, or a future narrow host adapter.
type Engine struct {
	State *State
	Now   func() time.Time
}

func NewEngine(state *State) *Engine {
	if state == nil {
		state = NewState()
	}
	if state.Batches == nil {
		state.Batches = map[string]*Batch{}
	}
	return &Engine{State: state}
}

func (e *Engine) now() time.Time {
	if e.Now != nil {
		return e.Now().UTC()
	}
	return time.Now().UTC()
}

// ImportBatch validates the fixed private-message trigger, the immediately
// following image reference, every OCR row, and then routes owners. Validation
// is fail-closed and does not mutate the in-memory state on error.
func (e *Engine) ImportBatch(input ImportInput) (*Batch, error) {
	policy, err := normalizePolicy(input.Policy)
	if err != nil {
		return nil, err
	}
	issueList, rowCount := validateImport(input, policy)
	if len(issueList) > 0 {
		return nil, workflowError(CodeOCRFailClosed, "batch validation failed closed", issueList...)
	}
	if _, exists := e.State.Batches[input.BatchID]; exists {
		return nil, workflowError(CodeDuplicateBatch, "batch already exists", input.BatchID)
	}
	for _, existing := range e.State.Batches {
		for _, row := range existing.Rows {
			for _, incoming := range input.OCR.Rows {
				key := internalKey(input.BatchID, incoming.Region, incoming.Seq)
				if row.InternalKey == key {
					return nil, workflowError(CodeOCRFailClosed, "duplicate internal row key", key)
				}
			}
		}
	}

	now := e.now()
	batch := &Batch{
		ID:            input.BatchID,
		Source:        input.Source,
		OCR:           input.OCR,
		Policy:        policy,
		PartnerMaster: append([]PartnerMasterEntry(nil), input.PartnerMaster...),
		FollowUps:     append([]FollowUpRecord(nil), input.FollowUps...),
		People:        clonePeople(input.People),
		Status:        BatchImported,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	batch.Rows = make([]Row, 0, rowCount)
	for _, ocrRow := range input.OCR.Rows {
		row := Row{
			Seq:                ocrRow.Seq,
			Region:             strings.TrimSpace(ocrRow.Region),
			InternalKey:        internalKey(input.BatchID, ocrRow.Region, ocrRow.Seq),
			Project:            strings.TrimSpace(ocrRow.Project),
			Partner:            strings.TrimSpace(ocrRow.Partner),
			OCRConfidence:      ocrRow.Confidence,
			OCRRawText:         ocrRow.RawText,
			SuggestedSales:     strings.TrimSpace(ocrRow.SuggestedSales),
			SuggestionSource:   strings.TrimSpace(ocrRow.SuggestionSource),
			SuggestionEvidence: strings.TrimSpace(ocrRow.SuggestionEvidence),
			Status:             RowAwaiting,
		}
		routeOwner(batch, &row)
		batch.Rows = append(batch.Rows, row)
	}
	sort.Slice(batch.Rows, func(i, j int) bool { return batch.Rows[i].Seq < batch.Rows[j].Seq })

	batch.addAudit(now, "batch_imported", fmt.Sprintf(
		"source_message=%s image_message=%s rows=%d ocr_engine=%s",
		input.Source.TriggerMessageID, input.Source.ImageMessageID, rowCount, input.OCR.Engine,
	))
	for _, row := range batch.Rows {
		batch.addAudit(now, "owner_routed", fmt.Sprintf(
			"seq=%d region=%s key=%s owner=%s source=%s",
			row.Seq, row.Region, row.InternalKey, displayOwner(row), row.OwnerSource,
		))
	}
	e.State.Batches[batch.ID] = batch
	e.State.UpdatedAt = now
	return batch, nil
}

func normalizePolicy(input *Policy) (Policy, error) {
	policy := DefaultPolicy()
	if input == nil {
		return policy, nil
	}
	if input.MinimumOCRConfidence != 0 {
		policy.MinimumOCRConfidence = input.MinimumOCRConfidence
	}
	if input.ClaimerNames != nil {
		policy.ClaimerNames = append([]string(nil), input.ClaimerNames...)
	}
	if strings.TrimSpace(input.ClaimReplySuffix) != "" {
		policy.ClaimReplySuffix = strings.TrimSpace(input.ClaimReplySuffix)
	}
	var issues []string
	if policy.MinimumOCRConfidence <= 0 || policy.MinimumOCRConfidence > 1 || math.IsNaN(policy.MinimumOCRConfidence) {
		issues = append(issues, "minimum_ocr_confidence must be greater than 0 and at most 1")
	}
	if len(policy.ClaimerNames) == 0 {
		issues = append(issues, "at least one claimer must be configured")
	}
	for i, name := range policy.ClaimerNames {
		if strings.TrimSpace(name) == "" {
			issues = append(issues, fmt.Sprintf("claimer_names[%d] is empty", i))
		}
	}
	if strings.TrimSpace(policy.ClaimReplySuffix) == "" {
		issues = append(issues, "claim_reply_suffix is empty")
	}
	if len(issues) > 0 {
		return Policy{}, workflowError(CodeInvalidInput, "invalid attribution policy", issues...)
	}
	return policy, nil
}

func validateImport(input ImportInput, policy Policy) ([]string, int) {
	var issues []string
	add := func(format string, args ...any) { issues = append(issues, fmt.Sprintf(format, args...)) }

	if strings.TrimSpace(input.BatchID) == "" {
		add("batch_id is required")
	} else if strings.ContainsAny(input.BatchID, "|\n\r") {
		add("batch_id must not contain '|' or line breaks")
	}
	if !input.Source.Private {
		add("source.private must be true")
	}
	if strings.TrimSpace(input.Source.PrivateConversationID) == "" {
		add("source.private_conversation_id is required")
	}
	if strings.TrimSpace(input.Source.SenderID) == "" {
		add("source.sender_id is required")
	}
	if strings.TrimSpace(input.Source.SenderName) != WangJiumeiName {
		add("source.sender_name must be %s", WangJiumeiName)
	}
	if strings.TrimSpace(input.Source.TriggerMessageID) == "" {
		add("source.trigger_message_id is required")
	}
	if strings.TrimSpace(input.Source.ImageMessageID) == "" {
		add("source.image_message_id is required")
	}
	if input.Source.TriggerMessageID != "" && input.Source.TriggerMessageID == input.Source.ImageMessageID {
		add("source image message must differ from trigger message")
	}
	if input.Source.TriggerSequence <= 0 {
		add("source.trigger_sequence must be positive")
	}
	if input.Source.ImageSequence != input.Source.TriggerSequence+1 {
		add("source.image_sequence must immediately follow trigger_sequence")
	}
	match := triggerPattern.FindStringSubmatch(strings.TrimSpace(input.Source.TriggerText))
	if match == nil {
		add("source.trigger_text does not match the fixed Wang Jiumei trigger")
	}
	expectedRows := 0
	if match != nil {
		expectedRows, _ = strconv.Atoi(match[1])
		if expectedRows <= 0 {
			add("trigger row count must be positive")
		}
	}
	if strings.TrimSpace(input.Source.ImageRef) == "" {
		add("source.image_ref is required")
	}
	if strings.TrimSpace(input.Source.GroupConversationID) == "" {
		add("source.group_conversation_id is required")
	}
	if input.Source.ReceivedAt.IsZero() {
		add("source.received_at is required")
	}
	if strings.TrimSpace(input.OCR.Engine) == "" {
		add("ocr.engine is required")
	}
	if input.OCR.ImageMessageID != input.Source.ImageMessageID {
		add("ocr.image_message_id must match source.image_message_id")
	}
	if len(input.OCR.UnknownFields) > 0 {
		add("ocr.unknown_fields must be empty: %s", strings.Join(input.OCR.UnknownFields, ", "))
	}
	if expectedRows > 0 && len(input.OCR.Rows) != expectedRows {
		add("ocr row count=%d does not match trigger count=%d", len(input.OCR.Rows), expectedRows)
	}

	seen := map[int]bool{}
	for i, row := range input.OCR.Rows {
		prefix := fmt.Sprintf("ocr.rows[%d]", i)
		if row.Seq <= 0 {
			add("%s.seq must be positive", prefix)
		} else if seen[row.Seq] {
			add("duplicate OCR sequence %d", row.Seq)
		}
		seen[row.Seq] = true
		if expectedRows > 0 && (row.Seq < 1 || row.Seq > expectedRows) {
			add("OCR sequence %d is outside 1..%d", row.Seq, expectedRows)
		}
		region := strings.TrimSpace(row.Region)
		if region == "" {
			add("%s.region is required", prefix)
		} else {
			if strings.ContainsAny(region, "|\n\r") {
				add("%s.region must not contain '|' or line breaks", prefix)
			}
		}
		if strings.TrimSpace(row.Project) == "" {
			add("%s.project is required", prefix)
		}
		if strings.TrimSpace(row.Partner) == "" {
			add("%s.partner is required", prefix)
		}
		if math.IsNaN(row.Confidence) || math.IsInf(row.Confidence, 0) || row.Confidence < policy.MinimumOCRConfidence || row.Confidence > 1 {
			add("%s.confidence %.4f is below required %.4f or invalid", prefix, row.Confidence, policy.MinimumOCRConfidence)
		}
		if len(row.UnknownFields) > 0 {
			add("%s.unknown_fields must be empty: %s", prefix, strings.Join(row.UnknownFields, ", "))
		}
		if strings.TrimSpace(row.SuggestedSales) == "" {
			add("%s.suggested_sales is required; no guessed sales suggestion is allowed", prefix)
		}
		if strings.TrimSpace(row.SuggestionSource) == "" {
			add("%s.suggestion_source is required", prefix)
		}
		if strings.TrimSpace(row.SuggestionEvidence) == "" {
			add("%s.suggestion_evidence is required", prefix)
		}
	}
	if expectedRows > 0 {
		for seq := 1; seq <= expectedRows; seq++ {
			if !seen[seq] {
				add("missing OCR sequence %d", seq)
			}
		}
	}

	master := map[string]string{}
	for i, entry := range input.PartnerMaster {
		name := strings.TrimSpace(entry.FullName)
		if name == "" {
			add("partner_master[%d].full_name is required", i)
			continue
		}
		manager := strings.TrimSpace(entry.Manager)
		if existing, ok := master[name]; ok && existing != manager {
			add("partner_master has conflicting managers for %s", name)
		}
		master[name] = manager
	}
	for i, followUp := range input.FollowUps {
		if strings.TrimSpace(followUp.Partner) == "" || strings.TrimSpace(followUp.Person) == "" || followUp.At.IsZero() {
			add("follow_ups[%d] requires partner, person, and at", i)
		}
	}
	people := map[string]string{}
	for i, person := range input.People {
		name := strings.TrimSpace(person.Name)
		if name == "" {
			add("people[%d].name is required", i)
			continue
		}
		id := strings.TrimSpace(person.DingTalkID)
		if existing, ok := people[name]; ok && existing != id {
			add("people has conflicting DingTalk IDs for %s", name)
		}
		people[name] = id
	}
	return issues, expectedRows
}

func routeOwner(batch *Batch, row *Row) {
	if manager, found := fixedManager(batch.PartnerMaster, row.Partner); found && usablePerson(manager) {
		row.Owner = manager
		row.OwnerSource = "partner_master"
		row.OwnerEvidence = fmt.Sprintf("伙伴名全称精确匹配：%s -> %s", row.Partner, manager)
		row.Claimers = nil
		row.Status = RowAwaiting
		return
	}
	if person, evidence, ok := latestFollowUp(batch.FollowUps, row.Partner); ok && usablePerson(person) {
		row.Owner = person
		row.OwnerSource = "recent_follow_up"
		row.OwnerEvidence = evidence
		row.Claimers = nil
		row.Status = RowAwaiting
		return
	}
	row.Owner = ""
	row.OwnerSource = "unresolved"
	row.OwnerEvidence = "伙伴固定负责人与最近跟进人均无法确定"
	row.Claimers = append([]string(nil), batch.Policy.ClaimerNames...)
	row.Status = RowPendingClaim
}

func fixedManager(entries []PartnerMasterEntry, partner string) (string, bool) {
	var manager string
	found := false
	for _, entry := range entries {
		if strings.TrimSpace(entry.FullName) != partner {
			continue
		}
		current := strings.TrimSpace(entry.Manager)
		if found && current != manager {
			return "", false
		}
		manager = current
		found = true
	}
	return manager, found
}

func latestFollowUp(entries []FollowUpRecord, partner string) (string, string, bool) {
	var latest *FollowUpRecord
	for i := range entries {
		entry := entries[i]
		if strings.TrimSpace(entry.Partner) != partner || !usablePerson(entry.Person) {
			continue
		}
		if latest == nil || entry.At.After(latest.At) {
			copied := entry
			latest = &copied
			continue
		}
		if entry.At.Equal(latest.At) && strings.TrimSpace(entry.Person) != strings.TrimSpace(latest.Person) {
			return "", "最近跟进人同一时间存在多人，无法唯一确定", false
		}
	}
	if latest == nil {
		return "", "", false
	}
	return strings.TrimSpace(latest.Person), fmt.Sprintf(
		"最近跟进记录精确匹配：%s -> %s @ %s",
		partner, strings.TrimSpace(latest.Person), latest.At.Format(time.RFC3339),
	), true
}

func usablePerson(value string) bool {
	switch strings.TrimSpace(value) {
	case "", "其他", "未知", "待定", "无", "未分配":
		return false
	default:
		return true
	}
}

func internalKey(batchID, region string, seq int) string {
	return fmt.Sprintf("%s|%s|%d", strings.TrimSpace(batchID), strings.TrimSpace(region), seq)
}

func displayOwner(row Row) string {
	if strings.TrimSpace(row.Owner) == "" {
		return "待认领"
	}
	return row.Owner
}

func clonePeople(input []Person) []Person {
	out := make([]Person, 0, len(input))
	for _, person := range input {
		copied := person
		copied.Aliases = append([]string(nil), person.Aliases...)
		out = append(out, copied)
	}
	return out
}

func (b *Batch) personByName(raw string) (Person, bool) {
	name := fixedAliasName(raw)
	for _, person := range b.People {
		if strings.TrimSpace(person.Name) == name {
			return person, true
		}
		for _, alias := range person.Aliases {
			if strings.TrimSpace(alias) == name {
				return person, true
			}
		}
	}
	return Person{}, false
}

func (b *Batch) canonicalPerson(name, id string) string {
	id = strings.TrimSpace(id)
	for _, person := range b.People {
		if id != "" && strings.TrimSpace(person.DingTalkID) == id {
			return strings.TrimSpace(person.Name)
		}
	}
	name = fixedAliasName(name)
	if person, ok := b.personByName(name); ok {
		return strings.TrimSpace(person.Name)
	}
	return name
}

func fixedAliasName(raw string) string {
	name := strings.TrimSpace(raw)
	if name == "小智同学" {
		return "安金彪"
	}
	return name
}

func (b *Batch) isClaimer(name string) bool {
	for _, claimer := range b.Policy.ClaimerNames {
		if strings.TrimSpace(claimer) == name {
			return true
		}
	}
	return false
}

func (b *Batch) findRow(seq int) *Row {
	for i := range b.Rows {
		if b.Rows[i].Seq == seq {
			return &b.Rows[i]
		}
	}
	return nil
}

func (b *Batch) markStatus() {
	switch {
	case b.ShujianConfirmation != nil:
		b.Status = BatchShujianConfirmed
	case b.HasShujianPackage():
		b.Status = BatchReadyForShujian
	case b.Reminder != nil && !b.allRowsResolved():
		b.Status = BatchReminderPrepared
	default:
		b.Status = BatchAwaitingReplies
	}
}

func (b *Batch) HasShujianPackage() bool {
	return b.ShujianPackage != nil
}
