package builtin

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/semay-cli/minig-v0/internal/tlsconf"
)

// ConsoleErrors opens url in headless Chrome and returns the errors a
// developer would see in its console: console.error calls, uncaught
// exceptions, and resources that failed to load. Chrome's own log marks every
// console message INFO, so the level is read over the DevTools protocol.
func ConsoleErrors(ctx context.Context, rawURL string, wait time.Duration) ([]string, error) {
	chrome := ChromePath()
	if chrome == "" {
		return nil, errors.New("no Chrome or Chromium found; install one or set MINIG_CHROME")
	}
	tlsArgs, err := tlsconf.BrowserArgs()
	if err != nil {
		return nil, err
	}
	profile, err := os.MkdirTemp("", "minig-console-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(profile)
	ctx, cancel := context.WithTimeout(ctx, wait+30*time.Second)
	defer cancel()

	// With --remote-debugging-pipe Chrome reads commands on descriptor 3 and
	// writes replies on descriptor 4, each ended by a zero byte.
	cmdRead, cmdWrite, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer cmdWrite.Close()
	outRead, outWrite, err := os.Pipe()
	if err != nil {
		cmdRead.Close()
		return nil, err
	}
	defer outRead.Close()
	args := append([]string{"--headless=new", "--disable-gpu", "--no-first-run", "--no-default-browser-check",
		"--disable-extensions", "--disable-background-networking", "--user-data-dir=" + profile, "--remote-debugging-pipe"}, tlsArgs...)
	cmd := exec.Command(chrome, append(args, "about:blank")...)
	cmd.ExtraFiles = []*os.File{cmdRead, outWrite}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	err = cmd.Start()
	cmdRead.Close()
	outWrite.Close()
	if err != nil {
		return nil, fmt.Errorf("start chrome: %w", err)
	}
	defer func() {
		// The whole group: this Chrome and the helpers it started.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
	}()

	messages := make(chan devtoolsMessage, 256)
	go func() {
		defer close(messages)
		r := bufio.NewReaderSize(outRead, 1<<16)
		for {
			raw, err := r.ReadBytes(0)
			if err != nil {
				return
			}
			var m devtoolsMessage
			if json.Unmarshal(raw[:len(raw)-1], &m) != nil {
				continue
			}
			select {
			case messages <- m:
			case <-ctx.Done():
				return
			}
		}
	}()

	var found []string
	note := func(s string) {
		s = clipText(s, 300)
		for _, f := range found {
			if f == s {
				return
			}
		}
		if s != "" && len(found) < 20 {
			found = append(found, s)
		}
	}
	id, session := 0, ""
	call := func(method string, params map[string]any) (json.RawMessage, error) {
		id++
		req := map[string]any{"id": id, "method": method, "params": params}
		if session != "" {
			req["sessionId"] = session
		}
		raw, err := json.Marshal(req)
		if err != nil {
			return nil, err
		}
		if _, err := cmdWrite.Write(append(raw, 0)); err != nil {
			return nil, err
		}
		for {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case m, ok := <-messages:
				if !ok {
					return nil, errors.New("chrome closed the DevTools connection")
				}
				note(m.consoleError())
				if m.ID != id {
					continue
				}
				if m.Error != nil {
					return nil, fmt.Errorf("%s: %s", method, m.Error.Message)
				}
				return m.Result, nil
			}
		}
	}

	raw, err := call("Target.createTarget", map[string]any{"url": "about:blank"})
	if err != nil {
		return nil, err
	}
	var target struct{ TargetID, SessionID, ErrorText string }
	if err := json.Unmarshal(raw, &target); err != nil {
		return nil, err
	}
	if raw, err = call("Target.attachToTarget", map[string]any{"targetId": target.TargetID, "flatten": true}); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &target); err != nil {
		return nil, err
	}
	session = target.SessionID
	for _, domain := range []string{"Runtime.enable", "Log.enable", "Page.enable"} {
		if _, err := call(domain, map[string]any{}); err != nil {
			return nil, err
		}
	}
	if raw, err = call("Page.navigate", map[string]any{"url": rawURL}); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &target); err == nil && target.ErrorText != "" {
		return nil, fmt.Errorf("the page could not be opened: %s", target.ErrorText)
	}
	settle := time.NewTimer(wait)
	defer settle.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-settle.C:
			return found, nil
		case m, ok := <-messages:
			if !ok {
				return nil, errors.New("chrome closed before the page settled")
			}
			note(m.consoleError())
		}
	}
}

type devtoolsMessage struct {
	ID     int                       `json:"id"`
	Method string                    `json:"method"`
	Result json.RawMessage           `json:"result"`
	Error  *struct{ Message string } `json:"error"`
	Params struct {
		Type string `json:"type"`
		Args []struct {
			Value       any    `json:"value"`
			Description string `json:"description"`
		} `json:"args"`
		ExceptionDetails struct {
			Text      string `json:"text"`
			Exception struct {
				Description string `json:"description"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
		Entry struct {
			Level string `json:"level"`
			Text  string `json:"text"`
			URL   string `json:"url"`
		} `json:"entry"`
	} `json:"params"`
}

// consoleError is the error text of a console event, or "".
func (m devtoolsMessage) consoleError() string {
	switch m.Method {
	case "Runtime.consoleAPICalled":
		if m.Params.Type != "error" && m.Params.Type != "assert" {
			return ""
		}
		var parts []string
		for _, a := range m.Params.Args {
			if a.Value != nil {
				parts = append(parts, fmt.Sprint(a.Value))
			} else if a.Description != "" {
				parts = append(parts, a.Description)
			}
		}
		return "console.error: " + strings.Join(parts, " ")
	case "Runtime.exceptionThrown":
		d := m.Params.ExceptionDetails
		return strings.TrimSpace("uncaught exception: " + d.Text + " " + d.Exception.Description)
	case "Log.entryAdded":
		if m.Params.Entry.Level == "error" {
			return strings.TrimSpace(m.Params.Entry.Text + " " + m.Params.Entry.URL)
		}
	}
	return ""
}
