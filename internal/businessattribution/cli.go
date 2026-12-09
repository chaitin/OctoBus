package businessattribution

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type cliOptions struct {
	statePath string
	json      bool
	now       string
}

// NewCommand returns the deterministic dry-run CLI. It never constructs an
// enabled external adapter and never sends DingTalk messages.
func NewCommand() *cobra.Command {
	opts := &cliOptions{}
	cmd := &cobra.Command{
		Use:   "attribution",
		Short: "Run the dry-run order attribution workflow",
		Long: "Ingest authorized Wang Jiumei private DingTalk callbacks, require the immediately following image, " +
			"download and OCR it, validate routes, render unsent group messages, ingest manager replies, prepare one reminder, " +
			"and generate the Shujian confirmation package. All external send adapters remain disabled.",
	}
	cmd.PersistentFlags().StringVar(&opts.statePath, "state", ".state/business-attribution.json", "local private JSON state path")
	cmd.PersistentFlags().BoolVar(&opts.json, "json", false, "print machine-readable JSON")
	cmd.PersistentFlags().StringVar(&opts.now, "now", "", "fixed RFC3339 time for deterministic dry-run output")

	cmd.AddCommand(
		importCommand(opts),
		ingressCommand(opts),
		generateCommand(opts),
		replyCommand(opts),
		remindCommand(opts),
		packageCommand(opts),
		confirmCommand(opts),
		showCommand(opts),
	)
	return cmd
}

func importCommand(opts *cliOptions) *cobra.Command {
	var inputPath string
	cmd := &cobra.Command{
		Use:   "import",
		Short: "Import and validate one batch fixture",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			raw, err := os.ReadFile(inputPath)
			if err != nil {
				return fmt.Errorf("read import input: %w", err)
			}
			var input ImportInput
			if err := decodeStrictJSON(raw, &input); err != nil {
				return fmt.Errorf("decode import input: %w", err)
			}
			engine, err := loadEngine(opts)
			if err != nil {
				return err
			}
			batch, err := engine.ImportBatch(input)
			if err != nil {
				return err
			}
			if err := SaveState(opts.statePath, engine.State); err != nil {
				return err
			}
			if opts.json {
				return writeJSON(cmd.OutOrStdout(), batch)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "imported batch %s (%d rows)\n", batch.ID, len(batch.Rows))
			return err
		},
	}
	cmd.Flags().StringVar(&inputPath, "input", "", "JSON batch fixture path")
	_ = cmd.MarkFlagRequired("input")
	return cmd
}

func ingressCommand(opts *cliOptions) *cobra.Command {
	var profilePath, eventPath, rawPath, imagePath, ingressStatePath string
	cmd := &cobra.Command{
		Use:   "ingest",
		Short: "Ingest one private DingTalk event and OCR the immediately following image",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			profileRaw, err := os.ReadFile(profilePath)
			if err != nil {
				return fmt.Errorf("read ingress profile: %w", err)
			}
			var profile IngressProfile
			if err := decodeStrictJSON(profileRaw, &profile); err != nil {
				return fmt.Errorf("decode ingress profile: %w", err)
			}
			var event PrivateMessageEvent
			if eventPath != "" {
				eventRaw, err := os.ReadFile(eventPath)
				if err != nil {
					return fmt.Errorf("read ingress event: %w", err)
				}
				if err := decodeStrictJSON(eventRaw, &event); err != nil {
					return fmt.Errorf("decode ingress event: %w", err)
				}
			} else {
				eventRaw, err := os.ReadFile(rawPath)
				if err != nil {
					return fmt.Errorf("read DingTalk raw event: %w", err)
				}
				event, err = ParseDingTalkPrivateEvent(eventRaw, time.Time{})
				if err != nil {
					return err
				}
			}
			ingressState, err := LoadIngressState(ingressStatePath)
			if err != nil {
				return err
			}
			engine, err := loadEngine(opts)
			if err != nil {
				return err
			}
			imageDir := strings.TrimSpace(profile.ImageDir)
			if imageDir == "" {
				imageDir = filepath.Join(filepath.Dir(ingressStatePath), "images")
			}
			maxBytes := profile.MaxImageBytes
			if maxBytes <= 0 {
				maxBytes = DefaultMaxImageBytes
			}
			var downloader ImageDownloader
			if imagePath != "" {
				downloader = LocalImageDownloader{Path: imagePath, ImageDir: imageDir, MaxBytes: maxBytes}
			} else {
				downloader = &DingTalkImageDownloader{
					ClientID:     os.Getenv("DINGTALK_CLIENT_ID"),
					ClientSecret: os.Getenv("DINGTALK_CLIENT_SECRET"),
					RobotCode:    os.Getenv("DINGTALK_ROBOT_CODE"),
					ImageDir:     imageDir,
					MaxBytes:     maxBytes,
				}
			}
			ocrTimeout := time.Duration(profile.OCRTimeoutSeconds) * time.Second
			ingress := &PrivateBatchIngress{
				Config:     profile.IngressConfig,
				State:      ingressState,
				Downloader: downloader,
				OCR:        CommandOCRProvider{Command: profile.OCRCommand, Timeout: ocrTimeout},
				Table:      profile.Table,
				Now:        engine.Now,
			}
			result, handleErr := ingress.Handle(cmd.Context(), event)
			if handleErr != nil {
				if saveErr := SaveIngressState(ingressStatePath, ingress.State); saveErr != nil {
					return fmt.Errorf("%v; save ingress state: %w", handleErr, saveErr)
				}
				return handleErr
			}
			var batch *Batch
			var draft *BatchDraft
			if result.Outcome == IngressImageAccepted {
				draft = result.BatchDraft
				input, err := AssembleImportInput(cmd.Context(), *draft, profile.BatchProfile, StaticSuggestionResolver{Rules: profile.SalesSuggestions})
				if err != nil {
					if saveErr := SaveIngressState(ingressStatePath, ingress.State); saveErr != nil {
						return fmt.Errorf("%v; save ingress state: %w", err, saveErr)
					}
					return err
				}
				batch, err = engine.ImportBatch(input)
				if err != nil {
					if saveErr := SaveIngressState(ingressStatePath, ingress.State); saveErr != nil {
						return fmt.Errorf("%v; save ingress state: %w", err, saveErr)
					}
					return err
				}
				if err := SaveState(opts.statePath, engine.State); err != nil {
					return err
				}
			}
			if err := SaveIngressState(ingressStatePath, ingress.State); err != nil {
				return err
			}
			if result.Outcome == IngressRejected {
				return workflowError(CodeIngressRejected, "private image ingress rejected the event", result.Reason)
			}
			if opts.json {
				return writeJSON(cmd.OutOrStdout(), struct {
					Outcome IngressOutcome `json:"outcome"`
					Batch   *Batch         `json:"batch,omitempty"`
					Draft   *BatchDraft    `json:"batch_draft,omitempty"`
				}{Outcome: result.Outcome, Batch: batch, Draft: draft})
			}
			switch result.Outcome {
			case IngressArmed:
				_, err = fmt.Fprintln(cmd.OutOrStdout(), "armed: waiting for the immediately following image")
			case IngressImageAccepted:
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "imported batch %s (%d rows) from %s\n", batch.ID, len(batch.Rows), draft.OCREngine)
			case IngressIgnored:
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "ignored: %s\n", result.Reason)
			}
			return err
		},
	}
	cmd.Flags().StringVar(&profilePath, "profile", "", "private ingress/OCR profile JSON")
	cmd.Flags().StringVar(&eventPath, "event", "", "normalized private message event JSON")
	cmd.Flags().StringVar(&rawPath, "dingtalk-raw", "", "raw authorized DingTalk callback JSON")
	cmd.Flags().StringVar(&imagePath, "image", "", "local image path for manual/dry-run ingestion")
	cmd.Flags().StringVar(&ingressStatePath, "ingress-state", ".state/business-attribution-ingress.json", "private ingress state path")
	_ = cmd.MarkFlagRequired("profile")
	cmd.MarkFlagsOneRequired("event", "dingtalk-raw")
	cmd.MarkFlagsMutuallyExclusive("event", "dingtalk-raw")
	return cmd
}

func generateCommand(opts *cliOptions) *cobra.Command {
	var batchID string
	cmd := &cobra.Command{
		Use:   "generate",
		Short: "Render one unsent group-message draft",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			engine, err := loadEngine(opts)
			if err != nil {
				return err
			}
			message, err := engine.GenerateGroupMessage(batchID)
			if err != nil {
				return err
			}
			if err := SaveState(opts.statePath, engine.State); err != nil {
				return err
			}
			if opts.json {
				return writeJSON(cmd.OutOrStdout(), message)
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), message.Text)
			return err
		},
	}
	cmd.Flags().StringVar(&batchID, "batch", "", "batch id")
	_ = cmd.MarkFlagRequired("batch")
	return cmd
}

func replyCommand(opts *cliOptions) *cobra.Command {
	var senderID, senderName, conversationID, text, quote, messageID, receivedAt string
	cmd := &cobra.Command{
		Use:   "reply",
		Short: "Ingest one manager reply bound to an active batch message",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			engine, err := loadEngine(opts)
			if err != nil {
				return err
			}
			input := GroupReplyInput{
				MessageID:       messageID,
				ConversationID:  conversationID,
				SenderID:        senderID,
				SenderName:      senderName,
				Text:            text,
				QuotedMessageID: quote,
			}
			if receivedAt != "" {
				parsed, parseErr := time.Parse(time.RFC3339, receivedAt)
				if parseErr != nil {
					return fmt.Errorf("parse --received-at: %w", parseErr)
				}
				input.ReceivedAt = parsed
			}
			reply, err := engine.IngestGroupReply(input)
			if err != nil {
				return err
			}
			if err := SaveState(opts.statePath, engine.State); err != nil {
				return err
			}
			if opts.json {
				return writeJSON(cmd.OutOrStdout(), reply)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s: %s seqs=%v\n", reply.CanonicalSender, reply.Outcome, reply.AffectedSeqs)
			if len(reply.Conflicts) > 0 {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "conflicts: %s\n", strings.Join(reply.Conflicts, "; "))
			}
			return err
		},
	}
	cmd.Flags().StringVar(&messageID, "message-id", "", "reply message id")
	cmd.Flags().StringVar(&conversationID, "conversation", "", "authorized group conversation id")
	cmd.Flags().StringVar(&senderID, "sender-id", "", "reply sender DingTalk id")
	cmd.Flags().StringVar(&senderName, "sender", "", "reply sender display name")
	cmd.Flags().StringVar(&text, "text", "", "exact reply text")
	cmd.Flags().StringVar(&quote, "quote", "", "quoted 单找找 group message id (required when multiple batches are active)")
	cmd.Flags().StringVar(&receivedAt, "received-at", "", "RFC3339 reply time; defaults to --now or current time")
	_ = cmd.MarkFlagRequired("message-id")
	_ = cmd.MarkFlagRequired("conversation")
	_ = cmd.MarkFlagRequired("text")
	return cmd
}

func remindCommand(opts *cliOptions) *cobra.Command {
	var batchID string
	cmd := &cobra.Command{
		Use:   "remind",
		Short: "Prepare the single unsent reminder for unresolved rows",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			engine, err := loadEngine(opts)
			if err != nil {
				return err
			}
			reminder, err := engine.PrepareReminder(batchID)
			if err != nil {
				return err
			}
			if err := SaveState(opts.statePath, engine.State); err != nil {
				return err
			}
			if opts.json {
				return writeJSON(cmd.OutOrStdout(), reminder)
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), reminder.GroupMessage.Text)
			return err
		},
	}
	cmd.Flags().StringVar(&batchID, "batch", "", "batch id")
	_ = cmd.MarkFlagRequired("batch")
	return cmd
}

func packageCommand(opts *cliOptions) *cobra.Command {
	var batchID string
	cmd := &cobra.Command{
		Use:   "package",
		Short: "Generate the unsent Shujian confirmation package",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			engine, err := loadEngine(opts)
			if err != nil {
				return err
			}
			pkg, err := engine.BuildShujianPackage(batchID)
			if err != nil {
				return err
			}
			if err := SaveState(opts.statePath, engine.State); err != nil {
				return err
			}
			if opts.json {
				return writeJSON(cmd.OutOrStdout(), pkg)
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), pkg.ProposedFinalText)
			return err
		},
	}
	cmd.Flags().StringVar(&batchID, "batch", "", "batch id")
	_ = cmd.MarkFlagRequired("batch")
	return cmd
}

func confirmCommand(opts *cliOptions) *cobra.Command {
	var batchID, actor, messageID, text string
	cmd := &cobra.Command{
		Use:   "confirm-shujian",
		Short: "Record Shujian's confirmation and generate the final text without sending it",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			engine, err := loadEngine(opts)
			if err != nil {
				return err
			}
			batch, err := engine.ConfirmShujian(batchID, actor, messageID, text)
			if err != nil {
				return err
			}
			if err := SaveState(opts.statePath, engine.State); err != nil {
				return err
			}
			if opts.json {
				return writeJSON(cmd.OutOrStdout(), batch)
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), batch.FinalText)
			return err
		},
	}
	cmd.Flags().StringVar(&batchID, "batch", "", "batch id")
	cmd.Flags().StringVar(&actor, "actor", ShujianName, "confirming actor")
	cmd.Flags().StringVar(&messageID, "message-id", "", "Shujian confirmation message id")
	cmd.Flags().StringVar(&text, "text", "确认", "exact confirmation text")
	_ = cmd.MarkFlagRequired("batch")
	_ = cmd.MarkFlagRequired("message-id")
	return cmd
}

func showCommand(opts *cliOptions) *cobra.Command {
	var batchID string
	cmd := &cobra.Command{
		Use:   "show",
		Short: "Show the local batch state and audit trail",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			state, err := LoadState(opts.statePath)
			if err != nil {
				return err
			}
			if opts.json || batchID != "" {
				if batchID != "" {
					batch, ok := state.Batches[batchID]
					if !ok {
						return workflowError(CodeInvalidInput, "batch not found", batchID)
					}
					return writeJSON(cmd.OutOrStdout(), batch)
				}
				return writeJSON(cmd.OutOrStdout(), state)
			}
			for id, batch := range state.Batches {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%d rows\n", id, batch.Status, len(batch.Rows))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&batchID, "batch", "", "batch id")
	return cmd
}

func loadEngine(opts *cliOptions) (*Engine, error) {
	state, err := LoadState(opts.statePath)
	if err != nil {
		return nil, err
	}
	engine := NewEngine(state)
	if opts.now != "" {
		fixed, err := time.Parse(time.RFC3339, opts.now)
		if err != nil {
			return nil, fmt.Errorf("parse --now: %w", err)
		}
		engine.Now = func() time.Time { return fixed }
	}
	return engine, nil
}

func writeJSON(w io.Writer, value any) error {
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	encoder.SetEscapeHTML(false)
	return encoder.Encode(value)
}
