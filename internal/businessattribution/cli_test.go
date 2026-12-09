package businessattribution

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAttributionCLIEndToEndDryRun(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	base := []string{"--state", statePath, "--now", "2026-12-09T02:00:00Z"}

	out, err := runAttribution(t, append(base, "--json", "import", "--input", "testdata/today-six.json")...)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `"id": "wang-jiumei-2026-12-09"`) {
		t.Fatalf("import output=%s", out)
	}

	out, err = runAttribution(t, append(base, "--json", "generate", "--batch", "wang-jiumei-2026-12-09")...)
	if err != nil {
		t.Fatal(err)
	}
	var message GroupMessage
	if err := json.Unmarshal([]byte(out), &message); err != nil {
		t.Fatal(err)
	}
	if message.ID == "" || !message.Sendable {
		t.Fatalf("message=%+v", message)
	}

	out, err = runAttribution(t, append(base,
		"--json", "reply",
		"--message-id", "cli-reply-cheng",
		"--conversation", "fixture-group-attribution",
		"--sender-id", "fixture-user-cheng-jian",
		"--sender", "程健",
		"--text", "同意",
		"--quote", message.ID,
		"--received-at", "2026-12-09T02:01:00Z",
	)...)
	if err != nil {
		t.Fatal(err)
	}
	var chengReply GroupReply
	if err := json.Unmarshal([]byte(out), &chengReply); err != nil {
		t.Fatal(err)
	}
	if chengReply.Outcome != "agreed" || len(chengReply.AffectedSeqs) != 1 {
		t.Fatalf("cheng reply=%+v", chengReply)
	}

	out, err = runAttribution(t, append(base, "--json", "remind", "--batch", "wang-jiumei-2026-12-09")...)
	if err != nil {
		t.Fatal(err)
	}
	var reminder Reminder
	if err := json.Unmarshal([]byte(out), &reminder); err != nil {
		t.Fatal(err)
	}
	if len(reminder.MissingSeqs) != 5 {
		t.Fatalf("reminder=%+v", reminder)
	}

	out, err = runAttribution(t, append(base, "package", "--batch", "wang-jiumei-2026-12-09")...)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "1 渗透检查") || !strings.Contains(out, "2 无锋AI测试") {
		t.Fatalf("package human output=%s", out)
	}

	out, err = runAttribution(t, append(base,
		"--json", "reply",
		"--message-id", "cli-reply-zheng",
		"--conversation", "fixture-group-attribution",
		"--sender-id", "fixture-user-zheng-jun",
		"--sender", "郑珺",
		"--text", "同意",
		"--quote", message.ID,
	)...)
	if err != nil {
		t.Fatal(err)
	}
	var zhengReply GroupReply
	if err := json.Unmarshal([]byte(out), &zhengReply); err != nil {
		t.Fatal(err)
	}
	if zhengReply.Outcome != "agreed" || len(zhengReply.AffectedSeqs) != 5 {
		t.Fatalf("zheng reply=%+v", zhengReply)
	}

	out, err = runAttribution(t, append(base, "--json", "package", "--batch", "wang-jiumei-2026-12-09")...)
	if err != nil {
		t.Fatal(err)
	}
	var pkg ShujianPackage
	if err := json.Unmarshal([]byte(out), &pkg); err != nil {
		t.Fatal(err)
	}
	if !pkg.CanConfirm || len(pkg.Missing) != 0 {
		t.Fatalf("package=%+v", pkg)
	}

	out, err = runAttribution(t, append(base,
		"--json", "confirm-shujian",
		"--batch", "wang-jiumei-2026-12-09",
		"--actor", "束箭",
		"--message-id", "cli-shu-confirm",
		"--text", "确认",
	)...)
	if err != nil {
		t.Fatal(err)
	}
	var confirmed Batch
	if err := json.Unmarshal([]byte(out), &confirmed); err != nil {
		t.Fatal(err)
	}
	if confirmed.Status != BatchShujianConfirmed || confirmed.FinalText == "" {
		t.Fatalf("confirmed=%+v", confirmed)
	}

	out, err = runAttribution(t, append(base, "--json", "show", "--batch", "wang-jiumei-2026-12-09")...)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `"audit"`) || !strings.Contains(out, `"final_text"`) {
		t.Fatalf("show batch output=%s", out)
	}
	out, err = runAttribution(t, append(base, "show")...)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "wang-jiumei-2026-12-09") || !strings.Contains(out, "shujian_confirmed") {
		t.Fatalf("show human output=%s", out)
	}
}

func TestAttributionCLIHumanPathsAndValidationErrors(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	inputPath := filepath.Join(t.TempDir(), "one.json")
	input := singleRowInput("cli-human", "程健")
	raw, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inputPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	base := []string{"--state", statePath, "--now", "2026-12-09T02:00:00Z"}

	out, err := runAttribution(t, append(base, "import", "--input", inputPath)...)
	if err != nil || !strings.Contains(out, "imported batch cli-human") {
		t.Fatalf("import out=%s err=%v", out, err)
	}
	out, err = runAttribution(t, append(base, "generate", "--batch", "cli-human")...)
	if err != nil || !strings.Contains(out, "1 测试项目") {
		t.Fatalf("generate out=%s err=%v", out, err)
	}
	out, err = runAttribution(t, append(base,
		"reply",
		"--message-id", "cli-human-reply",
		"--conversation", "group-fixture",
		"--sender", "程健",
		"--text", "同意",
	)...)
	if err != nil || !strings.Contains(out, "程健: agreed") {
		t.Fatalf("reply out=%s err=%v", out, err)
	}
	out, err = runAttribution(t, append(base, "show", "--batch", "cli-human")...)
	if err != nil || !strings.Contains(out, `"id": "cli-human"`) {
		t.Fatalf("show batch out=%s err=%v", out, err)
	}
	out, err = runAttribution(t, append(base, "package", "--batch", "cli-human")...)
	if err != nil || !strings.Contains(out, "测试项目") {
		t.Fatalf("package out=%s err=%v", out, err)
	}
	out, err = runAttribution(t, append(base,
		"confirm-shujian",
		"--batch", "cli-human",
		"--message-id", "cli-human-shu",
	)...)
	if err != nil || !strings.Contains(out, "测试项目") {
		t.Fatalf("confirm out=%s err=%v", out, err)
	}

	if _, err := runAttribution(t, append(base, "--json", "import", "--input", inputPath)...); err == nil {
		t.Fatal("duplicate import should fail")
	}
	if _, err := runAttribution(t, "--state", statePath, "--now", "bad", "generate", "--batch", "cli-human"); err == nil {
		t.Fatal("bad --now should fail")
	}
	if _, err := runAttribution(t, append(base, "--json", "show")...); err != nil {
		t.Fatal(err)
	}
	if _, err := runAttribution(t, "--state", statePath, "show", "--batch", "missing"); err == nil {
		t.Fatal("missing batch should fail")
	}
	if _, err := runAttribution(t, append(base,
		"reply",
		"--message-id", "bad-time",
		"--conversation", "group-fixture",
		"--sender", "程健",
		"--text", "同意",
		"--received-at", "bad",
	)...); err == nil {
		t.Fatal("bad received-at should fail")
	}
	if _, err := runAttribution(t, append(base, "import", "--input", filepath.Join(t.TempDir(), "missing.json"))...); err == nil {
		t.Fatal("missing input should fail")
	}
	invalidJSON := filepath.Join(t.TempDir(), "invalid.json")
	if err := os.WriteFile(invalidJSON, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runAttribution(t, append(base, "import", "--input", invalidJSON)...); err == nil {
		t.Fatal("invalid input JSON should fail")
	}
}

func runAttribution(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var output bytes.Buffer
	cmd := NewCommand()
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return output.String(), err
}
