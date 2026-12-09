package businessattribution

import (
	"errors"
	"fmt"
	"strings"
)

const (
	CodeInvalidInput     = "invalid_input"
	CodeOCRFailClosed    = "ocr_fail_closed"
	CodeDuplicateBatch   = "duplicate_batch"
	CodeAmbiguousBatch   = "ambiguous_batch"
	CodeNoActiveBatch    = "no_active_batch"
	CodeInvalidReply     = "invalid_reply"
	CodeReminderLimit    = "reminder_limit"
	CodeReminderRequired = "reminder_required"
	CodeUnresolved       = "unresolved_rows"
	CodeExternalDisabled = "external_disabled"
	CodeStateInvalid     = "state_invalid"
	CodeIngressRejected  = "ingress_rejected"
)

// WorkflowError carries a stable machine-readable code and human-readable
// details. Validation errors aggregate every issue so a fail-closed import does
// not reveal only the first missing OCR field.
type WorkflowError struct {
	Code    string   `json:"code"`
	Message string   `json:"message"`
	Details []string `json:"details,omitempty"`
}

func (e *WorkflowError) Error() string {
	if len(e.Details) == 0 {
		return e.Message
	}
	return fmt.Sprintf("%s: %s", e.Message, strings.Join(e.Details, "; "))
}

func workflowError(code, message string, details ...string) error {
	return &WorkflowError{Code: code, Message: message, Details: details}
}

func ErrorCode(err error) string {
	var target *WorkflowError
	if errors.As(err, &target) {
		return target.Code
	}
	return ""
}

var (
	ErrExternalAdapterDisabled = &WorkflowError{
		Code:    CodeExternalDisabled,
		Message: "external DingTalk adapter is disabled",
		Details: []string{"this implementation is dry-run only and never sends messages or writes business data"},
	}
)
