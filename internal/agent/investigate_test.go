package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/semay-cli/minig-v0/internal/llm"
	"github.com/semay-cli/minig-v0/internal/tool/builtin"
)

// fakeSource answers by action and records every call.
type fakeSource struct {
	name    string
	answers map[string]string
	calls   []map[string]any
}

func (f *fakeSource) Name() string                { return f.name }
func (f *fakeSource) Description() string         { return "test source" }
func (f *fakeSource) ReadOnly() bool              { return true }
func (f *fakeSource) Parameters() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (f *fakeSource) Execute(_ context.Context, raw json.RawMessage) (string, error) {
	var args map[string]any
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	f.calls = append(f.calls, args)
	if out, ok := f.answers[fmt.Sprint(args["action"])]; ok {
		return out, nil
	}
	return "", errors.New("source failed")
}

type fakeLGTM struct{ *fakeSource }

func (fakeLGTM) Available(context.Context) ([]string, map[string]string) {
	return []string{"loki", "tempo"}, map[string]string{"mimir": "Mimir is not configured"}
}

type fakeGitLab struct{ *fakeSource }

func (fakeGitLab) Projects() []string { return []string{"group/auth"} }

const (
	testTrace = "4bf92f3577b34da6a3ce929d0e0e4736"
	testSHA   = "ab12ab12ab12ab12ab12ab12ab12ab12ab12ab12"
)

func loginSources() (fakeLGTM, fakeGitLab) {
	return fakeLGTM{&fakeSource{name: "lgtm", answers: map[string]string{
		"labels": "Log labels: 1\napp\n",
		"values": "Log values of app: 2\nauth\ngateway\n",
		"logs":   "Logs {app=\"auth\"} |~ \"(?i)jane@example\\\\.test\": 1 line(s)\n2026-01-31T08:00:00Z [app=auth] login rejected status=403 reason=account_locked user=jane@example.test trace_id=" + testTrace + "\n",
		"trace":  "Trace " + testTrace + ": 1 span(s)\n08:00 [service=auth] checkLocked, status=ERROR account locked\n",
	}}}, fakeGitLab{&fakeSource{name: "gitlab", answers: map[string]string{
		"search":  "group/auth: code search: 1 match(es)\nauth/login.go:10: return errAccountLocked\n",
		"file":    "group/auth: auth/login.go\nauth/login.go:10: return errAccountLocked\n",
		"commits": "group/auth: commits: 1\n2026-01-30T10:00:00Z commit " + testSHA + " Lock after three failures\n",
		"commit":  "group/auth: commit " + testSHA + "\nauth/login.go: +if failures >= 3 {\n",
	}}}
}

func signInEngine(t *testing.T, db *memoryDB, lgtm fakeLGTM, gitlab fakeGitLab, replies ...string) (*Engine, *llm.MockProvider) {
	t.Helper()
	cfg, reg := setupTestEnv(t)
	if db != nil {
		if err := reg.Register(db); err != nil {
			t.Fatal(err)
		}
	}
	if lgtm.fakeSource != nil {
		if err := reg.Register(lgtm); err != nil {
			t.Fatal(err)
		}
	}
	if gitlab.fakeSource != nil {
		if err := reg.Register(gitlab); err != nil {
			t.Fatal(err)
		}
	}
	mock := &llm.MockProvider{}
	for _, r := range replies {
		mock.Responses = append(mock.Responses, llm.ChatResponse{Content: r})
	}
	eng, err := NewEngine(cfg, mock, reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	return eng, mock
}

func TestLoginProblemIsInvestigatedInOrder(t *testing.T) {
	searches := noWeb(t)
	db := accessDB()
	db.rows["iam.users"][0]["username"] = "jane@example.test"
	lgtm, gitlab := loginSources()
	eng, mock := signInEngine(t, db, lgtm, gitlab,
		`{"source":"signin","tables":["iam.users"]}`,
		`{"account":"jane@example.test","trace_id":"made-up-trace","error":"403","start":"2026-01-31T11:00:00+03:00","end":"2026-01-31T11:00:00+03:00"}`,
		`{"next":"find","text":"jane@example.test"}`,
		`{"next":"answer"}`,
		`{"next":"trace","trace_id":"`+strings.Repeat("ab", 16)+`"}`,     // invented
		`{"next":"logs","selector":[{"label":"app","value":"billing"}]}`, // no such service
		`{"next":"logs","selector":[{"label":"app","value":"auth"},{"label":"app","value":"gateway"}],"contains":["jane@example.test"]}`,
		`{"next":"trace","trace_id":"`+testTrace+`"}`,
		`{"next":"done"}`,
		`{"next":"search","project":"group/auth","text":"jane@example.test"}`, // personal
		`{"next":"file","project":"group/auth","path":"auth/invented.go"}`,    // invented
		`{"next":"search","project":"group/auth","text":"account_locked"}`,
		`{"next":"done"}`, // recent changes are still missing
		`{"next":"commits","project":"group/auth","path":"auth/login.go"}`,
		`{"next":"commit","project":"group/auth","sha":"`+testSHA+`"}`,
		`{"next":"done"}`,
		`{"summary":"The auth service rejects jane@example.test with 403.",
		  "findings":[{"text":"The login was rejected because the account is locked","evidence":["E2.1","E99"]},{"text":"The office network is slow","evidence":["E9.9"]}],
		  "causes":[{"cause":"The account is locked","confidence":"confirmed","evidence":["[E2.1]","E3.1"],"fix":"Ask the account owner's administrator to review the lock"},
		            {"cause":"The new limit locks accounts early","confidence":"confirmed","evidence":["E6.1"],"fix":"Open a merge request that reverts the commit"}],
		  "not_confirmed":["Who locked the account","who locked the account.","Metrics were not checked: Mimir is not configured","The metrics were not checked because Mimir is not configured (Not read)."],
		  "next_checks":["Read the failed attempts before 08:00","Run the unlockUser mutation in GraphQL"]}`,
	)
	res, err := eng.Run(context.Background(), "jane@example.test cannot log in since 11:00 today, she gets a 403. Why?")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"## What is happening\n\nThe auth service rejects j***@example.test with 403.",
		"- The login was rejected because the account is locked\n  - E2.1: `2026-01-31T08:00:00Z [app=auth] login rejected status=403 reason=account_locked user=j***@example.test",
		"1. **The account is locked** (confirmed)\n  - E2.1 (shown above)\n  - E3.1: ",
		"2. **The new limit locks accounts early** (likely; no log, trace, or metric line confirms it)",
		"## Not confirmed\n\n- The office network is slow\n- Who locked the account\n\n## Next",
		"- Read the failed attempts before 08:00",
		"A suggestion to change data was left out",
		"Metrics were not checked: Mimir is not configured",
		"Time window: 2026-01-31T07:45:00Z to 2026-01-31T08:15:00Z",
	} {
		if !strings.Contains(res.Answer, want) {
			t.Errorf("missing %q in:\n%s", want, res.Answer)
		}
	}
	for _, never := range []string{"jane@", "mutation", "reverts the commit", "E99", "hash-1", "made-up-trace"} {
		if strings.Contains(res.Answer, never) {
			t.Errorf("%q must not be in:\n%s", never, res.Answer)
		}
	}
	if res.Status != "incomplete" {
		t.Errorf("metrics could not be read, so status = %s", res.Status)
	}
	if len(mock.Responses) != 0 {
		t.Errorf("%d replies were not used", len(mock.Responses))
	}

	var did []string
	for _, c := range lgtm.calls {
		did = append(did, fmt.Sprint(c["action"]))
	}
	if strings.Join(did, " ") != "labels values logs trace" {
		t.Errorf("lgtm calls: %v", did)
	}
	if sel := lgtm.calls[2]["selector"].(map[string]any)["app"]; sel != "auth|gateway" || lgtm.calls[2]["start"] != "2026-01-31T07:45:00Z" {
		t.Errorf("log lookup: %v", lgtm.calls[2])
	}
	did = nil
	for _, c := range gitlab.calls {
		did = append(did, fmt.Sprint(c["action"]))
		if raw, _ := json.Marshal(c); strings.Contains(string(raw), "jane") {
			t.Errorf("personal data was sent to GitLab: %s", raw)
		}
	}
	if strings.Join(did, " ") != "search commits commit" || gitlab.calls[1]["since"] != "2026-01-17T07:45:00Z" || gitlab.calls[1]["until"] != "2026-01-31T08:15:00Z" {
		t.Errorf("gitlab calls: %v", gitlab.calls)
	}
	for _, task := range res.Tasks {
		if raw, _ := json.Marshal(task); strings.Contains(string(raw), "jane") || strings.Contains(string(raw), "account_locked") && task.Task.Tools[0] == "lgtm" {
			t.Errorf("evidence must stay out of the saved steps: %s", raw)
		}
	}
	for _, q := range db.asked {
		if slices.ContainsFunc(q.Columns, secretColumn.MatchString) {
			t.Errorf("a secret column was read: %+v", q)
		}
	}
	if len(*searches) != 0 {
		t.Errorf("a login problem was searched on the web: %v", *searches)
	}
}

// A missing or failing source is named, never silently skipped.
func TestMissingAndFailingSourcesAreReported(t *testing.T) {
	lgtm, _ := loginSources()
	delete(lgtm.answers, "logs")
	logs := `{"next":"logs","selector":[{"label":"app","value":"auth"}],"any":["401"]}`
	eng, _ := signInEngine(t, nil, lgtm, fakeGitLab{},
		`{"source":"signin"}`,
		`{"account":"somebody-else"}`,
		logs, logs, logs,
	)
	// A URL no longer hides a login problem when there is a source for it.
	res, err := eng.Run(context.Background(), "Nobody can log in at https://app.example.test/login, why?")
	if err != nil || res.Status != "incomplete" {
		t.Fatalf("%v %+v", err, res)
	}
	for _, want := range []string{
		"Nothing could be checked",
		"No account was named",
		"No usable time was given",
		"database service could not be read",
		"Logs: not complete. No log lines have been read. Read the logs of the authentication service. Last error: source failed",
		"GitLab is not configured",
	} {
		if !strings.Contains(res.Answer, want) {
			t.Errorf("missing %q in:\n%s", want, res.Answer)
		}
	}
}

func TestOtherRequestsAreNotLoginProblems(t *testing.T) {
	lgtm, gitlab := loginSources()
	eng, mock := signInEngine(t, nil, lgtm, gitlab, `{"source":"other"}`)
	ledger, err := eng.newLedger()
	if err != nil {
		t.Fatal(err)
	}
	for _, request := range []string{"how does OAuth work?", "fix the login handler", strings.Repeat("why does login fail? ", 300)} {
		if _, handled, err := eng.answerFromDatabase(context.Background(), ledger, request, ""); handled || err != nil {
			t.Errorf("%.40q: handled=%t err=%v", request, handled, err)
		}
	}
	if len(mock.Requests) != 1 || len(lgtm.calls)+len(gitlab.calls) != 0 {
		t.Fatalf("model calls=%d, source calls=%d", len(mock.Requests), len(lgtm.calls)+len(gitlab.calls))
	}
	// Without logs or code there is nothing to ask about.
	eng, mock = signInEngine(t, nil, fakeLGTM{}, fakeGitLab{})
	if _, handled, err := eng.answerFromDatabase(context.Background(), ledger, "jane cannot log in", ""); handled || err != nil || len(mock.Requests) != 0 {
		t.Fatalf("handled=%t err=%v calls=%d", handled, err, len(mock.Requests))
	}
}

// Seen in a live run: no line for the account was found, a broader search
// found another user's failure, and it was called the confirmed cause.
func TestAnotherPersonsFailureDoesNotConfirmACause(t *testing.T) {
	lgtm, gitlab := loginSources()
	other := "Logs {app=\"auth\"}: 1 line(s)\n2026-01-31T08:00:00Z [app=auth] login rejected status=401 reason=invalid_issuer user=a***@example.test trace_id=" + testTrace + "\n"
	lgtm.answers["logs"] = other
	eng, _ := signInEngine(t, nil, lgtm, gitlab,
		`{"source":"signin"}`,
		`{"account":"clerk","start":"2026-01-31T11:00:00+03:00","end":"2026-01-31T11:00:00+03:00"}`,
		`{"next":"logs","selector":[{"label":"app","value":"auth"}],"contains":[],"any":["401","invalid"]}`,
		`{"next":"trace","trace_id":"`+testTrace+`"}`,
		`{"next":"done"}`,
		`{"next":"search","project":"group/auth","text":"invalid_issuer"}`,
		`{"next":"commits","project":"group/auth","path":""}`,
		`{"next":"done"}`,
		`{"summary":"clerk is rejected for an invalid issuer.","findings":[],"causes":[{"cause":"Invalid issuer","confidence":"confirmed","evidence":["E2.1","E3.1"],"fix":""}],"not_confirmed":[],"next_checks":[]}`,
	)
	res, err := eng.Run(context.Background(), "clerk cannot log in, why?")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"**Invalid issuer** (likely; the cited lines are not shown to be about this account or request)",
		"No log or trace line was found for the reported account or request",
	} {
		if !strings.Contains(res.Answer, want) {
			t.Errorf("missing %q in:\n%s", want, res.Answer)
		}
	}
	// The model is told which lines can be someone else's.
	q := &inquiry{people: []string{"clerk"}, proofs: []proof{{id: "E1", kind: kindRuntime, head: "Logs", lines: []string{"x"}}}}
	if !strings.Contains(q.evidenceText(), "can be other people's") {
		t.Fatal(q.evidenceText())
	}
	// A lookup that required the account, and its trace, are about it.
	q.proofs = nil
	if !q.aboutReport(map[string]any{"action": "logs", "contains": textList{"401", "Clerk"}}) || q.aboutReport(map[string]any{"action": "logs", "contains": textList{"401"}, "any": textList{"clerk", "x"}}) {
		t.Fatal("logs")
	}
	q.proofs = []proof{{kind: kindRuntime, mine: true, lines: []string{"trace_id=" + testTrace}}}
	if !q.aboutReport(map[string]any{"action": "trace", "trace_id": testTrace}) || q.aboutReport(map[string]any{"action": "trace", "trace_id": strings.Repeat("ab", 16)}) {
		t.Fatal("trace")
	}
}

func TestTimeWindow(t *testing.T) {
	now := time.Date(2026, 1, 31, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct{ start, end, want string }{
		{"2026-01-31T11:00:00+03:00", "2026-01-31T11:00:00+03:00", "2026-01-31T07:45:00Z to 2026-01-31T08:15:00Z"},
		{"2026-01-31T11:50:00Z", "2026-01-31T11:55:00Z", "2026-01-31T11:35:00Z to 2026-01-31T12:00:00Z"},
		{"2026-01-31T08:00:00+03:00", "", "2026-01-31T04:45:00Z to 2026-01-31T12:00:00Z"}, // since 8:00
		{"", "", "2026-01-30T12:00:00Z to 2026-01-31T12:00:00Z"},
		{"2027-01-01T00:00:00Z", "", "2026-01-30T12:00:00Z to 2026-01-31T12:00:00Z"},
		{"2025-01-01T00:00:00Z", "2026-01-01T00:00:00Z", "2026-01-30T12:00:00Z to 2026-01-31T12:00:00Z"},
		{"11:00", "noon", "2026-01-30T12:00:00Z to 2026-01-31T12:00:00Z"},
	} {
		q := &inquiry{facts: signInFacts{Start: c.start, End: c.end}}
		if q.window(now); q.windowText() != c.want {
			t.Errorf("%s..%s: %s", c.start, c.end, q.windowText())
		}
	}
}

func TestWriteAdviceIsRecognised(t *testing.T) {
	for _, text := range []string{"Run the unlock mutation", "Open a merge request", "git revert ab12", "Send POST /users/7/unlock", "UPDATE users SET disabled = false", "Delete the log lines"} {
		if !writeAdvice.MatchString(text) {
			t.Errorf("not recognised: %s", text)
		}
	}
	for _, text := range []string{"Read merge request !7", "Check the POST login handler in the logs", "Ask an administrator to review the lock", "Compare the token settings of both services", "Find out when the user was updated"} {
		if writeAdvice.MatchString(text) {
			t.Errorf("wrongly refused: %s", text)
		}
	}
	// Runtime proof needs a result line. A lookup alone does not prove it.
	q := &inquiry{proofs: []proof{{id: "E1", kind: kindRuntime, head: "Logs: 0 line(s)"}, {id: "E2", kind: kindAccount, head: "users", lines: []string{"{}"}}}}
	if ids, shown, _ := q.valid([]string{"E1", "E2.1", "E1.1", "E0", "x"}); strings.Join(ids, " ") != "E1 E2.1" || shown {
		t.Fatalf("ids=%v shown=%t", ids, shown)
	}
	if builtin.MaskPII(show("a@example.test", 5)) != show("a@example.test", 5) {
		t.Fatal("masking must come before cutting")
	}
}
