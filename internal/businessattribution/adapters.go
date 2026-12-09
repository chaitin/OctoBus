package businessattribution

import (
	"context"
)

// InboundAdapter is the narrow boundary for the existing OctoBus/OpenClaw
// DingTalk bridge. The adapter is responsible for proving that a private
// message from Wang Jiumei was immediately followed by an image, and for
// forwarding that exact image to OCR. It must not scan unrelated screenshots or
// group history.
type InboundAdapter interface {
	ReceivePrivateBatch(ctx context.Context) (ImportInput, error)
	ReceiveGroupReply(ctx context.Context) (GroupReplyInput, error)
}

// OutboundAdapter is the narrow boundary for a future explicitly enabled DWS
// sender. The business engine only marks drafts as Sent through this adapter;
// it never writes Wanzhong or DingTalk business data itself.
type OutboundAdapter interface {
	SendGroupMessage(ctx context.Context, message GroupMessage) error
	SendReminder(ctx context.Context, reminder Reminder) error
}

// DisabledExternalAdapter is the only adapter constructed by this first-phase
// implementation. Every method fails closed.
type DisabledExternalAdapter struct{}

func (DisabledExternalAdapter) ReceivePrivateBatch(context.Context) (ImportInput, error) {
	return ImportInput{}, ErrExternalAdapterDisabled
}

func (DisabledExternalAdapter) ReceiveGroupReply(context.Context) (GroupReplyInput, error) {
	return GroupReplyInput{}, ErrExternalAdapterDisabled
}

func (DisabledExternalAdapter) SendGroupMessage(context.Context, GroupMessage) error {
	return ErrExternalAdapterDisabled
}

func (DisabledExternalAdapter) SendReminder(context.Context, Reminder) error {
	return ErrExternalAdapterDisabled
}

func (e *Engine) batch(batchID string) (*Batch, error) {
	batch, ok := e.State.Batches[batchID]
	if !ok || batch == nil {
		return nil, workflowError(CodeInvalidInput, "batch not found", batchID)
	}
	return batch, nil
}
