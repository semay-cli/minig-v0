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
	"strings"
	"time"

	"github.com/semay-cli/minig-v0/internal/safety"
)

// logAnalyzeTool reads logs for troubleshooting and reduces them to what a
// person scans first: level counts, the most frequent error patterns, stack
// traces, HTTP status classes, the time range, and the latest errors.
type logAnalyzeTool struct {
	ws *safety.Workspace
}

func (t *logAnalyzeTool) Name() string               { return "log_analyze" }
func (t *logAnalyzeTool) ReadOnly() bool             { return true }
func (t *logAnalyzeTool) MaxDuration() time.Duration { return 60 * time.Second }
func (t *logAnalyzeTool) Description() string {
	return "Analyse logs for troubleshooting. Source: path (workspace file or glob, or a file under /var/log or MINIG_LOG_DIRS), source=docker:<container> or journal:<unit>, or text. mode=summary (default: level counts, top error patterns, stack traces, HTTP status classes, time range, latest errors) or mode=filter (matching lines with line numbers). Filters: level, pattern (regex), since/until (RFC3339 or 15m/2h ago), tail."
}
func (t *logAnalyzeTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"path": {"type": "string", "description": "Log file or glob (e.g. logs/*.log, /var/log/nginx/error.log)"},
			"source": {"type": "string", "description": "docker:<container> or journal:<systemd unit>"},
			"text": {"type": "string", "description": "Raw log text instead of a file"},
			"mode": {"type": "string", "description": "summary (default) or filter"},
			"level": {"type": "string", "description": "Minimum level: error, warn, info, debug"},
			"pattern": {"type": "string", "description": "Regex lines must match"},
			"since": {"type": "string", "description": "RFC3339 time or a duration ago like 30m, 2h"},
			"until": {"type": "string", "description": "RFC3339 time"},
			"tail": {"type": "integer", "description": "Only the last N lines (default 20000)"}
		}
	}`)
}

type logLine struct {
	n     int
	file  string
	text  string
	level int // 0 unknown, 1 debug, 2 info, 3 warn, 4 error, 5 fatal
	ts    string
	msg   string
}

var (
	levelWord  = regexp.MustCompile(`(?i)\b(?:level[=:]\s*"?)?(FATAL|PANIC|CRIT(?:ICAL)?|EMERG|ALERT|ERROR|ERR|SEVERE|WARN(?:ING)?|NOTICE|INFO|DEBUG|TRACE)\b`)
	isoStamp   = regexp.MustCompile(`\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:[.,]\d+)?(?:Z|[+-]\d{2}:?\d{2})?`)
	httpStatus = regexp.MustCompile(`(?:"\s|status[=:]\s*"?|\bHTTP/\d(?:\.\d)?"?\s)([1-5]\d\d)\b`)
	traceLine  = regexp.MustCompile(`^(\s+at\s|\s+File "|Traceback|goroutine \d+|\s+\S+\.go:\d+|Caused by:|\s+\.\.\. \d+ more)`)
	unitName   = regexp.MustCompile(`^[A-Za-z0-9_.@:-]+$`)
)

func levelOf(s string) int {
	switch strings.ToUpper(s) {
	case "FATAL", "PANIC", "CRIT", "CRITICAL", "EMERG", "ALERT":
		return 5
	case "ERROR", "ERR", "SEVERE":
		return 4
	case "WARN", "WARNING":
		return 3
	case "INFO", "NOTICE":
		return 2
	case "DEBUG", "TRACE":
		return 1
	}
	return 0
}

var levelNames = []string{"unknown", "debug", "info", "warn", "error", "fatal"}

func (t *logAnalyzeTool) Execute(ctx context.Context, rawArgs json.RawMessage) (string, error) {
	var args struct {
		Path    string `json:"path"`
		Source  string `json:"source"`
		Text    string `json:"text"`
		Mode    string `json:"mode"`
		Level   string `json:"level"`
		Pattern string `json:"pattern"`
		Since   string `json:"since"`
		Until   string `json:"until"`
		Tail    int    `json:"tail"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return "", fmt.Errorf("parse log_analyze arguments: %w", err)
	}
	if args.Tail <= 0 {
		args.Tail = 20000
	}
	lines, err := t.collect(ctx, args.Path, args.Source, args.Text, args.Tail)
	if err != nil {
		return "", err
	}
	if len(lines) == 0 {
		return "no log lines found", nil
	}
	var re *regexp.Regexp
	if p := strings.TrimSpace(args.Pattern); p != "" {
		if re, err = regexp.Compile(p); err != nil {
			return "", fmt.Errorf("pattern: %w", err)
		}
	}
	minLevel := levelOf(args.Level)
	if strings.EqualFold(args.Level, "warning") {
		minLevel = 3
	}
	since, until := parseLogTime(args.Since), parseLogTime(args.Until)
	var kept []logLine
	for _, l := range lines {
		if minLevel > 0 && l.level < minLevel {
			continue
		}
		if re != nil && !re.MatchString(l.text) {
			continue
		}
		if since != "" && l.ts != "" && normalizeStamp(l.ts) < since {
			continue
		}
		if until != "" && l.ts != "" && normalizeStamp(l.ts) > until {
			continue
		}
		kept = append(kept, l)
	}
	if strings.EqualFold(args.Mode, "filter") {
		return renderFiltered(kept, len(lines)), nil
	}
	return summarizeLogs(lines, kept), nil
}

func (t *logAnalyzeTool) collect(ctx context.Context, path, source, text string, tail int) ([]logLine, error) {
	switch {
	case strings.TrimSpace(text) != "":
		return parseLogText("text", text, tail), nil
	case strings.HasPrefix(source, "docker:") || strings.HasPrefix(source, "journal:"):
		kind, name, _ := strings.Cut(source, ":")
		if !unitName.MatchString(name) {
			return nil, errors.New("invalid container or unit name")
		}
		var cmd *exec.Cmd
		if kind == "docker" {
			cmd = exec.CommandContext(ctx, "docker", "logs", "--timestamps", "--tail", fmt.Sprint(tail), name)
		} else {
			cmd = exec.CommandContext(ctx, "journalctl", "-u", name, "-n", fmt.Sprint(tail), "--no-pager", "-o", "short-iso")
		}
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Run(); err != nil && out.Len() == 0 {
			return nil, fmt.Errorf("%s logs: %v", kind, err)
		}
		return parseLogText(source, out.String(), tail), nil
	case strings.TrimSpace(path) != "":
		files, err := t.logFiles(path)
		if err != nil {
			return nil, err
		}
		var all []logLine
		for _, f := range files {
			raw, err := readTail(f, 32<<20)
			if err != nil {
				continue
			}
			all = append(all, parseLogText(t.display(f), raw, tail)...)
		}
		if len(all) > tail {
			all = all[len(all)-tail:]
		}
		return all, nil
	}
	// No source given: use the log files the project has.
	if t.ws != nil {
		for _, pat := range []string{"logs/**/*.log", "logs/*.log", "log/*.log", "*.log", "var/log/*.log", "storage/logs/*.log"} {
			if files, err := t.logFiles(pat); err == nil && len(files) > 0 {
				var all []logLine
				for _, f := range files {
					if raw, err := readTail(f, 32<<20); err == nil {
						all = append(all, parseLogText(t.display(f), raw, tail)...)
					}
				}
				return all, nil
			}
		}
	}
	return nil, errors.New("no log source: give path, source (docker:<name> or journal:<unit>), or text; no *.log files found in the workspace")
}

func (t *logAnalyzeTool) display(abs string) string {
	if t.ws != nil {
		if rel, err := filepath.Rel(t.ws.Root(), abs); err == nil && !strings.HasPrefix(rel, "..") {
			return rel
		}
	}
	return abs
}

// logFiles resolves a path or glob inside the workspace, or under /var/log
// and MINIG_LOG_DIRS for system logs.
func (t *logAnalyzeTool) logFiles(path string) ([]string, error) {
	path = strings.TrimSpace(path)
	var pattern string
	if filepath.IsAbs(path) {
		allowed := false
		roots := []string{"/var/log"}
		for _, d := range strings.Split(os.Getenv("MINIG_LOG_DIRS"), ":") {
			if d = strings.TrimSpace(d); d != "" {
				roots = append(roots, d)
			}
		}
		if t.ws != nil {
			roots = append(roots, t.ws.Root())
		}
		clean := filepath.Clean(path)
		for _, r := range roots {
			if clean == r || strings.HasPrefix(clean, filepath.Clean(r)+string(filepath.Separator)) {
				allowed = true
			}
		}
		if !allowed {
			return nil, errors.New("absolute log paths must be under the workspace, /var/log, or MINIG_LOG_DIRS")
		}
		pattern = clean
	} else {
		if t.ws == nil {
			return nil, errors.New("no workspace for a relative path")
		}
		pattern = filepath.Join(t.ws.Root(), path)
		if _, err := t.ws.Resolve(path); err != nil && !strings.ContainsAny(path, "*?[") {
			return nil, err
		}
	}
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, m := range matches {
		if info, err := os.Stat(m); err == nil && !info.IsDir() {
			files = append(files, m)
		}
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("no log file matches %s", path)
	}
	sort.Strings(files)
	if len(files) > 20 {
		files = files[len(files)-20:]
	}
	return files, nil
}

func readTail(path string, max int64) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if info.Size() > max {
		if _, err := f.Seek(info.Size()-max, 0); err != nil {
			return "", err
		}
	}
	var b strings.Builder
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4<<20)
	for sc.Scan() {
		b.WriteString(sc.Text())
		b.WriteByte('\n')
	}
	return b.String(), nil
}

func parseLogText(file, text string, tail int) []logLine {
	raw := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	start := 0
	if len(raw) > tail {
		start = len(raw) - tail
	}
	out := make([]logLine, 0, len(raw)-start)
	for i := start; i < len(raw); i++ {
		s := raw[i]
		if strings.TrimSpace(s) == "" {
			continue
		}
		l := logLine{n: i + 1, file: file, text: s, msg: s}
		if strings.HasPrefix(strings.TrimSpace(s), "{") {
			var m map[string]any
			if json.Unmarshal([]byte(strings.TrimSpace(s)), &m) == nil {
				for _, k := range []string{"level", "lvl", "severity", "log.level", "levelname"} {
					if v, ok := m[k].(string); ok {
						l.level = levelOf(v)
						break
					}
				}
				for _, k := range []string{"msg", "message", "error", "err"} {
					if v, ok := m[k].(string); ok && v != "" {
						l.msg = v
						break
					}
				}
				for _, k := range []string{"time", "ts", "timestamp", "@timestamp"} {
					if v, ok := m[k].(string); ok {
						l.ts = v
						break
					}
				}
			}
		}
		if l.level == 0 {
			if m := levelWord.FindStringSubmatch(s); m != nil {
				l.level = levelOf(m[1])
			}
		}
		if l.level == 0 {
			if m := httpStatus.FindStringSubmatch(s); m != nil {
				switch m[1][0] {
				case '5':
					l.level = 4
				case '4':
					l.level = 3
				default:
					l.level = 2
				}
			}
		}
		if l.ts == "" {
			l.ts = isoStamp.FindString(s)
		}
		out = append(out, l)
	}
	return out
}

func parseLogTime(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if d, err := time.ParseDuration(s); err == nil {
		return time.Now().UTC().Add(-d).Format("2006-01-02T15:04:05")
	}
	return normalizeStamp(s)
}

// normalizeStamp makes ISO-like stamps comparable as strings.
func normalizeStamp(s string) string {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC().Format("2006-01-02T15:04:05")
	}
	s = strings.Replace(s, " ", "T", 1)
	if len(s) > 19 {
		s = s[:19]
	}
	return s
}

var (
	unitNumber   = regexp.MustCompile(`\b\d+(?:\.\d+)?(?:ms|us|µs|ns|s|m|h|kb|mb|gb|b)\b`)
	anyNumber    = regexp.MustCompile(`\d+`)
	leadingNoise = regexp.MustCompile(`^(?:\s*(?:<TIMESTAMP>|\[[^\]]*\]|(?i:FATAL|PANIC|CRIT(?:ICAL)?|ERROR|ERR|WARN(?:ING)?|INFO|DEBUG|TRACE|NOTICE)\b:?))+\s*`)
)

// groupKey makes lines that differ only in values (durations, sizes, ids)
// fall into one pattern.
func groupKey(msg string) string {
	k := normalizeLogLine(msg)
	k = unitNumber.ReplaceAllString(k, "<NUM>")
	k = anyNumber.ReplaceAllString(k, "<NUM>")
	// the level is shown separately; a leading stamp and level are noise
	k = leadingNoise.ReplaceAllString(k, "")
	return strings.TrimSpace(k)
}

func renderFiltered(kept []logLine, total int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d of %d lines match\n", len(kept), total)
	start := 0
	if len(kept) > 200 {
		start = len(kept) - 200
		fmt.Fprintf(&b, "(showing the last 200)\n")
	}
	for _, l := range kept[start:] {
		fmt.Fprintf(&b, "%s:%d: %s\n", l.file, l.n, clipText(l.text, 400))
	}
	return b.String()
}

func summarizeLogs(all, kept []logLine) string {
	var b strings.Builder
	counts := make([]int, len(levelNames))
	for _, l := range kept {
		counts[l.level]++
	}
	fmt.Fprintf(&b, "lines: %d scanned, %d after filters\n", len(all), len(kept))
	first, last := "", ""
	for _, l := range kept {
		if l.ts != "" {
			if first == "" {
				first = l.ts
			}
			last = l.ts
		}
	}
	if first != "" {
		fmt.Fprintf(&b, "time range: %s → %s\n", first, last)
	}
	var lv []string
	for i := len(levelNames) - 1; i >= 0; i-- {
		if counts[i] > 0 {
			lv = append(lv, fmt.Sprintf("%s=%d", levelNames[i], counts[i]))
		}
	}
	fmt.Fprintf(&b, "levels: %s\n", strings.Join(lv, " "))

	status := map[string]int{}
	for _, l := range kept {
		if m := httpStatus.FindStringSubmatch(l.text); m != nil {
			status[m[1][:1]+"xx"]++
		}
	}
	if len(status) > 0 {
		var parts []string
		for _, k := range []string{"5xx", "4xx", "3xx", "2xx", "1xx"} {
			if status[k] > 0 {
				parts = append(parts, fmt.Sprintf("%s=%d", k, status[k]))
			}
		}
		fmt.Fprintf(&b, "http status: %s\n", strings.Join(parts, " "))
	}

	type group struct {
		tpl         string
		count       int
		first, last logLine
	}
	groups := map[string]*group{}
	var order []string
	for _, l := range kept {
		if l.level < 3 {
			continue
		}
		tpl := groupKey(l.msg)
		g := groups[tpl]
		if g == nil {
			g = &group{tpl: tpl, first: l}
			groups[tpl] = g
			order = append(order, tpl)
		}
		g.count++
		g.last = l
	}
	sort.SliceStable(order, func(i, j int) bool { return groups[order[i]].count > groups[order[j]].count })
	if len(order) > 0 {
		b.WriteString("\ntop warning/error patterns:\n")
		for i, tpl := range order {
			if i >= 12 {
				fmt.Fprintf(&b, "  … %d more patterns\n", len(order)-i)
				break
			}
			g := groups[tpl]
			fmt.Fprintf(&b, "  %d× [%s] %s\n     first %s:%d", g.count, levelNames[g.first.level], clipText(tpl, 220), g.first.file, g.first.n)
			if g.count > 1 {
				fmt.Fprintf(&b, ", last %s:%d", g.last.file, g.last.n)
			}
			b.WriteString("\n")
		}
	}

	// stack traces: the error line plus the indented frames after it
	traces := 0
	for i := 0; i < len(all) && traces < 3; i++ {
		if !traceLine.MatchString(all[i].text) || (i > 0 && traceLine.MatchString(all[i-1].text)) {
			continue
		}
		if traces == 0 {
			b.WriteString("\nstack traces:\n")
		}
		traces++
		head := i - 1
		if head < 0 {
			head = 0
		}
		fmt.Fprintf(&b, "  %s:%d\n", all[head].file, all[head].n)
		for j := head; j < len(all) && j < head+12; j++ {
			if j > i && !traceLine.MatchString(all[j].text) {
				break
			}
			fmt.Fprintf(&b, "    %s\n", clipText(all[j].text, 200))
		}
	}

	var errs []logLine
	for _, l := range kept {
		if l.level >= 4 {
			errs = append(errs, l)
		}
	}
	if len(errs) > 0 {
		b.WriteString("\nlatest errors:\n")
		start := len(errs) - 5
		if start < 0 {
			start = 0
		}
		for _, l := range errs[start:] {
			fmt.Fprintf(&b, "  %s:%d: %s\n", l.file, l.n, clipText(l.text, 300))
		}
	}
	return b.String()
}
