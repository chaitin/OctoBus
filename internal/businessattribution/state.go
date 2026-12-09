package businessattribution

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// LoadState reads the local dry-run state. A missing file is treated as a new
// state so the first CLI import is straightforward; malformed or future-schema
// files fail closed.
func LoadState(path string) (*State, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return NewState(), nil
	}
	if err != nil {
		return nil, fmt.Errorf("read attribution state: %w", err)
	}
	var state State
	if err := decodeStrictJSON(raw, &state); err != nil {
		return nil, fmt.Errorf("decode attribution state: %w", err)
	}
	if state.SchemaVersion != StateSchemaVersion {
		return nil, workflowError(CodeStateInvalid, "unsupported attribution state schema", fmt.Sprintf(
			"got %d want %d", state.SchemaVersion, StateSchemaVersion,
		))
	}
	if state.Batches == nil {
		state.Batches = map[string]*Batch{}
	}
	return &state, nil
}

func decodeStrictJSON(raw []byte, value any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return err
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("multiple JSON values are not allowed")
		}
		return err
	}
	return nil
}

// SaveState writes a private local audit state atomically. The state can contain
// internal names and reply text, so the file mode is 0600 and the directory is
// created as 0700.
func SaveState(path string, state *State) error {
	if state == nil {
		return workflowError(CodeStateInvalid, "cannot save nil attribution state")
	}
	state.SchemaVersion = StateSchemaVersion
	return savePrivateJSON(path, state)
}

func savePrivateJSON(path string, value any) error {
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("encode private JSON state: %w", err)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create private state dir: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".business-attribution-*.tmp")
	if err != nil {
		return fmt.Errorf("create private state temp file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return fmt.Errorf("chmod private state: %w", err)
	}
	if _, err := tmp.Write(raw); err != nil {
		cleanup()
		return fmt.Errorf("write private state: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("sync private state: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("close private state: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("replace private state: %w", err)
	}
	return nil
}
