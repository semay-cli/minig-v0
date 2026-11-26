package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDropImportName(t *testing.T) {
	cases := map[[2]string]string{
		{`import { a, b, type C } from "x";`, "b"}:               `import { a, type C } from "x";`,
		{`import { a } from "x";`, "a"}:                          "\x00",
		{`import React, { useState } from "react";`, "useState"}: `import React from "react";`,
		{`import * as React from "react";`, "React"}:             "\x00",
		{`import { Foo as Bar } from "x";`, "Bar"}:               "\x00",
		{`import { a } from "x";`, ""}:                           "\x00",
	}
	for in, want := range cases {
		got, ok := dropImportName(in[0], in[1])
		if !ok || got != want {
			t.Errorf("drop %q from %q = %q %v, want %q", in[1], in[0], got, ok, want)
		}
	}
}

func TestAutofixRemovesUnusedAndFixesPaths(t *testing.T) {
	root := t.TempDir()
	write := func(rel, body string) {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("src/lib/utils.ts", "export function cn() { return '' }\n")
	write("src/components/ui/badge.tsx", "import { cn } from \"@/lib/utils\";\nimport { useState, useMemo } from \"react\";\nexport const B = () => cn();\n")
	output := "src/components/ui/badge.tsx(1,20): error TS2307: Cannot find module '@/lib/utils' or its corresponding type declarations.\n" +
		"src/components/ui/badge.tsx(2,10): error TS6133: 'useState' is declared but its value is never read.\n" +
		"src/components/ui/badge.tsx(2,20): error TS6133: 'useMemo' is declared but its value is never read.\n"
	files := []string{"src/lib/utils.ts", "src/components/ui/badge.tsx"}
	if n := autofix(root, output, nil, files); n != 1 {
		t.Fatalf("changed %d files", n)
	}
	raw, _ := os.ReadFile(filepath.Join(root, "src/components/ui/badge.tsx"))
	got := string(raw)
	if !strings.Contains(got, `from "../../lib/utils"`) || strings.Contains(got, "react") {
		t.Fatalf("badge.tsx = %q", got)
	}
}

func TestCorrectImportTargetPrefersOwnFeature(t *testing.T) {
	files := []string{"src/features/apps/api.ts", "src/features/clients/api.ts", "src/features/clients/components/Page.tsx"}
	got, ok := correctImportTarget(t.TempDir(), "src/features/clients/components/Page.tsx", "../../api", files)
	if !ok || got != "src/features/clients/api.ts" {
		t.Fatalf("got %q %v", got, ok)
	}
	if rel := relImport("src/features/clients/components/Page.tsx", got); rel != "../api" {
		t.Fatalf("rel = %q", rel)
	}
}

func TestAutofixMultilineAndTypeOnly(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	src := "import {\n  useState,\n  useMemo,\n} from \"react\";\nimport axios, { AxiosInstance } from \"axios\";\nexport const x = useState;\n"
	if err := os.WriteFile(filepath.Join(root, "src", "a.ts"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	output := "src/a.ts(3,3): error TS6133: 'useMemo' is declared but its value is never read.\n" +
		"src/a.ts(5,17): error TS1484: 'AxiosInstance' is a type and must be imported using a type-only import when 'verbatimModuleSyntax' is enabled.\n"
	if n := autofix(root, output, nil, []string{"src/a.ts"}); n != 1 {
		t.Fatalf("changed %d", n)
	}
	raw, _ := os.ReadFile(filepath.Join(root, "src", "a.ts"))
	got := string(raw)
	if !strings.Contains(got, `import { useState } from "react";`) || !strings.Contains(got, `import axios, { type AxiosInstance } from "axios";`) || strings.Contains(got, "useMemo") {
		t.Fatalf("got %q", got)
	}
}

func TestMissingPackagesOnlyKnown(t *testing.T) {
	out := "src/a.tsx(1,1): error TS2307: Cannot find module '@hookform/resolvers/zod' or its corresponding type declarations.\n" +
		"src/a.tsx(2,1): error TS2307: Cannot find module 'made-up-lib' or its corresponding type declarations.\n" +
		"src/a.tsx(3,1): error TS2307: Cannot find module '../x' or its corresponding type declarations.\n"
	got := missingPackages(t.TempDir(), out)
	if len(got) != 1 || got[0] != "@hookform/resolvers" {
		t.Fatalf("got %v", got)
	}
}

func TestAutofixAddsAndMovesImports(t *testing.T) {
	root := t.TempDir()
	write := func(rel, body string) {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("src/lib/types.ts", "export type ApiResponse<T> = { data?: T }\n")
	write("src/features/users/api.ts", "export async function listUsers() { return 1 }\n")
	write("src/features/users/page.tsx", "import { listUsers } from \"../../lib/types\";\nexport const r: ApiResponse<number> = { data: 1 };\nexport const f = listUsers;\n")
	files := []string{"src/lib/types.ts", "src/features/users/api.ts", "src/features/users/page.tsx"}
	out := "src/features/users/page.tsx(2,17): error TS2304: Cannot find name 'ApiResponse'.\n" +
		"src/features/users/page.tsx(1,10): error TS2305: Module '\"../../lib/types\"' has no exported member 'listUsers'.\n"
	if n := autofix(root, out, nil, files); n != 1 {
		t.Fatalf("changed %d", n)
	}
	raw, _ := os.ReadFile(filepath.Join(root, "src/features/users/page.tsx"))
	got := string(raw)
	if !strings.Contains(got, `import type { ApiResponse } from "../../lib/types";`) || !strings.Contains(got, `import { listUsers } from "./api";`) || strings.Contains(got, `{ listUsers } from "../../lib/types"`) {
		t.Fatalf("got %q", got)
	}
}

func TestCloseBracketStrings(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "a.tsx")
	if err := os.WriteFile(p, []byte(`type V = A["_input] | B["_input"];`), 0o644); err != nil {
		t.Fatal(err)
	}
	if !closeBracketStrings(root, "a.tsx") {
		t.Fatal("not fixed")
	}
	raw, _ := os.ReadFile(p)
	if string(raw) != `type V = A["_input"] | B["_input"];` {
		t.Fatalf("got %q", raw)
	}
}
