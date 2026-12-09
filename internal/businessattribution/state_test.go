package businessattribution

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStateSaveLoadAndPermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "state.json")
	state := NewState()
	batch := mustImport(t, newTestEngine(), singleRowInput("state-save", "程健"))
	state.Batches[batch.ID] = batch
	state.UpdatedAt = testNow
	if err := SaveState(path, state); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode=%o want 0600", info.Mode().Perm())
	}
	loaded, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.SchemaVersion != StateSchemaVersion || loaded.Batches["state-save"] == nil {
		t.Fatalf("unexpected loaded state: %+v", loaded)
	}
	if loaded.Batches["state-save"].Rows[0].InternalKey != "state-save|江苏|1" {
		t.Fatalf("internal key lost: %+v", loaded.Batches["state-save"].Rows[0])
	}
}

func TestLoadStateMissingStartsFreshAndFailsClosedOnCorruption(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.json")
	state, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if state.SchemaVersion != StateSchemaVersion || state.Batches == nil {
		t.Fatalf("fresh state=%+v", state)
	}

	cases := []struct {
		name string
		raw  string
		want string
	}{
		{name: "malformed", raw: "{", want: "decode attribution state"},
		{name: "unknown field", raw: `{"schema_version":1,"batches":{},"token":"secret"}`, want: "unknown field"},
		{name: "old schema", raw: `{"schema_version":0,"batches":{}}`, want: "unsupported attribution state schema"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.json")
			if err := os.WriteFile(path, []byte(tc.raw), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := LoadState(path)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err=%v want %q", err, tc.want)
			}
		})
	}
}

func TestSaveStateValidationAndFailurePaths(t *testing.T) {
	if err := SaveState("state.json", nil); err == nil || ErrorCode(err) != CodeStateInvalid {
		t.Fatalf("nil state err=%v", err)
	}
	parentFile := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(parentFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SaveState(filepath.Join(parentFile, "state.json"), NewState()); err == nil {
		t.Fatal("expected mkdir failure")
	}
	if _, err := LoadState(parentFile); err == nil {
		t.Fatal("expected read-directory failure")
	}
}

func TestNewEngineDefaultsAndNow(t *testing.T) {
	engine := NewEngine(nil)
	if engine.State == nil || engine.State.Batches == nil {
		t.Fatal("default state missing")
	}
	before := time.Now().UTC().Add(-time.Second)
	now := engine.now()
	after := time.Now().UTC().Add(time.Second)
	if now.Before(before) || now.After(after) {
		t.Fatalf("now=%s outside expected range", now)
	}
}

func TestDisabledExternalAdapterFailsClosed(t *testing.T) {
	adapter := DisabledExternalAdapter{}
	if _, err := adapter.ReceivePrivateBatch(t.Context()); err == nil || ErrorCode(err) != CodeExternalDisabled {
		t.Fatalf("receive batch err=%v", err)
	}
	if _, err := adapter.ReceiveGroupReply(t.Context()); err == nil || ErrorCode(err) != CodeExternalDisabled {
		t.Fatalf("receive reply err=%v", err)
	}
	if err := adapter.SendGroupMessage(t.Context(), GroupMessage{}); err == nil || ErrorCode(err) != CodeExternalDisabled {
		t.Fatalf("send group err=%v", err)
	}
	if err := adapter.SendReminder(t.Context(), Reminder{}); err == nil || ErrorCode(err) != CodeExternalDisabled {
		t.Fatalf("send reminder err=%v", err)
	}
}

func TestWorkflowErrorFormattingAndStateJSON(t *testing.T) {
	err := workflowError("x", "message")
	if err.Error() != "message" || ErrorCode(err) != "x" {
		t.Fatalf("simple error=%v", err)
	}
	err = workflowError("x", "message", "a", "b")
	if err.Error() != "message: a; b" {
		t.Fatalf("detail error=%v", err)
	}
	if ErrorCode(os.ErrNotExist) != "" {
		t.Fatal("standard error should not have workflow code")
	}
	raw, marshalErr := json.Marshal(err)
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	if !strings.Contains(string(raw), `"code":"x"`) || !strings.Contains(string(raw), `"details"`) {
		t.Fatalf("marshaled error=%s", raw)
	}
}
