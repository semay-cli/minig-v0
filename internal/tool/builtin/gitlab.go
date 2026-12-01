package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// gitlabTool reads the configured GitLab projects through REST API v4. Every
// result is a heading and then one record or code line per line.
//
//	MINIG_GITLAB_URL, MINIG_GITLAB_TOKEN, MINIG_GITLAB_PROJECTS
//
// Further servers use the same names with _2 to _9.
type gitlabTool struct {
	projects []gitlabProject
	problems []string
}

type gitlabProject struct {
	name string // the full path, such as "group/auth-service", or the id
	src  *source
}

const (
	gitlabPageSize  = 20
	maxFileLines    = 120
	maxDiffLines    = 160
	maxCodeLine     = 240
	defaultGitLabAt = "https://gitlab.com"
)

var (
	gitlabPath = regexp.MustCompile(`^(?:\d+|[\w.-]+(?:/[\w.-]+)+)$`)
	gitlabSHA  = regexp.MustCompile(`^[0-9a-fA-F]{7,64}$`)
	gitlabRef  = regexp.MustCompile(`^[\w./+-]{1,200}$`)
	configFile = regexp.MustCompile(`(?i)\.(?:ya?ml|json|toml|ini|conf|cfg|properties|env|xml|tf|tfvars|example|sample|template|dist)$`)
)

// newGitLabTool returns nil when no GitLab server is configured.
func newGitLabTool() *gitlabTool {
	t := &gitlabTool{}
	configured := false
	for n := 1; n <= 9; n++ {
		suffix := ""
		if n > 1 {
			suffix = "_" + strconv.Itoa(n)
		}
		base, token := envValue("MINIG_GITLAB_URL"+suffix), envValue("MINIG_GITLAB_TOKEN"+suffix)
		projects := envValue("MINIG_GITLAB_PROJECTS" + suffix)
		if base == "" && token == "" && projects == "" {
			continue
		}
		configured = true
		if base == "" {
			base = defaultGitLabAt
		}
		src, err := newSource("GitLab", strings.TrimSuffix(strings.TrimRight(base, "/"), "/api/v4"), "MINIG_GITLAB_TOKEN"+suffix)
		if err != nil {
			t.problems = append(t.problems, "MINIG_GITLAB_URL"+suffix+": "+err.Error())
			continue
		}
		src.header("PRIVATE-TOKEN", token)
		if projects == "" {
			t.problems = append(t.problems, "MINIG_GITLAB_PROJECTS"+suffix+" is empty; list the projects that may be read")
		}
		for _, name := range strings.Split(projects, ",") {
			name = strings.Trim(strings.TrimSpace(name), "/")
			switch {
			case name == "":
			case !gitlabPath.MatchString(name):
				t.problems = append(t.problems, fmt.Sprintf("MINIG_GITLAB_PROJECTS%s: %q is not a full path (group/project) or an id", suffix, name))
			case slices.ContainsFunc(t.projects, func(p gitlabProject) bool { return strings.EqualFold(p.name, name) }):
				t.problems = append(t.problems, fmt.Sprintf("MINIG_GITLAB_PROJECTS%s: %q is already listed; a project name must be unique across servers", suffix, name))
			default:
				t.projects = append(t.projects, gitlabProject{name: name, src: src})
			}
		}
	}
	if !configured {
		return nil
	}
	return t
}

func (t *gitlabTool) Name() string               { return "gitlab" }
func (t *gitlabTool) ReadOnly() bool             { return true }
func (t *gitlabTool) MaxDuration() time.Duration { return 60 * time.Second }

// Projects are the projects that may be read.
func (t *gitlabTool) Projects() []string {
	var out []string
	for _, p := range t.projects {
		out = append(out, p.name)
	}
	return out
}

func (t *gitlabTool) Description() string {
	return "Read the configured GitLab projects (server and token are preconfigured; read-only). Projects: " + strings.Join(t.Projects(), ", ") +
		". action=search finds text in the code; file reads part of a file; tree lists a folder; commits lists recent commits, for one path if given; commit shows its changes; merge_requests lists merge requests; merge_request shows its changes."
}

func (t *gitlabTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"required": ["action"],
		"properties": {
			"action": {"type": "string", "enum": ["search","file","tree","commits","commit","merge_requests","merge_request"]},
			"project": {"type": "string", "description": "Full project path. Optional when only one project is configured"},
			"text": {"type": "string", "description": "For search: text in the code. For merge_requests: text in the title or description"},
			"path": {"type": "string", "description": "File or folder path, for file, tree, and commits"},
			"ref": {"type": "string", "description": "Branch, tag, or commit (default: the default branch)"},
			"start_line": {"type": "integer", "description": "For file: the first line (default 1; 120 lines are returned)"},
			"sha": {"type": "string", "description": "For commit"},
			"iid": {"type": "integer", "description": "For merge_request: its number in the project"},
			"since": {"type": "string", "description": "For commits and merge_requests: RFC 3339 time"},
			"until": {"type": "string", "description": "For commits and merge_requests: RFC 3339 time"}
		}
	}`)
}

type gitlabArgs struct {
	Action    string `json:"action"`
	Project   string `json:"project"`
	Text      string `json:"text"`
	Path      string `json:"path"`
	Ref       string `json:"ref"`
	StartLine int    `json:"start_line"`
	SHA       string `json:"sha"`
	IID       int    `json:"iid"`
	Since     string `json:"since"`
	Until     string `json:"until"`
}

func (t *gitlabTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var a gitlabArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", fmt.Errorf("parse gitlab arguments: %w", err)
	}
	if len(t.projects) == 0 {
		return "", errors.New("no GitLab project can be read: " + strings.Join(t.problems, "; "))
	}
	p, err := t.project(a.Project)
	if err != nil {
		return "", err
	}
	if a.Ref != "" && (!gitlabRef.MatchString(a.Ref) || strings.Contains(a.Ref, "..")) {
		return "", errors.New("ref must be one branch, tag, or commit")
	}
	if a.Path, err = repoPath(a.Path); err != nil {
		return "", err
	}
	for name, v := range map[string]string{"since": a.Since, "until": a.Until} {
		if v != "" {
			if _, err := time.Parse(time.RFC3339, v); err != nil {
				return "", fmt.Errorf("%s must be an RFC 3339 time, such as 2026-01-31T08:00:00Z", name)
			}
		}
	}
	var out string
	switch strings.ToLower(strings.TrimSpace(a.Action)) {
	case "search":
		out, err = p.search(ctx, a)
	case "file":
		out, err = p.file(ctx, a)
	case "tree":
		out, err = p.tree(ctx, a)
	case "commits":
		out, err = p.commits(ctx, a)
	case "commit":
		out, err = p.commit(ctx, a)
	case "merge_requests":
		out, err = p.mergeRequests(ctx, a)
	case "merge_request":
		out, err = p.mergeRequest(ctx, a)
	default:
		return "", fmt.Errorf("unknown action %q (search, file, tree, commits, commit, merge_requests, merge_request)", a.Action)
	}
	if err != nil {
		return "", err
	}
	return maskEmails(p.src.clean(out)), nil
}

// project finds a configured project. Nothing else on the server is read,
// whatever the token could reach.
func (t *gitlabTool) project(name string) (gitlabProject, error) {
	name = strings.Trim(strings.TrimSpace(name), "/")
	if name == "" && len(t.projects) == 1 {
		return t.projects[0], nil
	}
	for _, p := range t.projects {
		if strings.EqualFold(p.name, name) {
			return p, nil
		}
	}
	return gitlabProject{}, fmt.Errorf("%q is not a configured project; use one of: %s", name, strings.Join(t.Projects(), ", "))
}

// repoPath cleans a path inside a repository. It cannot leave it.
func repoPath(p string) (string, error) {
	p = strings.Trim(strings.TrimSpace(p), "/")
	if p == "" || p == "." {
		return "", nil
	}
	if slices.Contains(strings.Split(p, "/"), "..") || strings.ContainsAny(p, "\\\x00\r\n") {
		return "", errors.New("path must be inside the repository")
	}
	return path.Clean(p), nil
}

func (p gitlabProject) api(parts ...string) string {
	out := "/api/v4/projects/" + url.PathEscape(p.name)
	for _, part := range parts {
		out += "/" + url.PathEscape(part)
	}
	return out
}

func query(pairs ...string) url.Values {
	v := url.Values{}
	for i := 0; i+1 < len(pairs); i += 2 {
		if pairs[i+1] != "" {
			v.Set(pairs[i], pairs[i+1])
		}
	}
	return v
}

func pageNote(more bool) string {
	if more {
		return " (the first page; more exist)"
	}
	return ""
}

// maskFile masks settings files fully and source code by its literals.
func maskFile(name, text string) string {
	if configFile.MatchString(name) {
		return MaskSecrets(text)
	}
	return MaskCodeSecrets(text)
}

func (p gitlabProject) search(ctx context.Context, a gitlabArgs) (string, error) {
	text := strings.TrimSpace(a.Text)
	if len([]rune(text)) < 3 {
		return "", errors.New("text must have at least 3 characters")
	}
	var found []struct {
		Path      string `json:"path"`
		Data      string `json:"data"`
		StartLine int    `json:"startline"`
		Ref       string `json:"ref"`
	}
	header, err := p.src.getJSON(ctx, p.api("search"), query("scope", "blobs", "search", text, "ref", a.Ref, "per_page", strconv.Itoa(gitlabPageSize)), &found)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	shown, hidden := 0, 0
	for _, f := range found {
		if holdsSecrets(f.Path) {
			hidden++
			continue
		}
		shown++
		for i, line := range strings.Split(strings.TrimRight(maskFile(f.Path, f.Data), "\n"), "\n") {
			if i == 8 {
				break
			}
			if strings.TrimSpace(line) != "" {
				fmt.Fprintf(&b, "%s:%d: %s\n", f.Path, max(f.StartLine, 1)+i, clipText(line, maxCodeLine))
			}
		}
	}
	head := fmt.Sprintf("%s: code search for %q: %d match(es)%s", p.name, oneLine(text), shown, pageNote(header.Get("X-Next-Page") != ""))
	if hidden > 0 {
		head += fmt.Sprintf("; %d match(es) in secret files are not shown", hidden)
	}
	return head + "\n" + b.String(), nil
}

func (p gitlabProject) file(ctx context.Context, a gitlabArgs) (string, error) {
	if a.Path == "" {
		return "", errors.New("path is required for file")
	}
	if holdsSecrets(a.Path) {
		return "", fmt.Errorf("%s is meant to hold secrets and is never read", a.Path)
	}
	ref := a.Ref
	if ref == "" {
		ref = "HEAD"
	}
	raw, _, cut, err := p.src.get(ctx, p.api("repository", "files", a.Path, "raw"), query("ref", ref))
	if err != nil {
		return "", err
	}
	if slices.Contains(raw, 0) {
		return "", fmt.Errorf("%s is not a text file", a.Path)
	}
	// Mask the whole file first: a key can span several lines. Every line
	// must keep its number.
	lines := strings.Split(strings.TrimRight(maskKeepingLines(a.Path, string(raw)), "\n"), "\n")
	start := max(a.StartLine, 1)
	if start > len(lines) {
		return "", fmt.Errorf("%s has %d lines", a.Path, len(lines))
	}
	end := min(start+maxFileLines-1, len(lines))
	total := strconv.Itoa(len(lines))
	if cut {
		total = "more than " + total
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %s at %s, lines %d-%d of %s\n", p.name, a.Path, ref, start, end, total)
	for i := start; i <= end; i++ {
		if strings.TrimSpace(lines[i-1]) != "" {
			fmt.Fprintf(&b, "%s:%d: %s\n", a.Path, i, clipText(strings.TrimRight(lines[i-1], " \t\r"), maxCodeLine))
		}
	}
	return b.String(), nil
}

// maskKeepingLines masks a file without changing its number of lines.
func maskKeepingLines(name, text string) string {
	text = privateKeyBlock.ReplaceAllStringFunc(text, func(m string) string {
		return masked + strings.Repeat("\n", strings.Count(m, "\n"))
	})
	lines := strings.Split(text, "\n")
	for i := range lines {
		lines[i] = maskFile(name, lines[i])
	}
	return strings.Join(lines, "\n")
}

func (p gitlabProject) tree(ctx context.Context, a gitlabArgs) (string, error) {
	var found []struct{ Path, Type string }
	header, err := p.src.getJSON(ctx, p.api("repository", "tree"), query("path", a.Path, "ref", a.Ref, "per_page", "100"), &found)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	more := header.Get("X-Next-Page") != "" || strings.Contains(header.Get("Link"), `rel="next"`)
	fmt.Fprintf(&b, "%s: /%s: %d entries%s\n", p.name, a.Path, len(found), pageNote(more))
	for _, f := range found {
		if f.Type == "tree" {
			f.Path += "/"
		}
		b.WriteString(oneLine(f.Path) + "\n")
	}
	return b.String(), nil
}

func (p gitlabProject) commits(ctx context.Context, a gitlabArgs) (string, error) {
	var found []struct {
		ID            string `json:"id"`
		Title         string `json:"title"`
		CommittedDate string `json:"committed_date"`
	}
	header, err := p.src.getJSON(ctx, p.api("repository", "commits"), query("path", a.Path, "ref_name", a.Ref, "since", a.Since, "until", a.Until, "per_page", strconv.Itoa(gitlabPageSize)), &found)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	head := p.name + ": commits"
	if a.Path != "" {
		head += " for " + a.Path
	}
	if a.Since != "" || a.Until != "" {
		head += fmt.Sprintf(" from %s to %s", textOr(a.Since, "the start"), textOr(a.Until, "now"))
	}
	fmt.Fprintf(&b, "%s: %d%s\n", head, len(found), pageNote(header.Get("X-Next-Page") != ""))
	for _, c := range found {
		// Author names and addresses are left out: the change matters.
		fmt.Fprintf(&b, "%s commit %s %s\n", c.CommittedDate, c.ID, clipText(MaskSecrets(oneLine(c.Title)), maxCodeLine))
	}
	return b.String(), nil
}

func textOr(s, other string) string {
	if s == "" {
		return other
	}
	return s
}

type gitlabDiff struct {
	NewPath   string `json:"new_path"`
	Diff      string `json:"diff"`
	Collapsed bool   `json:"collapsed"`
	TooLarge  bool   `json:"too_large"`
	Deleted   bool   `json:"deleted_file"`
}

// writeDiffs shows the changed lines of each file.
func writeDiffs(b *strings.Builder, diffs []gitlabDiff) {
	used := 0
	for _, d := range diffs {
		switch {
		case holdsSecrets(d.NewPath):
			fmt.Fprintf(b, "%s: changed (a secret file; its content is not shown)\n", d.NewPath)
			continue
		case d.TooLarge || d.Collapsed:
			fmt.Fprintf(b, "%s: changed (GitLab does not return this large diff)\n", d.NewPath)
			continue
		case d.Deleted:
			fmt.Fprintf(b, "%s: deleted\n", d.NewPath)
		}
		for _, line := range strings.Split(maskFile(d.NewPath, d.Diff), "\n") {
			if !strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "-") && !strings.HasPrefix(line, "@@") {
				continue
			}
			if used++; used > maxDiffLines {
				b.WriteString("(more changed lines are not shown)\n")
				return
			}
			fmt.Fprintf(b, "%s: %s\n", d.NewPath, clipText(line, maxCodeLine))
		}
	}
}

func (p gitlabProject) commit(ctx context.Context, a gitlabArgs) (string, error) {
	if !gitlabSHA.MatchString(a.SHA) {
		return "", errors.New("sha must be a commit hash of at least 7 characters")
	}
	var c struct {
		Title         string `json:"title"`
		CommittedDate string `json:"committed_date"`
	}
	if _, err := p.src.getJSON(ctx, p.api("repository", "commits", a.SHA), nil, &c); err != nil {
		return "", err
	}
	var diffs []gitlabDiff
	header, err := p.src.getJSON(ctx, p.api("repository", "commits", a.SHA, "diff"), query("per_page", "50"), &diffs)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s: commit %s, %s, %s: %d changed file(s)%s\n", p.name, a.SHA, c.CommittedDate, clipText(MaskSecrets(oneLine(c.Title)), maxCodeLine), len(diffs), pageNote(header.Get("X-Next-Page") != ""))
	writeDiffs(&b, diffs)
	return b.String(), nil
}

func (p gitlabProject) mergeRequests(ctx context.Context, a gitlabArgs) (string, error) {
	var found []struct {
		IID       int    `json:"iid"`
		Title     string `json:"title"`
		State     string `json:"state"`
		MergedAt  string `json:"merged_at"`
		UpdatedAt string `json:"updated_at"`
	}
	header, err := p.src.getJSON(ctx, p.api("merge_requests"), query("scope", "all", "search", strings.TrimSpace(a.Text), "updated_after", a.Since, "updated_before", a.Until, "order_by", "updated_at", "per_page", strconv.Itoa(gitlabPageSize)), &found)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	head := p.name + ": merge requests"
	if a.Text != "" {
		head += fmt.Sprintf(" with %q", oneLine(a.Text))
	}
	if a.Since != "" || a.Until != "" {
		head += fmt.Sprintf(" updated from %s to %s", textOr(a.Since, "the start"), textOr(a.Until, "now"))
	}
	fmt.Fprintf(&b, "%s: %d%s\n", head, len(found), pageNote(header.Get("X-Next-Page") != ""))
	for _, m := range found {
		when := "updated " + m.UpdatedAt
		if m.MergedAt != "" {
			when = "merged " + m.MergedAt
		}
		fmt.Fprintf(&b, "!%d %s, %s: %s\n", m.IID, m.State, when, clipText(MaskSecrets(oneLine(m.Title)), maxCodeLine))
	}
	return b.String(), nil
}

func (p gitlabProject) mergeRequest(ctx context.Context, a gitlabArgs) (string, error) {
	if a.IID <= 0 {
		return "", errors.New("iid is required for merge_request")
	}
	id := strconv.Itoa(a.IID)
	var m struct {
		Title    string `json:"title"`
		State    string `json:"state"`
		MergedAt string `json:"merged_at"`
	}
	if _, err := p.src.getJSON(ctx, p.api("merge_requests", id), nil, &m); err != nil {
		return "", err
	}
	var diffs []gitlabDiff
	header, err := p.src.getJSON(ctx, p.api("merge_requests", id, "diffs"), query("per_page", "50"), &diffs)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s: merge request !%s, %s, merged %s, %s: %d changed file(s)%s\n", p.name, id, m.State, textOr(m.MergedAt, "never"), clipText(MaskSecrets(oneLine(m.Title)), maxCodeLine), len(diffs), pageNote(header.Get("X-Next-Page") != ""))
	writeDiffs(&b, diffs)
	return b.String(), nil
}
