package businessattribution

import (
	"fmt"
	"sort"
	"strings"
)

// GenerateGroupMessage creates the one logical batch message as a versioned,
// unsent draft. Address segments follow the original sequence order; a repeated
// owner is split into contiguous segments instead of reordering rows.
func (e *Engine) GenerateGroupMessage(batchID string) (*GroupMessage, error) {
	batch, err := e.batch(batchID)
	if err != nil {
		return nil, err
	}
	if batch.ShujianConfirmation != nil {
		return nil, workflowError(CodeInvalidInput, "cannot regenerate a group message after Shujian confirmation")
	}
	for _, row := range batch.Rows {
		if !usablePerson(row.SuggestedSales) || strings.TrimSpace(row.SuggestionSource) == "" {
			return nil, workflowError(CodeInvalidInput, "cannot generate group message without a sourced sales suggestion", fmt.Sprintf(
				"seq=%d partner=%s", row.Seq, row.Partner,
			))
		}
	}
	if len(batch.Rows) == 0 {
		return nil, workflowError(CodeInvalidInput, "cannot generate an empty batch")
	}

	segments, mentions, warnings := batch.renderSegments()
	lines := []string{fmt.Sprintf("【业绩归属待确认｜%s】", batch.ID)}
	for _, segment := range segments {
		atNames := make([]string, 0, len(segment.Mentions))
		for _, mention := range segment.Mentions {
			atNames = append(atNames, "@"+mention.Name)
		}
		lines = append(lines, strings.Join(atNames, " "))
		for _, seq := range segment.RowSeqs {
			row := batch.findRow(seq)
			if row != nil {
				lines = append(lines, row.DisplayLine())
			}
		}
	}
	lines = append(lines, GroupReplyFooter)

	now := e.now()
	version := len(batch.GroupMessages) + 1
	message := GroupMessage{
		ID:             fmt.Sprintf("%s-group-v%d", batch.ID, version),
		BatchID:        batch.ID,
		Version:        version,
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
	batch.GroupMessages = append(batch.GroupMessages, message)
	batch.markStatus()
	batch.addAudit(now, "group_message_generated", fmt.Sprintf(
		"version=%d message_id=%s sendable=%t rows=%d", version, message.ID, message.Sendable, len(batch.Rows),
	))
	e.State.UpdatedAt = now
	return &batch.GroupMessages[len(batch.GroupMessages)-1], nil
}

func (b *Batch) renderSegments() ([]MessageSegment, []PersonMention, []string) {
	return b.renderSegmentsForRows(b.Rows)
}

func (b *Batch) renderSegmentsForRows(rows []Row) ([]MessageSegment, []PersonMention, []string) {
	var segments []MessageSegment
	var mentionNames []string
	seenMention := map[string]bool{}
	warnings := []string{}
	addMention := func(name string) []PersonMention {
		name = strings.TrimSpace(name)
		if name == "" {
			return nil
		}
		person, ok := b.personByName(name)
		mention := PersonMention{Name: name}
		if ok {
			mention.Name = strings.TrimSpace(person.Name)
			mention.DingTalkID = strings.TrimSpace(person.DingTalkID)
		}
		if !ok || mention.DingTalkID == "" {
			warnings = append(warnings, fmt.Sprintf("missing DingTalk ID for %s", mention.Name))
		}
		if !seenMention[mention.Name] {
			seenMention[mention.Name] = true
			mentionNames = append(mentionNames, mention.Name)
		}
		return []PersonMention{mention}
	}

	for _, row := range rows {
		pending := row.Status == RowPendingClaim && row.Owner == ""
		sameSegment := false
		if len(segments) > 0 {
			lastSegment := segments[len(segments)-1]
			switch {
			case pending && lastSegment.Pending:
				sameSegment = sameMentionNames(lastSegment.Mentions, row.Claimers)
			case !pending && !lastSegment.Pending:
				sameSegment = lastSegment.Owner == row.Owner
			}
		}
		if !sameSegment {
			segment := MessageSegment{Owner: row.Owner, Pending: pending}
			if pending {
				for _, claimer := range row.Claimers {
					segment.Mentions = append(segment.Mentions, addMention(claimer)...)
				}
			} else {
				segment.Mentions = append(segment.Mentions, addMention(row.Owner)...)
			}
			segments = append(segments, segment)
		}
		last := &segments[len(segments)-1]
		last.RowSeqs = append(last.RowSeqs, row.Seq)
	}

	mentions := make([]PersonMention, 0, len(mentionNames))
	for _, name := range mentionNames {
		person, ok := b.personByName(name)
		mention := PersonMention{Name: name}
		if ok {
			mention.Name = strings.TrimSpace(person.Name)
			mention.DingTalkID = strings.TrimSpace(person.DingTalkID)
		}
		mentions = append(mentions, mention)
	}
	sort.SliceStable(mentions, func(i, j int) bool { return mentions[i].Name < mentions[j].Name })
	return segments, mentions, uniqueStrings(warnings)
}

func sameMentionNames(mentions []PersonMention, names []string) bool {
	if len(mentions) != len(names) {
		return false
	}
	for i, mention := range mentions {
		if mention.Name != strings.TrimSpace(names[i]) {
			return false
		}
	}
	return true
}

func uniqueStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}
