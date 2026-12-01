package agent

import (
	"context"
	"regexp"
	"time"

	"github.com/semay-cli/minig-v0/internal/llm"
)

// patientProvider waits for a model server that is restarting or still
// loading its model, so a restart pauses a long run instead of ending it.
type patientProvider struct {
	llm.Provider
	emit func(string)
}

// How long one model call waits for the server; tests shorten these.
var (
	serverWait = 4 * time.Minute
	serverPoll = 3 * time.Second
)

// maxServerRetries bounds the repeats of one call, so a request that itself
// crashes the server does not loop.
const maxServerRetries = 3

// serverAway matches errors of a server that is gone or loading. A timeout
// is not one: that server is busy.
var serverAway = regexp.MustCompile(`(?i)\b503\b|loading model|connection refused|connection reset|broken pipe|\bEOF\b`)

func (p *patientProvider) CountTokens(ctx context.Context, model string, messages []llm.Message, tools []llm.ToolSpec) (int, error) {
	n, err := p.Provider.CountTokens(ctx, model, messages, tools)
	for i := 0; i < maxServerRetries && p.waitFor(ctx, err); i++ {
		n, err = p.Provider.CountTokens(ctx, model, messages, tools)
	}
	return n, err
}

func (p *patientProvider) Chat(ctx context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	resp, err := p.Provider.Chat(ctx, req)
	for i := 0; i < maxServerRetries && p.waitFor(ctx, err); i++ {
		resp, err = p.Provider.Chat(ctx, req)
	}
	return resp, err
}

// waitFor returns true when err means the server was away and it is healthy
// again, so the call is worth repeating.
func (p *patientProvider) waitFor(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil || !serverAway.MatchString(err.Error()) {
		return false
	}
	p.emit("the model server is restarting or loading; waiting for it: " + clip(err.Error(), 160))
	deadline := time.Now().Add(serverWait)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(serverPoll):
		}
		if p.Provider.CheckHealth(ctx) == nil {
			p.emit("the model server is back; continuing")
			return true
		}
	}
	return false
}
