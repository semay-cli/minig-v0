package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/semay-cli/minig-v0/internal/safety"
)

type missingFileDelegate struct{}

func (missingFileDelegate) SupportsRead() bool     { return true }
func (missingFileDelegate) SupportsWrite() bool    { return false }
func (missingFileDelegate) SupportsTerminal() bool { return false }
func (missingFileDelegate) ReadTextFile(context.Context, string, int, int) (string, error) {
	return "", errors.New("resource not found")
}
func (missingFileDelegate) WriteTextFile(context.Context, string, string) (string, error) {
	return "", errors.New("resource not found")
}
func (missingFileDelegate) CreateTerminal(context.Context, string, string) (string, error) {
	return "", errors.New("resource not found")
}

func TestReadRangeFindsFileWhenIDEMissesIt(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := "milestone 17: rerun the last batch\n"
	if err := os.WriteFile(filepath.Join(root, "docs", "Todo.md"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	ws, err := safety.NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithEditorDelegate(context.Background(), missingFileDelegate{})
	out, err := (&readRangeTool{ws: ws}).Execute(ctx, json.RawMessage(`{"path":"Todo.md"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "docs/Todo.md") || !strings.Contains(out, "milestone 17") {
		t.Fatalf("read = %q", out)
	}
}

type emptyIDE struct{}

func (emptyIDE) SupportsRead() bool     { return true }
func (emptyIDE) SupportsWrite() bool    { return false }
func (emptyIDE) SupportsTerminal() bool { return false }
func (emptyIDE) ReadTextFile(context.Context, string, int, int) (string, error) {
	return "", nil
}
func (emptyIDE) WriteTextFile(context.Context, string, string) (string, error) {
	return "", errors.New("no write")
}
func (emptyIDE) CreateTerminal(context.Context, string, string) (string, error) {
	return "", errors.New("no term")
}

func TestReadRangeUsesDiskWhenIDEReturnsEmpty(t *testing.T) {
	root := t.TempDir()
	body := "milestone 17: ship the report\n"
	if err := os.WriteFile(filepath.Join(root, "Todo.md"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	ws, err := safety.NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithEditorDelegate(context.Background(), emptyIDE{})
	out, err := (&readRangeTool{ws: ws}).Execute(ctx, json.RawMessage(`{"path":"Todo.md"}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "empty file") || !strings.Contains(out, "milestone 17") {
		t.Fatalf("read = %q", out)
	}
}

func TestReadRangePrefersFileThatHasText(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "Todo.md"), []byte(" \n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "docs", "Todo.md"), []byte("- milestone 4: write the notes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ws, err := safety.NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	out, err := (&readRangeTool{ws: ws}).Execute(context.Background(), json.RawMessage(`{"path":"Todo.md"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "docs/Todo.md") || !strings.Contains(out, "milestone 4") {
		t.Fatalf("read = %q", out)
	}
}

func TestReadRangeMissingFileNamesWorkingDirectory(t *testing.T) {
	root := t.TempDir()
	ws, err := safety.NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithEditorDelegate(context.Background(), missingFileDelegate{})
	_, err = (&readRangeTool{ws: ws}).Execute(ctx, json.RawMessage(`{"path":"Todo.md"}`))
	if err == nil || !strings.Contains(err.Error(), root) || !strings.Contains(err.Error(), "Todo.md") {
		t.Fatalf("err = %v", err)
	}
}
