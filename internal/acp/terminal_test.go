package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/semay-cli/minig-v0/internal/config"
	"github.com/semay-cli/minig-v0/internal/tool/builtin"
)

// fakeZed answers terminal requests the way Zed does: create returns only an
// id; the exit status comes from wait_for_exit and the text from output.
func fakeZed(t *testing.T, fromAgent io.Reader, toAgent io.Writer, exitCode int, output string) *[]string {
	var methods []string
	go func() {
		sc := bufio.NewScanner(fromAgent)
		for sc.Scan() {
			var m struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			if json.Unmarshal(sc.Bytes(), &m) != nil || m.Method == "" {
				continue
			}
			methods = append(methods, m.Method)
			var result string
			switch m.Method {
			case "terminal/create":
				result = `{"terminalId":"term-1"}`
			case "terminal/wait_for_exit":
				time.Sleep(50 * time.Millisecond)
				result = fmt.Sprintf(`{"exitCode":%d}`, exitCode)
			case "terminal/output":
				b, _ := json.Marshal(output)
				result = fmt.Sprintf(`{"output":%s,"truncated":false}`, b)
			default:
				result = `{}`
			}
			fmt.Fprintf(toAgent, `{"jsonrpc":"2.0","id":%s,"result":%s}`+"\n", m.ID, result)
		}
	}()
	return &methods
}

func runTerminal(t *testing.T, exitCode int, output string) (string, error, []string) {
	t.Helper()
	agentIn, zedOut := io.Pipe()
	zedIn, agentOut := io.Pipe()
	srv := New(config.Default(), nil, agentIn, agentOut)
	methods := fakeZed(t, zedIn, zedOut, exitCode, output)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() { _ = srv.Serve(ctx) }()
	d := &ideDelegate{srv: srv, sessionID: "s1", root: t.TempDir(), caps: clientCaps{Terminal: true}}
	out, err := d.CreateTerminal(ctx, "npx tsc --noEmit", ".")
	time.Sleep(20 * time.Millisecond) // let release be recorded
	return out, err, *methods
}

func TestTerminalWaitsForExitAndReturnsOutput(t *testing.T) {
	out, err, methods := runTerminal(t, 0, "all good")
	if err != nil || out != "all good" {
		t.Fatalf("got %q %v", out, err)
	}
	want := []string{"terminal/create", "terminal/wait_for_exit", "terminal/output", "terminal/release"}
	if fmt.Sprint(methods) != fmt.Sprint(want) {
		t.Fatalf("calls %v, want %v", methods, want)
	}
}

func TestTerminalFailureIsAFailure(t *testing.T) {
	out, err, _ := runTerminal(t, 2, "src/a.ts(1,1): error TS2304")
	var exitErr *builtin.TerminalExitError
	if !errors.As(err, &exitErr) || exitErr.Code != 2 || out == "" {
		t.Fatalf("a failing check must fail: %q %v", out, err)
	}
}
