// Package checkpoint reads and writes .minig/state.json, the file that lets a
// goal larger than one run's budget continue in the next run.
package checkpoint

import (
	"encoding/json"
	"hash/fnv"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Milestone is one finished or unfinished micro-task.
type Milestone struct {
	ID      string `json:"id,omitempty"`
	Goal    string `json:"goal"`
	Tool    string `json:"tool,omitempty"`
	Summary string `json:"summary,omitempty"`
}

// Verification is the last Verifier verdict.
type Verification struct {
	Confirmed bool   `json:"confirmed"`
	Check     string `json:"check"`
	Tool      string `json:"tool,omitempty"`
	Evidence  string `json:"evidence"`
	At        string `json:"at,omitempty"`
}

// State is the full contents of .minig/state.json.
type State struct {
	PromptHash   string          `json:"prompt_hash"`
	Profile      string          `json:"profile,omitempty"`
	SourceMark   string          `json:"source_mark,omitempty"`
	Verified     map[string]bool `json:"verified,omitempty"`
	Goal         string          `json:"goal,omitempty"`
	Completed    []Milestone     `json:"completed,omitempty"`
	Pending      []Milestone     `json:"pending,omitempty"`
	Verification *Verification   `json:"verification,omitempty"`
	UpdatedAt    string          `json:"updated_at,omitempty"`
}

// Path returns the state file location under root.
func Path(root string) string {
	return filepath.Join(root, ".minig", "state.json")
}

// Load returns the saved state, or an empty state when none is readable.
func Load(root string) State {
	if strings.TrimSpace(root) == "" {
		return State{}
	}
	raw, err := os.ReadFile(Path(root))
	if err != nil {
		return State{}
	}
	var st State
	if err := json.Unmarshal(raw, &st); err != nil {
		return State{}
	}
	return st
}

// Save writes state atomically enough for one process: temp file then rename.
func Save(root string, st State) error {
	dir := filepath.Join(root, ".minig")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	st.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp := Path(root) + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, Path(root))
}

// Hash identifies a goal so a later run can tell whether it is resuming it.
func Hash(goal string) string {
	sum := fnv.New64a()
	_, _ = sum.Write([]byte(strings.TrimSpace(goal)))
	return strconv.FormatUint(sum.Sum64(), 16)
}
