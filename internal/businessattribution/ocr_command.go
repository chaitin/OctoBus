package businessattribution

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"strings"
	"time"
)

type CommandOCRProvider struct {
	Command []string
	Timeout time.Duration
}

func (p CommandOCRProvider) Recognize(ctx context.Context, image DownloadedImage) (OCRDocument, error) {
	if len(p.Command) == 0 || strings.TrimSpace(p.Command[0]) == "" {
		return OCRDocument{}, workflowError(CodeInvalidInput, "OCR command is required")
	}
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	commandContext, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	args := append(append([]string(nil), p.Command[1:]...), image.Path)
	cmd := exec.CommandContext(commandContext, p.Command[0], args...)
	cmd.Env = append(os.Environ(),
		"ATTRIBUTION_IMAGE_PATH="+image.Path,
		"ATTRIBUTION_IMAGE_SHA256="+image.SHA256,
		"ATTRIBUTION_IMAGE_CONTENT_TYPE="+image.ContentType,
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if commandContext.Err() == context.DeadlineExceeded {
			return OCRDocument{}, workflowError(CodeInvalidInput, "OCR command timed out", timeout.String())
		}
		detail := strings.TrimSpace(stderr.String())
		if len(detail) > 500 {
			detail = detail[:500]
		}
		return OCRDocument{}, workflowError(CodeInvalidInput, "OCR command failed", err.Error(), detail)
	}
	if stdout.Len() > 4<<20 {
		return OCRDocument{}, workflowError(CodeOCRFailClosed, "OCR output exceeds 4 MiB")
	}
	var document OCRDocument
	if err := decodeStrictJSON(stdout.Bytes(), &document); err != nil {
		return OCRDocument{}, workflowError(CodeOCRFailClosed, "OCR command returned invalid JSON", err.Error())
	}
	if strings.TrimSpace(document.Engine) == "" {
		return OCRDocument{}, workflowError(CodeOCRFailClosed, "OCR command returned no engine name")
	}
	return document, nil
}
