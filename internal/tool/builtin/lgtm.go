package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// lgtmTool reads logs (Loki), traces (Tempo), and metrics (Mimir). Each one
// is reached directly, or through Grafana's data source proxy:
//
//	MINIG_GRAFANA_URL, MINIG_GRAFANA_TOKEN
//	MINIG_LOKI_URL,  MINIG_LOKI_AUTH,  MINIG_LOKI_TENANT
//	MINIG_TEMPO_URL, MINIG_TEMPO_AUTH, MINIG_TEMPO_TENANT
//	MINIG_MIMIR_URL, MINIG_MIMIR_AUTH, MINIG_MIMIR_TENANT
//
// A direct address wins. With several data sources of one type in Grafana,
// MINIG_GRAFANA_LOKI_UID (or _TEMPO_UID, _MIMIR_UID) chooses. A credential
// is only sent to the address it was set for.
type lgtmTool struct {
	grafana  *source
	direct   map[string]*source // by kind: loki, tempo, mimir
	uids     map[string]string
	problems map[string]string

	mu    sync.Mutex
	found map[string]*source // data sources found through Grafana
}

const (
	kindLoki  = "loki"
	kindTempo = "tempo"
	kindMimir = "mimir"

	defaultLogLines  = 60
	maxLogLines      = 200
	defaultLogWindow = time.Hour
	maxLogWindow     = 7 * 24 * time.Hour
	maxLogLine       = 500
	maxSpans         = 60
	maxSeries        = 20
)

var (
	lgtmKinds    = []string{kindLoki, kindTempo, kindMimir}
	grafanaTypes = map[string]string{"loki": kindLoki, "tempo": kindTempo, "prometheus": kindMimir}
	lokiLabel    = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
	traceID      = regexp.MustCompile(`^[0-9a-fA-F]{16,32}$`)
	grafanaUID   = regexp.MustCompile(`^[\w-]{1,64}$`)
)

// newLGTMTool returns nil when nothing is configured.
func newLGTMTool() *lgtmTool {
	t := &lgtmTool{direct: map[string]*source{}, uids: map[string]string{}, problems: map[string]string{}, found: map[string]*source{}}
	configured := false
	if base := envValue("MINIG_GRAFANA_URL"); base != "" {
		configured = true
		src, err := newSource("Grafana", base, "MINIG_GRAFANA_TOKEN")
		if err != nil {
			t.problems["grafana"] = "MINIG_GRAFANA_URL: " + err.Error()
		} else {
			if token := envValue("MINIG_GRAFANA_TOKEN"); token != "" {
				src.header("Authorization", "Bearer "+token)
			}
			t.grafana = src
		}
	}
	for _, kind := range lgtmKinds {
		name := strings.ToUpper(kind)
		t.uids[kind] = envValue("MINIG_GRAFANA_" + name + "_UID")
		base := envValue("MINIG_" + name + "_URL")
		if base == "" {
			continue
		}
		configured = true
		src, err := newSource(kindTitle(kind), base, "MINIG_"+name+"_AUTH")
		if err != nil {
			t.problems[kind] = "MINIG_" + name + "_URL: " + err.Error()
			continue
		}
		src.header("Authorization", envValue("MINIG_"+name+"_AUTH"))
		if tenant := envValue("MINIG_" + name + "_TENANT"); tenant != "" {
			src.headers["X-Scope-OrgID"] = tenant
		}
		t.direct[kind] = src
	}
	if !configured {
		return nil
	}
	return t
}

func kindTitle(kind string) string { return strings.ToUpper(kind[:1]) + kind[1:] }

func (t *lgtmTool) Name() string               { return "lgtm" }
func (t *lgtmTool) ReadOnly() bool             { return true }
func (t *lgtmTool) MaxDuration() time.Duration { return 60 * time.Second }
func (t *lgtmTool) Description() string {
	return "Read logs (Loki), traces (Tempo), and metrics (Mimir). Addresses and tokens are preconfigured; read-only. action=labels lists log labels and values lists one label's values: use them before logs. logs finds log lines by labels and text; traces searches with TraceQL; trace shows one trace's spans; metrics runs a PromQL range query."
}

func (t *lgtmTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"required": ["action"],
		"properties": {
			"action": {"type": "string", "enum": ["labels","values","logs","traces","trace","metrics"]},
			"label": {"type": "string", "description": "For values: the label name"},
			"selector": {"type": "object", "description": "For logs: exact label values, such as {\"app\":\"auth\"}. Use a|b for several values"},
			"contains": {"type": "array", "items": {"type": "string"}, "description": "For logs: every text must be in the line (any letter case)"},
			"any": {"type": "array", "items": {"type": "string"}, "description": "For logs: at least one text must be in the line (any letter case)"},
			"query": {"type": "string", "description": "For traces: TraceQL, such as { status = error }. For metrics: PromQL"},
			"trace_id": {"type": "string", "description": "For trace: 16 to 32 hex characters"},
			"start": {"type": "string", "description": "RFC 3339 time (default: one hour before end)"},
			"end": {"type": "string", "description": "RFC 3339 time (default: now). At most 7 days after start"},
			"limit": {"type": "integer", "description": "For logs: the newest lines to return (default 60, max 200)"}
		}
	}`)
}

type lgtmArgs struct {
	Action   string            `json:"action"`
	Label    string            `json:"label"`
	Selector map[string]string `json:"selector"`
	Contains []string          `json:"contains"`
	Any      []string          `json:"any"`
	Query    string            `json:"query"`
	TraceID  string            `json:"trace_id"`
	Start    string            `json:"start"`
	End      string            `json:"end"`
	Limit    int               `json:"limit"`
}

func (t *lgtmTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var a lgtmArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", fmt.Errorf("parse lgtm arguments: %w", err)
	}
	start, end, err := timeWindow(a.Start, a.End)
	if err != nil {
		return "", err
	}
	action := strings.ToLower(strings.TrimSpace(a.Action))
	kind := map[string]string{"labels": kindLoki, "values": kindLoki, "logs": kindLoki, "traces": kindTempo, "trace": kindTempo, "metrics": kindMimir}[action]
	if kind == "" {
		return "", fmt.Errorf("unknown action %q (labels, values, logs, traces, trace, metrics)", a.Action)
	}
	src, err := t.source(ctx, kind)
	if err != nil {
		return "", err
	}
	var out string
	switch action {
	case "labels":
		out, err = lokiNames(ctx, src, "/loki/api/v1/labels", "labels", start, end)
	case "values":
		if !lokiLabel.MatchString(a.Label) {
			return "", errors.New("label must be a label name; action=labels lists them")
		}
		out, err = lokiNames(ctx, src, "/loki/api/v1/label/"+a.Label+"/values", "values of "+a.Label, start, end)
	case "logs":
		out, err = lokiLogs(ctx, src, a, start, end)
	case "traces":
		out, err = tempoSearch(ctx, src, a, start, end)
	case "trace":
		out, err = tempoTrace(ctx, src, a, start, end)
	case "metrics":
		out, err = mimirQuery(ctx, src, a, start, end)
	}
	if err != nil {
		return "", err
	}
	return MaskPII(src.clean(MaskSecrets(out))), nil
}

// timeWindow reads the window. A window is always set, so no query scans
// everything.
func timeWindow(from, to string) (time.Time, time.Time, error) {
	end := time.Now()
	if strings.TrimSpace(to) != "" {
		t, err := time.Parse(time.RFC3339, strings.TrimSpace(to))
		if err != nil {
			return end, end, errors.New("end must be an RFC 3339 time with a time zone, such as 2026-01-31T08:00:00Z")
		}
		end = t
	}
	start := end.Add(-defaultLogWindow)
	if strings.TrimSpace(from) != "" {
		t, err := time.Parse(time.RFC3339, strings.TrimSpace(from))
		if err != nil {
			return end, end, errors.New("start must be an RFC 3339 time with a time zone, such as 2026-01-31T08:00:00Z")
		}
		start = t
	}
	if !start.Before(end) {
		return end, end, errors.New("start must be before end")
	}
	if end.Sub(start) > maxLogWindow {
		return end, end, fmt.Errorf("the window is longer than %d days; use a shorter one", int(maxLogWindow.Hours()/24))
	}
	return start, end, nil
}

// Available lists the kinds that can be read, and why the others cannot.
func (t *lgtmTool) Available(ctx context.Context) (kinds []string, missing map[string]string) {
	missing = map[string]string{}
	for _, kind := range lgtmKinds {
		if _, err := t.source(ctx, kind); err != nil {
			missing[kind] = err.Error()
		} else {
			kinds = append(kinds, kind)
		}
	}
	return kinds, missing
}

// source finds where a kind is read: its own address, or the Grafana data
// source of that type.
func (t *lgtmTool) source(ctx context.Context, kind string) (*source, error) {
	if src := t.direct[kind]; src != nil {
		return src, nil
	}
	if why := t.problems[kind]; why != "" {
		return nil, errors.New(why)
	}
	name := strings.ToUpper(kind)
	if t.grafana == nil {
		if why := t.problems["grafana"]; why != "" {
			return nil, errors.New(why)
		}
		return nil, fmt.Errorf("%s is not configured; set MINIG_%s_URL, or MINIG_GRAFANA_URL", kindTitle(kind), name)
	}
	t.mu.Lock()
	known := t.found[kind]
	t.mu.Unlock()
	if known != nil {
		return known, nil
	}
	uid := t.uids[kind]
	if uid == "" {
		// Listing needs datasources:read. With a uid, only
		// datasources:query is needed.
		var list []struct {
			UID       string `json:"uid"`
			Name      string `json:"name"`
			Type      string `json:"type"`
			IsDefault bool   `json:"isDefault"`
		}
		if _, err := t.grafana.getJSON(ctx, "/api/datasources", nil, &list); err != nil {
			return nil, fmt.Errorf("%w (to skip this list, set MINIG_GRAFANA_%s_UID)", err, name)
		}
		var names []string
		for _, d := range list {
			if grafanaTypes[d.Type] != kind {
				continue
			}
			names = append(names, d.Name+" ("+d.UID+")")
			if uid == "" || d.IsDefault {
				uid = d.UID
			}
			if d.IsDefault {
				names = names[len(names)-1:]
				break
			}
		}
		if len(names) == 0 {
			return nil, fmt.Errorf("Grafana has no %s data source that this token can see", kindTitle(kind))
		}
		if len(names) > 1 {
			return nil, fmt.Errorf("Grafana has several %s data sources; set MINIG_GRAFANA_%s_UID to one of: %s", kindTitle(kind), name, strings.Join(names, ", "))
		}
	}
	if !grafanaUID.MatchString(uid) {
		return nil, fmt.Errorf("MINIG_GRAFANA_%s_UID is not a data source uid", name)
	}
	src := *t.grafana
	src.name = kindTitle(kind) + " (through Grafana)"
	src.base += "/api/datasources/proxy/uid/" + uid
	t.mu.Lock()
	t.found[kind] = &src
	t.mu.Unlock()
	return &src, nil
}

func windowText(start, end time.Time) string {
	return "from " + start.UTC().Format(time.RFC3339) + " to " + end.UTC().Format(time.RFC3339)
}

func nanos(t time.Time) string { return strconv.FormatInt(t.UnixNano(), 10) }

// --- Loki ---

func lokiNames(ctx context.Context, src *source, path, what string, start, end time.Time) (string, error) {
	var doc struct{ Data []string }
	if _, err := src.getJSON(ctx, path, query("start", nanos(start), "end", nanos(end)), &doc); err != nil {
		return "", err
	}
	const most = 100
	head := fmt.Sprintf("Log %s %s: %d", what, windowText(start, end), len(doc.Data))
	if len(doc.Data) > most {
		head += fmt.Sprintf(" (the first %d are shown)", most)
		doc.Data = doc.Data[:most]
	}
	var b strings.Builder
	b.WriteString(head + "\n")
	for _, v := range doc.Data {
		b.WriteString(oneLine(v) + "\n")
	}
	return b.String(), nil
}

// logQL writes the query. Every value is quoted and every text is escaped,
// so nothing in them can change the query around them.
func logQL(a lgtmArgs) (string, error) {
	names := make([]string, 0, len(a.Selector))
	for name := range a.Selector {
		names = append(names, name)
	}
	sort.Strings(names)
	var parts []string
	for _, name := range names {
		value := strings.TrimSpace(a.Selector[name])
		if !lokiLabel.MatchString(name) {
			return "", fmt.Errorf("%q is not a label name; action=labels lists them", name)
		}
		if value == "" {
			continue
		}
		if !strings.Contains(value, "|") {
			parts = append(parts, name+"="+strconv.Quote(value))
			continue
		}
		var any []string
		for _, v := range strings.Split(value, "|") {
			if v = strings.TrimSpace(v); v != "" {
				any = append(any, regexp.QuoteMeta(v))
			}
		}
		if len(any) > 0 {
			parts = append(parts, name+"=~"+strconv.Quote(strings.Join(any, "|")))
		}
	}
	if len(parts) == 0 {
		return "", errors.New("selector needs at least one label with a value; action=labels and action=values list them")
	}
	out := "{" + strings.Join(parts, ", ") + "}"
	for _, text := range a.Contains {
		if text = strings.TrimSpace(text); text != "" {
			out += " |~ " + strconv.Quote("(?i)"+regexp.QuoteMeta(text))
		}
	}
	var any []string
	for _, text := range a.Any {
		if text = strings.TrimSpace(text); text != "" {
			any = append(any, regexp.QuoteMeta(text))
		}
	}
	if len(any) > 0 {
		out += " |~ " + strconv.Quote("(?i)(?:"+strings.Join(any, "|")+")")
	}
	return out, nil
}

func lokiLogs(ctx context.Context, src *source, a lgtmArgs, start, end time.Time) (string, error) {
	q, err := logQL(a)
	if err != nil {
		return "", err
	}
	limit := a.Limit
	if limit <= 0 {
		limit = defaultLogLines
	}
	limit = min(limit, maxLogLines)
	var doc struct {
		Data struct {
			ResultType string `json:"resultType"`
			Result     []struct {
				Stream map[string]string `json:"stream"`
				// A value can have a third part with structured metadata.
				Values [][]json.RawMessage `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	if _, err := src.getJSON(ctx, "/loki/api/v1/query_range", query("query", q, "start", nanos(start), "end", nanos(end), "limit", strconv.Itoa(limit), "direction", "backward"), &doc); err != nil {
		return "", err
	}
	if doc.Data.ResultType != "streams" {
		return "", fmt.Errorf("%s returned %q instead of log lines", src.name, doc.Data.ResultType)
	}
	type entry struct {
		at   int64
		text string
	}
	var entries []entry
	for _, r := range doc.Data.Result {
		labels := serviceLabels(r.Stream)
		for _, v := range r.Values {
			var stamp, line string
			if len(v) < 2 || json.Unmarshal(v[0], &stamp) != nil || json.Unmarshal(v[1], &line) != nil {
				continue
			}
			at, err := strconv.ParseInt(stamp, 10, 64)
			if err != nil {
				continue
			}
			// Masked before it is cut: half a token no longer looks like one.
			line = MaskSecrets(line)
			meta := ""
			if len(v) > 2 {
				meta = traceMetadata(v[2])
			}
			entries = append(entries, entry{at, labels + meta + " " + clipText(oneLine(line), maxLogLine)})
		}
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].at < entries[j].at })
	var b strings.Builder
	fmt.Fprintf(&b, "Logs %s %s: %d line(s)", q, windowText(start, end), len(entries))
	if len(entries) >= limit {
		b.WriteString(" (the limit; older lines may exist)")
	}
	b.WriteString("\n")
	for _, e := range entries {
		b.WriteString(time.Unix(0, e.at).UTC().Format("2006-01-02T15:04:05.000Z") + " " + e.text + "\n")
	}
	return b.String(), nil
}

// serviceLabels keeps the labels that say where a line comes from.
func serviceLabels(stream map[string]string) string {
	var out []string
	for _, name := range []string{"cluster", "namespace", "service_name", "service", "app", "job", "container", "level", "detected_level"} {
		if v := stream[name]; v != "" && len(out) < 4 {
			out = append(out, name+"="+oneLine(v))
		}
	}
	return "[" + strings.Join(out, " ") + "]"
}

// traceMetadata reads the ids that connect a log line to a trace.
func traceMetadata(raw json.RawMessage) string {
	var meta map[string]any
	if json.Unmarshal(raw, &meta) != nil {
		return ""
	}
	if inner, ok := meta["structuredMetadata"].(map[string]any); ok {
		meta = inner
	}
	for _, name := range []string{"trace_id", "traceId", "traceID"} {
		if id, ok := meta[name].(string); ok && traceID.MatchString(id) {
			return " trace_id=" + id
		}
	}
	return ""
}

// --- Tempo ---

func seconds(t time.Time) string { return strconv.FormatInt(t.Unix(), 10) }

func tempoSearch(ctx context.Context, src *source, a lgtmArgs, start, end time.Time) (string, error) {
	q := strings.TrimSpace(a.Query)
	if q == "" {
		q = "{ status = error }"
	}
	var doc struct {
		Traces []struct {
			TraceID         string `json:"traceID"`
			RootServiceName string `json:"rootServiceName"`
			RootTraceName   string `json:"rootTraceName"`
			Start           string `json:"startTimeUnixNano"`
			DurationMs      int64  `json:"durationMs"`
		} `json:"traces"`
	}
	if _, err := src.getJSON(ctx, "/api/search", query("q", q, "start", seconds(start), "end", seconds(end), "limit", "20"), &doc); err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Traces %s %s: %d (Tempo returns the first matches it finds, at most 20)\n", oneLine(q), windowText(start, end), len(doc.Traces))
	for _, tr := range doc.Traces {
		fmt.Fprintf(&b, "%s trace_id=%s %s: %s, %d ms\n", nanoTime(tr.Start), oneLine(tr.TraceID), oneLine(tr.RootServiceName), oneLine(tr.RootTraceName), tr.DurationMs)
	}
	return b.String(), nil
}

func nanoTime(s string) string {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return "unknown-time"
	}
	return time.Unix(0, n).UTC().Format("2006-01-02T15:04:05.000Z")
}

type otelAttribute struct {
	Key   string                     `json:"key"`
	Value map[string]json.RawMessage `json:"value"`
}

type otelResource struct {
	Resource struct {
		Attributes []otelAttribute `json:"attributes"`
	} `json:"resource"`
	ScopeSpans []otelScope `json:"scopeSpans"`
	OldSpans   []otelScope `json:"instrumentationLibrarySpans"`
}

type otelScope struct {
	Spans []struct {
		Name       string          `json:"name"`
		Start      json.RawMessage `json:"startTimeUnixNano"`
		End        json.RawMessage `json:"endTimeUnixNano"`
		Attributes []otelAttribute `json:"attributes"`
		Events     []struct {
			Name       string          `json:"name"`
			Attributes []otelAttribute `json:"attributes"`
		} `json:"events"`
		Status struct {
			Code    json.RawMessage `json:"code"`
			Message string          `json:"message"`
		} `json:"status"`
	} `json:"spans"`
}

func (a otelAttribute) text() string {
	for _, raw := range a.Value {
		return strings.Trim(string(raw), `"`)
	}
	return ""
}

// spanAttribute lists what explains a failure. Other attributes, such as
// headers and request bodies, can hold secrets and are left out.
var spanAttribute = regexp.MustCompile(`^(?:http\.(?:method|route|status_code|request\.method|response\.status_code)|rpc\.(?:service|method|grpc\.status_code)|grpc\.status_code|error(?:\.type|\.message)?|exception\.(?:type|message)|db\.(?:system|operation)|peer\.service)$`)

func tempoTrace(ctx context.Context, src *source, a lgtmArgs, start, end time.Time) (string, error) {
	id := strings.TrimSpace(a.TraceID)
	if !traceID.MatchString(id) {
		return "", errors.New("trace_id must be 16 to 32 hex characters")
	}
	q := url.Values{}
	if a.Start != "" {
		q = query("start", seconds(start), "end", seconds(end))
	}
	var doc struct {
		Batches       []otelResource `json:"batches"`
		ResourceSpans []otelResource `json:"resourceSpans"`
	}
	if _, err := src.getJSON(ctx, "/api/traces/"+id, q, &doc); err != nil {
		return "", err
	}
	type line struct {
		at   int64
		bad  bool
		text string
	}
	var lines []line
	for _, r := range slices.Concat(doc.Batches, doc.ResourceSpans) {
		service := ""
		for _, at := range r.Resource.Attributes {
			if at.Key == "service.name" {
				service = oneLine(at.text())
			}
		}
		for _, scope := range slices.Concat(r.ScopeSpans, r.OldSpans) {
			for _, s := range scope.Spans {
				from, _ := strconv.ParseInt(strings.Trim(string(s.Start), `"`), 10, 64)
				to, _ := strconv.ParseInt(strings.Trim(string(s.End), `"`), 10, 64)
				code := strings.Trim(string(s.Status.Code), `"`)
				l := line{at: from, bad: code == "2" || code == "STATUS_CODE_ERROR"}
				text := fmt.Sprintf("%s [service=%s] %s, %d ms", time.Unix(0, from).UTC().Format("2006-01-02T15:04:05.000Z"), service, oneLine(s.Name), max(to-from, 0)/1e6)
				if l.bad {
					text += ", status=ERROR " + oneLine(MaskSecrets(s.Status.Message))
				}
				details := s.Attributes
				for _, ev := range s.Events {
					details = append(details, ev.Attributes...)
				}
				for _, at := range details {
					if spanAttribute.MatchString(at.Key) {
						text += ", " + at.Key + "=" + clipText(oneLine(MaskSecrets(at.text())), 200)
					}
				}
				l.text = clipText(text, 2*maxLogLine)
				lines = append(lines, l)
			}
		}
	}
	total := len(lines)
	sort.SliceStable(lines, func(i, j int) bool { return lines[i].at < lines[j].at })
	if total > maxSpans {
		// Failed spans explain the failure, so they are kept first.
		sort.SliceStable(lines, func(i, j int) bool { return lines[i].bad && !lines[j].bad })
		lines = lines[:maxSpans]
		sort.SliceStable(lines, func(i, j int) bool { return lines[i].at < lines[j].at })
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Trace %s: %d span(s)", id, total)
	if total > len(lines) {
		fmt.Fprintf(&b, " (%d are shown, failed ones first)", len(lines))
	}
	b.WriteString("\n")
	for _, l := range lines {
		b.WriteString(l.text + "\n")
	}
	return b.String(), nil
}

// --- Mimir ---

func mimirQuery(ctx context.Context, src *source, a lgtmArgs, start, end time.Time) (string, error) {
	q := strings.TrimSpace(a.Query)
	if q == "" {
		return "", errors.New("query is required: a PromQL expression")
	}
	step := max(int64(end.Sub(start).Seconds())/60, 15)
	var doc struct {
		Data struct {
			Result []struct {
				Metric map[string]string `json:"metric"`
				Values [][]any           `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	// The address includes Mimir's own prefix, usually /prometheus.
	if _, err := src.getJSON(ctx, "/api/v1/query_range", query("query", q, "start", seconds(start), "end", seconds(end), "step", strconv.FormatInt(step, 10)), &doc); err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Metrics %s %s, step %d s: %d series", oneLine(q), windowText(start, end), step, len(doc.Data.Result))
	if len(doc.Data.Result) > maxSeries {
		fmt.Fprintf(&b, " (the first %d are shown)", maxSeries)
		doc.Data.Result = doc.Data.Result[:maxSeries]
	}
	b.WriteString("\n")
	for _, r := range doc.Data.Result {
		names := make([]string, 0, len(r.Metric))
		for name := range r.Metric {
			names = append(names, name)
		}
		sort.Strings(names)
		for i, name := range names {
			names[i] = name + "=" + oneLine(r.Metric[name])
		}
		type point struct {
			at    string
			value float64
		}
		var first, last, low, high *point
		for _, v := range r.Values {
			if len(v) != 2 {
				continue
			}
			at, ok := v[0].(float64)
			text, isText := v[1].(string)
			value, err := strconv.ParseFloat(text, 64)
			if !ok || !isText || err != nil {
				continue
			}
			p := &point{time.Unix(int64(at), 0).UTC().Format(time.RFC3339), value}
			if first == nil {
				first, low, high = p, p, p
			}
			last = p
			if p.value < low.value {
				low = p
			}
			if p.value > high.value {
				high = p
			}
		}
		if first == nil {
			continue
		}
		fmt.Fprintf(&b, "{%s} first %g at %s, lowest %g at %s, highest %g at %s, last %g at %s\n", strings.Join(names, " "),
			first.value, first.at, low.value, low.at, high.value, high.at, last.value, last.at)
	}
	return b.String(), nil
}
