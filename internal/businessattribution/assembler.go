package businessattribution

import (
	"context"
	"fmt"
	"strings"
)

type BatchProfile struct {
	PartnerMaster []PartnerMasterEntry `json:"partner_master"`
	FollowUps     []FollowUpRecord     `json:"follow_ups"`
	People        []Person             `json:"people"`
	Policy        *Policy              `json:"policy,omitempty"`
}

type SalesSuggestionRule struct {
	Partner  string `json:"partner"`
	Project  string `json:"project"`
	Sales    string `json:"sales"`
	Source   string `json:"source"`
	Evidence string `json:"evidence"`
}

type SalesSuggestion struct {
	Sales    string
	Source   string
	Evidence string
}

type SalesSuggestionResolver interface {
	Resolve(ctx context.Context, row OCRFieldRow) (SalesSuggestion, error)
}

type StaticSuggestionResolver struct {
	Rules []SalesSuggestionRule
}

func (r StaticSuggestionResolver) Resolve(_ context.Context, row OCRFieldRow) (SalesSuggestion, error) {
	var matches []SalesSuggestionRule
	for _, rule := range r.Rules {
		if strings.TrimSpace(rule.Partner) == strings.TrimSpace(row.Partner) && strings.TrimSpace(rule.Project) == strings.TrimSpace(row.Project) {
			matches = append(matches, rule)
		}
	}
	if len(matches) == 0 {
		return SalesSuggestion{}, workflowError(CodeInvalidInput, "no read-only sales suggestion for OCR row", fmt.Sprintf(
			"seq=%d partner=%s project=%s", row.Seq, row.Partner, row.Project,
		))
	}
	first := matches[0]
	for _, match := range matches[1:] {
		if strings.TrimSpace(match.Sales) != strings.TrimSpace(first.Sales) || strings.TrimSpace(match.Source) != strings.TrimSpace(first.Source) {
			return SalesSuggestion{}, workflowError(CodeInvalidInput, "conflicting sales suggestions for OCR row", fmt.Sprintf(
				"seq=%d partner=%s project=%s", row.Seq, row.Partner, row.Project,
			))
		}
	}
	first.Sales = strings.TrimSpace(first.Sales)
	first.Source = strings.TrimSpace(first.Source)
	first.Evidence = strings.TrimSpace(first.Evidence)
	if !usablePerson(first.Sales) || first.Source == "" || first.Evidence == "" {
		return SalesSuggestion{}, workflowError(CodeInvalidInput, "sales suggestion is incomplete", fmt.Sprintf("seq=%d", row.Seq))
	}
	return SalesSuggestion{Sales: first.Sales, Source: first.Source, Evidence: first.Evidence}, nil
}

// AssembleImportInput joins OCR output with the exact partner profile and a
// read-only sales suggestion resolver. It never guesses a missing suggestion.
func AssembleImportInput(ctx context.Context, draft BatchDraft, profile BatchProfile, resolver SalesSuggestionResolver) (ImportInput, error) {
	if draft.BatchID == "" || len(draft.Rows) != draft.ExpectedRows {
		return ImportInput{}, workflowError(CodeInvalidInput, "OCR batch draft is incomplete")
	}
	if resolver == nil {
		return ImportInput{}, workflowError(CodeInvalidInput, "sales suggestion resolver is required")
	}
	if len(draft.UnknownFields) > 0 {
		return ImportInput{}, workflowError(CodeOCRFailClosed, "OCR batch draft has unknown fields", draft.UnknownFields...)
	}
	ocrRows := make([]OCRRow, 0, len(draft.Rows))
	for _, row := range draft.Rows {
		suggestion, err := resolver.Resolve(ctx, row)
		if err != nil {
			return ImportInput{}, err
		}
		ocrRows = append(ocrRows, OCRRow{
			Seq:                row.Seq,
			Region:             row.Region,
			Project:            row.Project,
			Partner:            row.Partner,
			Confidence:         row.Confidence,
			RawText:            row.RawText,
			SuggestedSales:     suggestion.Sales,
			SuggestionSource:   suggestion.Source,
			SuggestionEvidence: suggestion.Evidence,
		})
	}
	return ImportInput{
		BatchID:       draft.BatchID,
		Source:        draft.Source,
		OCR:           OCRResult{Engine: draft.OCREngine, ImageMessageID: draft.Source.ImageMessageID, Rows: ocrRows, CapturedAt: draft.CapturedAt},
		PartnerMaster: append([]PartnerMasterEntry(nil), profile.PartnerMaster...),
		FollowUps:     append([]FollowUpRecord(nil), profile.FollowUps...),
		People:        clonePeople(profile.People),
		Policy:        profile.Policy,
	}, nil
}

type IngressProfile struct {
	IngressConfig     IngressConfig         `json:"ingress"`
	Table             TableSchema           `json:"ocr_table"`
	OCRCommand        []string              `json:"ocr_command"`
	OCRTimeoutSeconds int                   `json:"ocr_timeout_seconds,omitempty"`
	ImageDir          string                `json:"image_dir"`
	MaxImageBytes     int64                 `json:"max_image_bytes,omitempty"`
	BatchProfile      BatchProfile          `json:"batch_profile"`
	SalesSuggestions  []SalesSuggestionRule `json:"sales_suggestions"`
}
