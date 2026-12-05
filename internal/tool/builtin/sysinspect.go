package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/semay-cli/minig-v0/internal/tlsconf"
)

// sysInspectTool answers the questions behind "it does not start" or "it is
// slow": what listens on which port, which process holds it, whether it
// answers HTTP, what is running, how much memory and disk is left, which
// containers are up, and which tool versions are installed. Read-only.
type sysInspectTool struct {
	root string
}

func (t *sysInspectTool) Name() string               { return "sys_inspect" }
func (t *sysInspectTool) ReadOnly() bool             { return true }
func (t *sysInspectTool) MaxDuration() time.Duration { return 30 * time.Second }
func (t *sysInspectTool) Description() string {
	return "Inspect the local machine for troubleshooting. action=ports (listening TCP ports with process), port (who listens on port N and whether it answers HTTP), processes (filter by name), resources (CPU, load, memory, disk), docker (containers, status, ports), versions (node, npm, go, python, git, docker, psql)."
}
func (t *sysInspectTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"required": ["action"],
		"properties": {
			"action": {"type": "string", "description": "ports, port, processes, resources, docker, versions"},
			"port": {"type": "integer", "description": "Port for action=port"},
			"name": {"type": "string", "description": "Process name filter for action=processes"}
		}
	}`)
}

func (t *sysInspectTool) Execute(ctx context.Context, rawArgs json.RawMessage) (string, error) {
	var args struct {
		Action string `json:"action"`
		Port   int    `json:"port"`
		Name   string `json:"name"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return "", fmt.Errorf("parse sys_inspect arguments: %w", err)
	}
	switch strings.ToLower(strings.TrimSpace(args.Action)) {
	case "ports":
		return listeningPorts(ctx, 0)
	case "port":
		if args.Port <= 0 || args.Port > 65535 {
			return "", errors.New("port must be 1-65535")
		}
		out, _ := listeningPorts(ctx, args.Port)
		return out + probePort(ctx, args.Port), nil
	case "processes":
		name := strings.TrimSpace(args.Name)
		raw, err := run(ctx, "ps", "-eo", "pid,ppid,etime,pcpu,pmem,args", "--sort=-pcpu")
		if err != nil {
			return "", err
		}
		lines := strings.Split(raw, "\n")
		var b strings.Builder
		if len(lines) > 0 {
			b.WriteString(lines[0] + "\n")
		}
		shown := 0
		for _, l := range lines[1:] {
			if name != "" && !strings.Contains(strings.ToLower(l), strings.ToLower(name)) {
				continue
			}
			if strings.Contains(l, " ps -eo ") {
				continue
			}
			b.WriteString(clipText(l, 220) + "\n")
			if shown++; shown >= 30 {
				break
			}
		}
		if shown == 0 {
			b.WriteString("no matching process\n")
		}
		return b.String(), nil
	case "resources":
		return resources(t.root), nil
	case "docker":
		if _, err := exec.LookPath("docker"); err != nil {
			return "docker is not installed", nil
		}
		return run(ctx, "docker", "ps", "-a", "--format", "table {{.Names}}\t{{.Status}}\t{{.Ports}}\t{{.Image}}")
	case "versions":
		var b strings.Builder
		for _, c := range [][]string{{"node", "--version"}, {"npm", "--version"}, {"go", "version"}, {"python3", "--version"}, {"git", "--version"}, {"docker", "--version"}, {"psql", "--version"}} {
			if _, err := exec.LookPath(c[0]); err != nil {
				fmt.Fprintf(&b, "%s: not installed\n", c[0])
				continue
			}
			out, err := run(ctx, c[0], c[1:]...)
			if err != nil {
				out = "error: " + err.Error()
			}
			fmt.Fprintf(&b, "%s: %s\n", c[0], firstLine(strings.TrimSpace(out)))
		}
		return b.String(), nil
	}
	return "", fmt.Errorf("unknown action %q", args.Action)
}

func run(ctx context.Context, name string, args ...string) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, name, args...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	if err != nil && out.Len() == 0 {
		return "", fmt.Errorf("%s: %w", name, err)
	}
	return strings.TrimRight(out.String(), "\n"), nil
}

var ssProc = regexp.MustCompile(`users:\(\("([^"]+)",pid=(\d+)`)

// listeningPorts lists TCP listeners; port>0 keeps only that port.
func listeningPorts(ctx context.Context, port int) (string, error) {
	raw, err := run(ctx, "ss", "-ltnpH")
	if err != nil {
		raw, err = run(ctx, "netstat", "-ltnp")
		if err != nil {
			return "", errors.New("neither ss nor netstat is available")
		}
	}
	var b strings.Builder
	found := 0
	for _, line := range strings.Split(raw, "\n") {
		f := strings.Fields(line)
		if len(f) < 4 {
			continue
		}
		local := f[3]
		p := local[strings.LastIndex(local, ":")+1:]
		pn, err := strconv.Atoi(p)
		if err != nil || (port > 0 && pn != port) {
			continue
		}
		proc := "(process hidden: owned by another user)"
		if m := ssProc.FindStringSubmatch(line); m != nil {
			proc = m[1] + " pid " + m[2]
			if cmdline, err := os.ReadFile("/proc/" + m[2] + "/cmdline"); err == nil {
				proc += ": " + clipText(strings.ReplaceAll(string(cmdline), "\x00", " "), 160)
			}
		}
		fmt.Fprintf(&b, "%-24s %s\n", local, proc)
		found++
	}
	if found == 0 {
		if port > 0 {
			return fmt.Sprintf("nothing listens on port %d\n", port), nil
		}
		return "no listening TCP ports\n", nil
	}
	return b.String(), nil
}

func probePort(ctx context.Context, port int) string {
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		return "tcp connect: failed (" + err.Error() + ")\n"
	}
	conn.Close()
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(cctx, http.MethodGet, "http://"+addr+"/", nil)
	client, err := tlsconf.Client(tlsconf.Local, 0, false)
	if err != nil {
		return "tcp connect: ok; http: " + err.Error() + "\n"
	}
	resp, err := client.Do(req)
	if err != nil {
		return "tcp connect: ok; http: no HTTP answer (" + clipText(err.Error(), 120) + ")\n"
	}
	resp.Body.Close()
	return fmt.Sprintf("tcp connect: ok; http GET /: %d %s (server: %s)\n", resp.StatusCode, http.StatusText(resp.StatusCode), resp.Header.Get("Server"))
}

func resources(root string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "cpus: %d (%s/%s)\n", runtime.NumCPU(), runtime.GOOS, runtime.GOARCH)
	if raw, err := os.ReadFile("/proc/loadavg"); err == nil {
		fmt.Fprintf(&b, "load average: %s\n", strings.Join(strings.Fields(string(raw))[:3], " "))
	}
	if raw, err := os.ReadFile("/proc/meminfo"); err == nil {
		vals := map[string]int{}
		for _, l := range strings.Split(string(raw), "\n") {
			f := strings.Fields(l)
			if len(f) >= 2 {
				n, _ := strconv.Atoi(f[1])
				vals[strings.TrimSuffix(f[0], ":")] = n
			}
		}
		fmt.Fprintf(&b, "memory: %.1f GiB available of %.1f GiB; swap free %.1f of %.1f GiB\n",
			float64(vals["MemAvailable"])/1048576, float64(vals["MemTotal"])/1048576,
			float64(vals["SwapFree"])/1048576, float64(vals["SwapTotal"])/1048576)
	}
	if root == "" {
		root = "."
	}
	var st syscall.Statfs_t
	if syscall.Statfs(root, &st) == nil {
		free := float64(st.Bavail) * float64(st.Bsize) / (1 << 30)
		total := float64(st.Blocks) * float64(st.Bsize) / (1 << 30)
		fmt.Fprintf(&b, "disk (workspace filesystem): %.1f GiB free of %.1f GiB\n", free, total)
	}
	return b.String()
}
