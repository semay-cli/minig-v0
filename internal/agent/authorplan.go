package agent

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// agentPlan is the model's own plan for a large build. The model writes the
// milestones and, when each milestone starts, its steps. Go only stores the
// plan, runs the steps, and enforces the checks.
type agentPlan struct {
	GoalHash string `json:"goal_hash"`
	// Goal is the request the plan was made for, so a short follow-up such as
	// "rerun milestone 17" can resume it.
	Goal       string      `json:"goal,omitempty"`
	APIBase    string      `json:"api_base"`
	Notes      string      `json:"notes"`
	Milestones []milestone `json:"milestones"`
	// Repairs counts typecheck repairs per file across runs.
	Repairs map[string]int `json:"repairs,omitempty"`
	// LastStop is how the previous pass ended; a pass that ends the same way
	// is diagnosed and fixed before the next one. Tried lists those fixes.
	LastStop string   `json:"last_stop,omitempty"`
	Tried    []string `json:"tried,omitempty"`
}

type milestone struct {
	ID       string      `json:"id"`
	Title    string      `json:"title"`
	Goal     string      `json:"goal"`
	Services []string    `json:"services,omitempty"`
	Status   string      `json:"status"` // pending | active | done | attention
	Steps    []agentStep `json:"steps,omitempty"`
	Expanded bool        `json:"expanded"`
	Reviewed bool        `json:"reviewed"`
	Note     string      `json:"note,omitempty"`
}

type agentStep struct {
	ID       string   `json:"id"`
	Type     string   `json:"type"` // command | file
	Path     string   `json:"path,omitempty"`
	Command  string   `json:"command,omitempty"`
	Purpose  string   `json:"purpose"`
	Deps     []string `json:"deps,omitempty"`
	Status   string   `json:"status"` // pending | done | failed | attention
	Attempts int      `json:"attempts,omitempty"`
	Note     string   `json:"note,omitempty"`
}

// Check commands are variables so tests can run the loop without npm.
var (
	tscCommand   = "npx tsc -p tsconfig.app.json --noEmit --pretty false"
	buildCommand = "npm run build"
	lintCommand  = "npm run lint"
)

func agentPlanPath(root string) string { return filepath.Join(root, ".minig", "plan.json") }

func loadAgentPlan(root string) (*agentPlan, bool) {
	raw, err := os.ReadFile(agentPlanPath(root))
	if err != nil {
		return nil, false
	}
	var p agentPlan
	if json.Unmarshal(raw, &p) != nil || len(p.Milestones) == 0 {
		return nil, false
	}
	return &p, true
}

func saveAgentPlan(root string, p *agentPlan) error {
	if err := os.MkdirAll(filepath.Join(root, ".minig"), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(agentPlanPath(root), append(raw, '\n'), 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(root, "TODO.md"), []byte(p.todo()), 0o644)
}

func (p *agentPlan) todo() string {
	var buf strings.Builder
	done := 0
	for _, m := range p.Milestones {
		if m.Status == "done" {
			done++
		}
	}
	fmt.Fprintf(&buf, "# TODO\n\nPlan written by the local model. Milestones done: %d/%d\napi base: %s\n", done, len(p.Milestones), p.APIBase)
	if p.Notes != "" {
		buf.WriteString("\n## Architecture notes\n\n" + p.Notes + "\n")
	}
	for _, m := range p.Milestones {
		fmt.Fprintf(&buf, "\n## [%s] %s — %s\n\n%s\n", mark(m.Status), m.ID, m.Title, m.Goal)
		if len(m.Services) > 0 {
			buf.WriteString("services: " + strings.Join(m.Services, ", ") + "\n")
		}
		if m.Note != "" && m.Status != "done" {
			buf.WriteString("note: " + clip(m.Note, 200) + "\n")
		}
		for _, s := range m.Steps {
			line := fmt.Sprintf("- [%s] %s", mark(s.Status), s.label())
			if s.Note != "" && s.Status != "done" {
				line += " — " + clip(s.Note, 120)
			}
			buf.WriteString(line + "\n")
		}
	}
	return buf.String()
}

func mark(status string) string {
	switch status {
	case "done":
		return "x"
	case "attention", "failed":
		return "!"
	case "active":
		return "~"
	case "skipped":
		return "-"
	default:
		return " "
	}
}

func (s agentStep) label() string {
	if s.Type == "command" {
		return "$ " + s.Command
	}
	return s.Path
}

func (p *agentPlan) done() bool {
	for _, m := range p.Milestones {
		if m.Status != "done" {
			return false
		}
	}
	return true
}

// settled is true when every milestone ran: done or left for the final gate.
func (p *agentPlan) settled() bool {
	for _, m := range p.Milestones {
		if m.Status != "done" && m.Status != "attention" {
			return false
		}
	}
	return true
}

func (p *agentPlan) open(n int) []string {
	var out []string
	for _, m := range p.Milestones {
		if m.Status != "done" && len(out) < n {
			out = append(out, m.ID+" "+m.Title)
		}
	}
	return out
}

// stepFor finds the planned step that writes a path, across milestones.
func (p *agentPlan) stepFor(file string) (agentStep, bool) {
	for i := len(p.Milestones) - 1; i >= 0; i-- {
		for _, s := range p.Milestones[i].Steps {
			if s.Type == "file" && s.Path == file {
				return s, true
			}
		}
	}
	return agentStep{}, false
}

// --- parsing model plans ---

type rawMilestones struct {
	Notes      string `json:"notes"`
	Milestones []struct {
		ID       string   `json:"id"`
		Title    string   `json:"title"`
		Goal     string   `json:"goal"`
		Services []string `json:"services"`
	} `json:"milestones"`
}

type rawSteps struct {
	Complete *bool `json:"complete"`
	Steps    []struct {
		Type    string   `json:"type"`
		Path    string   `json:"path"`
		Command string   `json:"command"`
		Purpose string   `json:"purpose"`
		Deps    []string `json:"deps"`
	} `json:"steps"`
}

func parseMilestones(raw string, services []string) (string, []milestone, bool) {
	obj, ok := extractJSONObject(raw)
	if !ok {
		return "", nil, false
	}
	var r rawMilestones
	if json.Unmarshal([]byte(obj), &r) != nil || len(r.Milestones) == 0 {
		return "", nil, false
	}
	known := map[string]string{}
	for _, s := range services {
		known[strings.ToLower(s)] = s
	}
	var out []milestone
	for i, m := range r.Milestones {
		title := strings.TrimSpace(m.Title)
		if title == "" {
			continue
		}
		ms := milestone{ID: fmt.Sprintf("m%d", i+1), Title: title, Goal: strings.TrimSpace(m.Goal), Status: "pending"}
		for _, s := range m.Services {
			if name, ok := known[strings.ToLower(strings.TrimSpace(s))]; ok {
				ms.Services = append(ms.Services, name)
			}
		}
		out = append(out, ms)
	}
	return strings.TrimSpace(r.Notes), out, len(out) > 0
}

// missingServices lists services that no milestone covers.
func missingServices(ms []milestone, services []string) []string {
	covered := map[string]bool{}
	for _, m := range ms {
		for _, s := range m.Services {
			covered[s] = true
		}
	}
	var out []string
	for _, s := range services {
		if !covered[s] {
			out = append(out, s)
		}
	}
	return out
}

func parseSteps(raw, prefix string) ([]agentStep, *bool, bool) {
	obj, ok := extractJSONObject(raw)
	if !ok {
		return nil, nil, false
	}
	var r rawSteps
	if json.Unmarshal([]byte(obj), &r) != nil {
		return nil, nil, false
	}
	var out []agentStep
	for _, s := range r.Steps {
		st := agentStep{Type: strings.ToLower(strings.TrimSpace(s.Type)), Purpose: strings.TrimSpace(s.Purpose), Status: "pending"}
		switch st.Type {
		case "command":
			st.Command = strings.TrimSpace(s.Command)
			if st.Command == "" {
				continue
			}
		case "file":
			p, ok := cleanRelPath(s.Path)
			if !ok {
				continue
			}
			st.Path = p
			for _, d := range s.Deps {
				if dp, ok := cleanRelPath(d); ok && dp != p {
					st.Deps = append(st.Deps, dp)
				}
			}
		default:
			continue
		}
		norm, keep := normalizeStep(st)
		if !keep {
			continue
		}
		norm.ID = fmt.Sprintf("%s.s%d", prefix, len(out)+1)
		out = append(out, norm)
	}
	return out, r.Complete, true
}

var (
	shadcnAdd     = regexp.MustCompile(`^npx\s+(?:--yes\s+)?shadcn(?:-ui)?(?:@\S+)?\s+add\s+(.+)$`)
	shadcnInit    = regexp.MustCompile(`^npx\s+(?:--yes\s+)?shadcn(?:-ui)?(?:@\S+)?\s+init\b`)
	repoShorthand = regexp.MustCompile(`^npm\s+(?:install|i|add)\s+(?:-\S+\s+)*[a-z0-9-]+/[a-z0-9._-]+\s*$`)
	checkOnly     = regexp.MustCompile(`^(?:npx\s+(?:--yes\s+)?)?(?:tsc|vue-tsc|eslint|vite\s+build)\b|^npm\s+run\s+(?:build|lint|typecheck|type-check|check)\b`)
)

// isCheckCommand is true for a command that only verifies the project
// (typecheck, lint, build). Gates and the release run those checks and repair
// what they report, so such a step is not run or "fixed" on its own.
func isCheckCommand(cmd string) bool {
	parts := regexp.MustCompile(`&&|;|\|\|`).Split(cmd, -1)
	seen := false
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if !checkOnly.MatchString(part) {
			return false
		}
		seen = true
	}
	return seen
}

// normalizeStep turns steps that cannot work here into ones that can, keeping
// the model's intent: shadcn's CLI needs an import alias and a terminal, so an
// "add" becomes a hand-written component file; init and the bare "shadcn/ui"
// package (read by npm as a GitHub repo) are dropped.
func normalizeStep(st agentStep) (agentStep, bool) {
	if st.Type != "command" {
		return st, true
	}
	cmd := strings.TrimSpace(st.Command)
	if isCheckCommand(cmd) {
		st.Status, st.Note = "skipped", "checked by the typecheck gate and the release build"
		return st, true
	}
	if shadcnInit.MatchString(cmd) || (repoShorthand.MatchString(cmd) && strings.Contains(cmd, "shadcn")) {
		return st, false
	}
	if m := shadcnAdd.FindStringSubmatch(cmd); m != nil {
		var names []string
		for _, f := range strings.Fields(m[1]) {
			if !strings.HasPrefix(f, "-") {
				names = append(names, f)
			}
		}
		if len(names) == 1 {
			name := names[0]
			return agentStep{
				Type:    "file",
				Path:    "src/components/ui/" + name + ".tsx",
				Purpose: "shadcn/ui-style " + name + " component written by hand: same exports and props as the shadcn " + name + " (named exports, cva variants where shadcn uses them), Tailwind v4 classes, accessible, React 19 (ref as a prop, no forwardRef). Import cn with: import { cn } from \"../../lib/utils\". Do not import from @/.",
				Deps:    []string{"src/lib/utils.ts"},
				Status:  "pending",
			}, true
		}
	}
	return st, true
}

// cleanRelPath keeps a step inside the project.
func cleanRelPath(p string) (string, bool) {
	p = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(p), "./"))
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, "\\") {
		return "", false
	}
	p = path.Clean(p)
	if p == "." || strings.HasPrefix(p, "..") || strings.HasPrefix(p, ".minig") || strings.HasPrefix(p, "node_modules") {
		return "", false
	}
	return p, true
}
