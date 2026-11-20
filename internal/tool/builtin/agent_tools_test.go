package builtin

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/semay-cli/minig-v0/internal/safety"
	"github.com/semay-cli/minig-v0/internal/tool"
)

func TestThinkAndPlan(t *testing.T) {
	ctx := WithBoard(context.Background(), NewBoard())
	think := &thinkTool{}
	out, err := think.Execute(ctx, json.RawMessage(`{"thought":"read the handler before editing"}`))
	if err != nil || !strings.Contains(out, "thought recorded") {
		t.Fatalf("think = (%q, %v)", out, err)
	}
	if !strings.Contains(LastThought(ctx), "handler") {
		t.Fatalf("thought was not stored: %q", LastThought(ctx))
	}

	plan := &planTool{}
	out, err = plan.Execute(ctx, json.RawMessage(`{"action":"set","items":[{"id":"p1","content":"read handler","status":"in_progress"},{"id":"p2","content":"edit handler","status":"pending"}]}`))
	if err != nil || !strings.Contains(out, "p1") {
		t.Fatalf("plan set = (%q, %v)", out, err)
	}
	_, err = plan.Execute(ctx, json.RawMessage(`{"action":"update","id":"p2","status":"in_progress"}`))
	if err == nil || !strings.Contains(err.Error(), "in_progress") {
		t.Fatalf("expected one in_progress rejection, got %v", err)
	}
	out, err = plan.Execute(ctx, json.RawMessage(`{"action":"update","id":"p1","status":"completed"}`))
	if err != nil || !strings.Contains(out, "[completed] p1") {
		t.Fatalf("plan update = (%q, %v)", out, err)
	}
	if snap := PlanSnapshot(ctx); !strings.Contains(snap, "edit handler") {
		t.Fatalf("snapshot = %q", snap)
	}
}

func TestCreateFileGlobAndReadNumbers(t *testing.T) {
	root := t.TempDir()
	ws, err := safety.NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	dirs := &mkdirTool{ws: ws}
	if _, err := dirs.Execute(context.Background(), json.RawMessage(`{"path":"db/migrations"}`)); err != nil {
		t.Fatal(err)
	}
	create := &createFileTool{ws: ws}
	if _, err := create.Execute(context.Background(), json.RawMessage(`{"path":"db/migrations/001_users.sql","content":"CREATE TABLE users (id int);\n"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := create.Execute(context.Background(), json.RawMessage(`{"path":"db/migrations/001_users.sql","content":"nope"}`)); err == nil {
		t.Fatal("create_file should refuse an existing file")
	}
	if _, err := create.Execute(context.Background(), json.RawMessage(`{"path":"../outside.txt","content":"x"}`)); err == nil {
		t.Fatal("create_file should reject paths outside the workspace")
	}

	glob := &globFilesTool{ws: ws}
	out, err := glob.Execute(context.Background(), json.RawMessage(`{"pattern":"*.sql"}`))
	if err != nil || !strings.Contains(out, "db/migrations/001_users.sql") {
		t.Fatalf("glob = (%q, %v)", out, err)
	}

	read := &readRangeTool{ws: ws}
	out, err = read.Execute(context.Background(), json.RawMessage(`{"path":"db/migrations/001_users.sql"}`))
	if err != nil || !strings.Contains(out, "     1|CREATE TABLE users") {
		t.Fatalf("numbered read = (%q, %v)", out, err)
	}
}

func TestGitStatusDiffAndCommit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	root := t.TempDir()
	gitCmd := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", args, err, out)
		}
	}
	gitCmd("init")
	gitCmd("config", "user.email", "minig@example.com")
	gitCmd("config", "user.name", "minig")
	if err := os.WriteFile(filepath.Join(root, "note.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ws, err := safety.NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	repo := &gitTool{ws: ws, allowWrite: true}
	out, err := repo.Execute(context.Background(), json.RawMessage(`{"action":"status"}`))
	if err != nil || !strings.Contains(out, "note.txt") {
		t.Fatalf("status = (%q, %v)", out, err)
	}
	if _, err := repo.Execute(context.Background(), json.RawMessage(`{"action":"add","path":"note.txt"}`)); err != nil {
		t.Fatal(err)
	}
	out, err = repo.Execute(context.Background(), json.RawMessage(`{"action":"commit","message":"add note"}`))
	if err != nil || !strings.Contains(strings.ToLower(out), "note") {
		t.Fatalf("commit = (%q, %v)", out, err)
	}
	out, err = repo.Execute(context.Background(), json.RawMessage(`{"action":"log","limit":5}`))
	if err != nil || !strings.Contains(out, "add note") {
		t.Fatalf("log = (%q, %v)", out, err)
	}
	ro := &gitTool{ws: ws, allowWrite: false}
	if _, err := ro.Execute(context.Background(), json.RawMessage(`{"action":"commit","message":"nope"}`)); err == nil {
		t.Fatal("read-only git should reject commit")
	}
}

func TestPostgresSQLGuardsAndQuery(t *testing.T) {
	stmt, err := prepareUserSQL("SELECT 'insert into t values (1)'", false, false)
	if err != nil || !strings.Contains(stmt, "SELECT") {
		t.Fatalf("read-only select = (%q, %v)", stmt, err)
	}
	if _, err := prepareUserSQL("SELECT 1; DROP TABLE users", false, false); err == nil {
		t.Fatal("multiple statements should be rejected")
	}
	if _, err := prepareUserSQL("DROP TABLE users", true, true); err == nil {
		t.Fatal("drop should stay rejected")
	}
	if _, err := prepareUserSQL("INSERT INTO users (id) VALUES (1)", true, false); err == nil {
		t.Fatal("mutation should require enabled writes")
	}
	stmt, err = prepareUserSQL("INSERT INTO users (id) VALUES (1)", true, true)
	if err != nil || !strings.HasPrefix(stmt, "INSERT") {
		t.Fatalf("allowed insert = (%q, %v)", stmt, err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go serveFakePostgres(t, ln)

	_, portText, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{
		"action":   "query",
		"sql":      "SELECT id FROM users",
		"host":     "127.0.0.1",
		"port":     port,
		"user":     "minig",
		"database": "app",
		"sslmode":  "disable",
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := (&postgresTool{}).Execute(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "id") || !strings.Contains(out, "7") || !strings.Contains(out, "SELECT 1") {
		t.Fatalf("query result = %q", out)
	}
}

func TestSCRAMRFC7677(t *testing.T) {
	clientFirst := "n=user,r=rOprNGfwEbeRWgbNEkqO"
	serverFirst := "r=rOprNGfwEbeRWgbNEkqO%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0,s=W22ZaJ0SNY7soEsUEjb6gQ==,i=4096"
	final, serverSig, err := scramClientFinal("pencil", clientFirst, serverFirst)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(final, "p=dHzbZapWIk4jUhN+Ute9ytag9zjfMHgsqmmiz7AndVQ=") {
		t.Fatalf("client proof = %s", final)
	}
	if serverSig != "6rriTRBi23WpRR/wtup+mMhUZUn/dB5nLTJRsjl95G4=" {
		t.Fatalf("server signature = %s", serverSig)
	}
}

func TestToolDiscovery(t *testing.T) {
	root := t.TempDir()
	ws, err := safety.NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	reg, err := tool.NewRegistry(4096, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := RegisterAll(reg, ws, true); err != nil {
		t.Fatal(err)
	}
	listed, err := (&listToolsTool{reg: reg}).Execute(context.Background(), json.RawMessage(`{"category":"files"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(listed, "read_range:") || strings.Contains(listed, "postgres:") {
		t.Fatalf("file index = %s", listed)
	}
	schema, err := (&schemaTool{reg: reg}).Execute(context.Background(), json.RawMessage(`{"tool_name":"read_range"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(schema, `"path"`) || !strings.Contains(schema, "example:") {
		t.Fatalf("schema = %s", schema)
	}
}

func TestRegisterHeadlessOmitsWorkspaceWrites(t *testing.T) {
	reg, err := tool.NewRegistry(4096, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := RegisterHeadless(reg); err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, name := range reg.Names() {
		names[name] = true
	}
	for _, want := range []string{"think", "plan", "postgres"} {
		if !names[want] {
			t.Fatalf("headless missing %s in %v", want, reg.Names())
		}
	}
	for _, banned := range []string{"write_file", "create_file", "git", "glob_files"} {
		if names[banned] {
			t.Fatalf("headless should not register %s", banned)
		}
	}
}

func serveFakePostgres(t *testing.T, ln net.Listener) {
	t.Helper()
	conn, err := ln.Accept()
	if err != nil {
		return
	}
	defer conn.Close()
	var size [4]byte
	if _, err := io.ReadFull(conn, size[:]); err != nil {
		return
	}
	rest := int(binary.BigEndian.Uint32(size[:])) - 4
	if rest < 0 || rest > 1<<20 {
		return
	}
	if _, err := io.ReadFull(conn, make([]byte, rest)); err != nil {
		return
	}
	if err := writePG(conn, 'R', binary.BigEndian.AppendUint32(nil, 0)); err != nil {
		return
	}
	if err := writePG(conn, 'Z', []byte{'I'}); err != nil {
		return
	}
	var hdr [5]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return
	}
	bodyLen := int(binary.BigEndian.Uint32(hdr[1:])) - 4
	if bodyLen < 0 || bodyLen > 1<<20 {
		return
	}
	if _, err := io.ReadFull(conn, make([]byte, bodyLen)); err != nil {
		return
	}

	var desc []byte
	desc = binary.BigEndian.AppendUint16(desc, 1)
	desc = append(desc, []byte("id")...)
	desc = append(desc, 0)
	desc = binary.BigEndian.AppendUint32(desc, 0)
	desc = binary.BigEndian.AppendUint16(desc, 1)
	desc = binary.BigEndian.AppendUint32(desc, 23)
	desc = binary.BigEndian.AppendUint16(desc, 4)
	desc = binary.BigEndian.AppendUint32(desc, ^uint32(0))
	desc = binary.BigEndian.AppendUint16(desc, 0)
	_ = writePG(conn, 'T', desc)

	var row []byte
	row = binary.BigEndian.AppendUint16(row, 1)
	row = binary.BigEndian.AppendUint32(row, 1)
	row = append(row, '7')
	_ = writePG(conn, 'D', row)
	_ = writePG(conn, 'C', append([]byte("SELECT 1"), 0))
	_ = writePG(conn, 'Z', []byte{'I'})
}

func writePG(w io.Writer, typ byte, body []byte) error {
	hdr := make([]byte, 5)
	hdr[0] = typ
	binary.BigEndian.PutUint32(hdr[1:], uint32(4+len(body)))
	_, err := w.Write(append(hdr, body...))
	return err
}
