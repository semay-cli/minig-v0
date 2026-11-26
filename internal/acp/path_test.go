package acp

import (
	"path/filepath"
	"testing"
)

func TestAbsPathUsesWorkingDirectory(t *testing.T) {
	root := t.TempDir()
	d := &ideDelegate{root: root}

	got, err := d.absPath("Todo.md")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(root, "Todo.md"); got != want {
		t.Fatalf("absPath(Todo.md) = %q, want %q", got, want)
	}

	got, err = d.absPath(filepath.Join(root, "docs", "Todo.md"))
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(root, "docs", "Todo.md"); got != want {
		t.Fatalf("absolute path = %q, want %q", got, want)
	}

	if _, err := d.absPath("../Todo.md"); err == nil {
		t.Fatal("path outside the working directory was accepted")
	}
}

func TestAbsPathFileURI(t *testing.T) {
	root := t.TempDir()
	d := &ideDelegate{root: root}
	got, err := d.absPath("file://" + filepath.Join(root, "Todo.md"))
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(root, "Todo.md"); got != want {
		t.Fatalf("file URI = %q, want %q", got, want)
	}
}
