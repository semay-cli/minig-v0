package builtin

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/semay-cli/minig-v0/internal/safety"
)

// gitInsightsTool answers codebase-analysis questions from git and the
// tracked files: where change concentrates, who and what touched a file,
// which files move together, and how big each part of the code is. Every
// figure comes from git or a file count, never from the model.
type gitInsightsTool struct {
	ws *safety.Workspace
}

func (t *gitInsightsTool) Name() string               { return "git_insights" }
func (t *gitInsightsTool) ReadOnly() bool             { return true }
func (t *gitInsightsTool) MaxDuration() time.Duration { return 60 * time.Second }
func (t *gitInsightsTool) Description() string {
	return "Analyse the codebase from git and tracked files. action=overview (branch, commits, contributors, uncommitted, lines per language), hotspots (most-changed files), churn (lines added/deleted per file), history (commits touching path), coupling (files changed together with path), largest (biggest tracked files by lines; ext/path filters), languages, compare (diff stat between refs), pickaxe (commits that added or removed a string). Options: path, ext, since (e.g. 30.days), limit, from, to, text."
}
func (t *gitInsightsTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"required": ["action"],
		"properties": {
			"action": {"type": "string", "description": "overview, hotspots, churn, history, coupling, largest, languages, compare, pickaxe"},
			"path": {"type": "string", "description": "File or folder to focus on"},
			"ext": {"type": "string", "description": "File extension filter, e.g. go or .tsx"},
			"since": {"type": "string", "description": "git date, e.g. 30.days or 2026-01-01"},
			"limit": {"type": "integer", "description": "Rows to return (default 15, max 100)"},
			"from": {"type": "string", "description": "compare: base ref"},
			"to": {"type": "string", "description": "compare: head ref (default HEAD)"},
			"text": {"type": "string", "description": "pickaxe: string to trace"}
		}
	}`)
}

var safeRef = regexp.MustCompile(`^[A-Za-z0-9._/@{}~^-]+$`)

func (t *gitInsightsTool) Execute(ctx context.Context, rawArgs json.RawMessage) (string, error) {
	var args struct {
		Action, Path, Ext, Since, From, To, Text string
		Limit                                    int
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return "", fmt.Errorf("parse git_insights arguments: %w", err)
	}
	if args.Limit <= 0 {
		args.Limit = 15
	}
	if args.Limit > 100 {
		args.Limit = 100
	}
	rel := ""
	if p := strings.TrimSpace(args.Path); p != "" && p != "." {
		abs, err := t.ws.Resolve(p)
		if err != nil {
			return "", err
		}
		rel, _ = filepath.Rel(t.ws.Root(), abs)
	}
	ext := strings.TrimPrefix(strings.TrimSpace(args.Ext), ".")
	since := strings.TrimSpace(args.Since)
	if since != "" && !safeRef.MatchString(since) {
		return "", errors.New("invalid since")
	}
	sinceArg := func() []string {
		if since == "" {
			return nil
		}
		return []string{"--since=" + since}
	}
	pathspec := func() []string {
		if rel == "" {
			return nil
		}
		return []string{"--", rel}
	}

	switch strings.ToLower(strings.TrimSpace(args.Action)) {
	case "overview":
		return t.overview(ctx)
	case "hotspots":
		cmd := append([]string{"log", "--format=", "--name-only", "-n", "2000"}, sinceArg()...)
		out, err := t.git(ctx, append(cmd, pathspec()...)...)
		if err != nil {
			return "", err
		}
		counts := map[string]int{}
		for _, f := range strings.Split(out, "\n") {
			if f = strings.TrimSpace(f); f != "" && matchExt(f, ext) && t.tracked(f) {
				counts[f]++
			}
		}
		return rankCounts("commits touching each file (more = hotspot)", counts, args.Limit), nil
	case "churn":
		cmd := append([]string{"log", "--format=", "--numstat", "-n", "2000"}, sinceArg()...)
		out, err := t.git(ctx, append(cmd, pathspec()...)...)
		if err != nil {
			return "", err
		}
		add, del := map[string]int{}, map[string]int{}
		for _, line := range strings.Split(out, "\n") {
			parts := strings.Split(line, "\t")
			if len(parts) != 3 || !matchExt(parts[2], ext) {
				continue
			}
			a, _ := strconv.Atoi(parts[0])
			d, _ := strconv.Atoi(parts[1])
			add[parts[2]] += a
			del[parts[2]] += d
		}
		total := map[string]int{}
		for f := range add {
			total[f] = add[f] + del[f]
		}
		keys := sortedByCount(total)
		var b strings.Builder
		b.WriteString("lines changed per file (added/deleted):\n")
		for i, f := range keys {
			if i >= args.Limit {
				break
			}
			fmt.Fprintf(&b, "  %6d  +%d -%d  %s\n", total[f], add[f], del[f], f)
		}
		return b.String(), nil
	case "history":
		if rel == "" {
			return "", errors.New("history needs path")
		}
		cmd := append([]string{"log", "--follow", "--date=short", "--format=%h %ad %an: %s", "-n", strconv.Itoa(args.Limit)}, sinceArg()...)
		return t.git(ctx, append(cmd, "--", rel)...)
	case "coupling":
		if rel == "" {
			return "", errors.New("coupling needs path")
		}
		out, err := t.git(ctx, "log", "--format=@@%h", "--name-only", "-n", "500", "--", rel)
		if err != nil {
			return "", err
		}
		var commits []string
		for _, l := range strings.Split(out, "\n") {
			if strings.HasPrefix(l, "@@") {
				commits = append(commits, strings.TrimPrefix(l, "@@"))
			}
		}
		counts := map[string]int{}
		for _, c := range commits {
			files, err := t.git(ctx, "show", "--format=", "--name-only", c)
			if err != nil {
				continue
			}
			for _, f := range strings.Split(files, "\n") {
				if f = strings.TrimSpace(f); f != "" && f != rel && !strings.HasPrefix(f, rel+"/") {
					counts[f]++
				}
			}
		}
		return rankCounts(fmt.Sprintf("files changed in the same commits as %s (%d commits)", rel, len(commits)), counts, args.Limit), nil
	case "largest":
		files, err := t.trackedFiles(ctx, rel, ext)
		if err != nil {
			return "", err
		}
		lines := map[string]int{}
		for _, f := range files {
			if n, ok := countLines(filepath.Join(t.ws.Root(), f)); ok {
				lines[f] = n
			}
		}
		return rankCounts("largest tracked files by lines", lines, args.Limit), nil
	case "languages":
		files, err := t.trackedFiles(ctx, rel, "")
		if err != nil {
			return "", err
		}
		loc, nfiles := map[string]int{}, map[string]int{}
		for _, f := range files {
			if n, ok := countLines(filepath.Join(t.ws.Root(), f)); ok {
				e := strings.TrimPrefix(filepath.Ext(f), ".")
				if e == "" {
					e = "(none)"
				}
				loc[e] += n
				nfiles[e]++
			}
		}
		var b strings.Builder
		b.WriteString("lines per extension (files):\n")
		for i, e := range sortedByCount(loc) {
			if i >= args.Limit {
				break
			}
			fmt.Fprintf(&b, "  %8d  %-8s (%d files)\n", loc[e], e, nfiles[e])
		}
		return b.String(), nil
	case "compare":
		from, to := strings.TrimSpace(args.From), strings.TrimSpace(args.To)
		if to == "" {
			to = "HEAD"
		}
		if from == "" || !safeRef.MatchString(from) || !safeRef.MatchString(to) {
			return "", errors.New("compare needs valid from and to refs")
		}
		stat, err := t.git(ctx, append([]string{"diff", "--stat=200", from + ".." + to}, pathspec()...)...)
		if err != nil {
			return "", err
		}
		logOut, _ := t.git(ctx, "log", "--oneline", "-n", "50", from+".."+to)
		return "commits:\n" + logOut + "\n\nfiles:\n" + stat, nil
	case "pickaxe":
		text := strings.TrimSpace(args.Text)
		if text == "" {
			return "", errors.New("pickaxe needs text")
		}
		cmd := []string{"log", "-S", text, "--date=short", "--format=%h %ad %an: %s", "-n", strconv.Itoa(args.Limit)}
		return t.git(ctx, append(cmd, pathspec()...)...)
	}
	return "", fmt.Errorf("unknown action %q", args.Action)
}

func (t *gitInsightsTool) overview(ctx context.Context) (string, error) {
	var b strings.Builder
	branch, err := t.git(ctx, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return "", err
	}
	head, _ := t.git(ctx, "log", "-1", "--date=short", "--format=%h %ad %s")
	count, _ := t.git(ctx, "rev-list", "--count", "HEAD")
	first, _ := t.git(ctx, "log", "--reverse", "--date=short", "--format=%ad", "--max-parents=0")
	authors, _ := t.git(ctx, "shortlog", "-sn", "HEAD")
	status, _ := t.git(ctx, "status", "--porcelain")
	fmt.Fprintf(&b, "branch: %s\nhead: %s\ncommits: %s (first %s)\n", branch, head, count, firstLine(first))
	authorLines := strings.Split(strings.TrimSpace(authors), "\n")
	fmt.Fprintf(&b, "contributors: %d\n", len(authorLines))
	for i, a := range authorLines {
		if i >= 5 {
			break
		}
		fmt.Fprintf(&b, "  %s\n", strings.TrimSpace(a))
	}
	changed := 0
	if strings.TrimSpace(status) != "" {
		changed = len(strings.Split(strings.TrimSpace(status), "\n"))
	}
	fmt.Fprintf(&b, "uncommitted files: %d\n", changed)
	langs, err := t.Execute(ctx, json.RawMessage(`{"action":"languages","limit":8}`))
	if err == nil {
		b.WriteString(langs)
	}
	return b.String(), nil
}

func (t *gitInsightsTool) git(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = t.ws.Root()
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_PAGER=cat")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", errors.New("git: " + clipText(msg, 300))
	}
	return strings.TrimRight(stdout.String(), "\n"), nil
}

func (t *gitInsightsTool) tracked(f string) bool {
	_, err := os.Stat(filepath.Join(t.ws.Root(), f))
	return err == nil
}

func (t *gitInsightsTool) trackedFiles(ctx context.Context, rel, ext string) ([]string, error) {
	args := []string{"ls-files"}
	if rel != "" {
		args = append(args, "--", rel)
	}
	out, err := t.git(ctx, args...)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, f := range strings.Split(out, "\n") {
		if f = strings.TrimSpace(f); f != "" && matchExt(f, ext) {
			files = append(files, f)
		}
	}
	return files, nil
}

func matchExt(f, ext string) bool {
	return ext == "" || strings.EqualFold(strings.TrimPrefix(filepath.Ext(f), "."), ext)
}

// countLines counts lines of a text file; binary files (a NUL byte in the
// first 8 KB) and files over 20 MB are skipped.
func countLines(path string) (int, bool) {
	f, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || info.IsDir() || info.Size() > 20<<20 {
		return 0, false
	}
	r := bufio.NewReaderSize(f, 64*1024)
	head, _ := r.Peek(8192)
	if bytes.IndexByte(head, 0) >= 0 {
		return 0, false
	}
	n := 0
	buf := make([]byte, 64*1024)
	last := byte('\n')
	for {
		k, err := r.Read(buf)
		if k > 0 {
			n += bytes.Count(buf[:k], []byte{'\n'})
			last = buf[k-1]
		}
		if err != nil {
			break
		}
	}
	if last != '\n' {
		n++
	}
	return n, true
}

func sortedByCount(m map[string]int) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if m[keys[i]] != m[keys[j]] {
			return m[keys[i]] > m[keys[j]]
		}
		return keys[i] < keys[j]
	})
	return keys
}

func rankCounts(title string, m map[string]int, limit int) string {
	if len(m) == 0 {
		return title + ": none"
	}
	var b strings.Builder
	b.WriteString(title + ":\n")
	for i, k := range sortedByCount(m) {
		if i >= limit {
			fmt.Fprintf(&b, "  … %d more\n", len(m)-i)
			break
		}
		fmt.Fprintf(&b, "  %6d  %s\n", m[k], k)
	}
	return b.String()
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
