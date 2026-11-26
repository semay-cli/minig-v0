package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// The autofix pass applies the mechanical fixes an editor would offer
// (remove unused imports, point an import at the file that exists), so the
// model only spends calls on real errors.

var (
	unusedImportErr = regexp.MustCompile(`^((?:src/)?[^(:\s]+\.tsx?)\((\d+),\d+\): error (TS6133|TS6196|TS6192|TS6198): (?:'([^']+)' is declared but|All imports in import declaration are unused)`)
	unknownNameLine = regexp.MustCompile(`^((?:src/)?[^(:\s]+\.tsx?)\((\d+),\d+\): error (?:TS2304|TS2552): Cannot find name '([A-Za-z0-9_$]+)'`)
	wrongMemberErr  = regexp.MustCompile(`^((?:src/)?[^(:\s]+\.tsx?)\((\d+),\d+\): error (?:TS2305|TS2724|TS2459): Module '"([^"]+)"' (?:has no exported member|declares) '([A-Za-z0-9_$]+)'`)
	reactUMDErr     = regexp.MustCompile(`^((?:src/)?[^(:\s]+\.tsx?)\(\d+,\d+\): error TS2686: 'React' refers to a UMD global`)
	typeOnlyErr     = regexp.MustCompile(`^((?:src/)?[^(:\s]+\.tsx?)\((\d+),\d+\): error TS1484: '([^']+)' is a type and must be imported using a type-only import`)
	importLineSpec  = regexp.MustCompile(`from\s+["']([^"']+)["']`)
	namedImports    = regexp.MustCompile(`\{([^}]*)\}`)
)

// autofix applies mechanical fixes for the errors in output, limited to files
// in scope (nil means all). It returns how many files changed.
func autofix(root, output string, scope map[string]bool, files []string) int {
	type edit struct {
		line   int
		name   string // empty: remove the whole import statement
		toType bool   // mark the name as a type-only import instead
		move   bool   // drop only if another file exports the name
	}
	edits := map[string][]edit{}
	addImports := map[string][]string{}
	needReact := map[string]bool{}
	index := exportIndex(root, files)
	unresolved := map[string][]string{}
	for _, raw := range strings.Split(output, "\n") {
		line := strings.TrimSpace(raw)
		if m := unusedImportErr.FindStringSubmatch(line); m != nil {
			if scope != nil && !scope[m[1]] {
				continue
			}
			n, _ := strconv.Atoi(m[2])
			edits[m[1]] = append(edits[m[1]], edit{line: n, name: m[4]})
			continue
		}
		if m := unknownNameLine.FindStringSubmatch(line); m != nil {
			if scope == nil || scope[m[1]] {
				addImports[m[1]] = appendUnique(addImports[m[1]], m[3])
			}
			continue
		}
		if m := wrongMemberErr.FindStringSubmatch(line); m != nil {
			if scope == nil || scope[m[1]] {
				n, _ := strconv.Atoi(m[2])
				edits[m[1]] = append(edits[m[1]], edit{line: n, name: m[4], move: true})
				addImports[m[1]] = appendUnique(addImports[m[1]], m[4])
			}
			continue
		}
		if m := reactUMDErr.FindStringSubmatch(line); m != nil {
			if scope == nil || scope[m[1]] {
				needReact[m[1]] = true
			}
			continue
		}
		if m := typeOnlyErr.FindStringSubmatch(line); m != nil {
			if scope != nil && !scope[m[1]] {
				continue
			}
			n, _ := strconv.Atoi(m[2])
			edits[m[1]] = append(edits[m[1]], edit{line: n, name: m[3], toType: true})
			continue
		}
		if m := missingModuleErr.FindStringSubmatch(line); m != nil {
			if scope != nil && !scope[m[1]] {
				continue
			}
			unresolved[m[1]] = append(unresolved[m[1]], m[2])
		}
	}
	changed := map[string]bool{}
	for _, file := range syntaxErrorFilesIn(output, scope) {
		if closeBracketStrings(root, file) {
			changed[file] = true
		}
	}
	for file, es := range edits {
		path := filepath.Join(root, filepath.FromSlash(file))
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		lines := strings.Split(string(raw), "\n")
		dirty := false
		for _, e := range es {
			start, end, ok := importSpan(lines, e.line-1)
			if !ok {
				continue // only import statements are touched
			}
			stmt := collapseImport(lines[start : end+1])
			if e.move {
				if _, ok := pickExporter(index, file, e.name); !ok {
					continue
				}
			}
			var next string
			if e.toType {
				next, ok = markTypeImport(stmt, e.name)
			} else {
				next, ok = dropImportName(stmt, e.name)
			}
			if !ok {
				continue
			}
			lines[start] = next
			for k := start + 1; k <= end; k++ {
				lines[k] = "\x00"
			}
			dirty = true
		}
		if dirty {
			out := make([]string, 0, len(lines))
			for _, l := range lines {
				if l != "\x00" {
					out = append(out, l)
				}
			}
			if os.WriteFile(path, []byte(strings.Join(out, "\n")), 0o644) == nil {
				changed[file] = true
			}
		}
	}
	for file, names := range addImports {
		if addMissingImports(root, file, names, index, needReact[file]) {
			changed[file] = true
		}
		delete(needReact, file)
	}
	for file := range needReact {
		if addMissingImports(root, file, nil, index, true) {
			changed[file] = true
		}
	}
	for file, specs := range unresolved {
		path := filepath.Join(root, filepath.FromSlash(file))
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		text := string(raw)
		dirty := false
		for _, spec := range specs {
			target, ok := correctImportTarget(root, file, spec, files)
			if !ok {
				continue
			}
			rel := relImport(file, target)
			for _, q := range []string{`"`, `'`} {
				old := "from " + q + spec + q
				if strings.Contains(text, old) {
					text = strings.ReplaceAll(text, old, "from "+q+rel+q)
					dirty = true
				}
			}
		}
		if dirty && os.WriteFile(path, []byte(text), 0o644) == nil {
			changed[file] = true
		}
	}
	return len(changed)
}

// dropImportName removes one name from a single-line import, or marks the
// line for removal ("\x00") when nothing is left or name is empty.
func dropImportName(line, name string) (string, bool) {
	if name == "" {
		return "\x00", true
	}
	m := namedImports.FindStringSubmatchIndex(line)
	if m == nil {
		// Default or namespace import: `import X from` / `import * as X from`.
		head := strings.TrimSpace(line[:strings.Index(line, " from ")])
		if strings.HasSuffix(head, " "+name) {
			return "\x00", true
		}
		return line, false
	}
	inner := line[m[2]:m[3]]
	var keep []string
	found := false
	for _, part := range strings.Split(inner, ",") {
		p := strings.TrimSpace(part)
		if p == "" {
			continue
		}
		local := p
		if i := strings.Index(p, " as "); i > 0 {
			local = strings.TrimSpace(p[i+4:])
		}
		local = strings.TrimSpace(strings.TrimPrefix(local, "type "))
		if local == name {
			found = true
			continue
		}
		keep = append(keep, p)
	}
	if !found {
		// A default import beside braces: `import X, { a } from`.
		before := line[:m[0]]
		if strings.Contains(before, " "+name+",") {
			return strings.Replace(line, " "+name+",", "", 1), true
		}
		return line, false
	}
	before := strings.TrimSpace(line[:m[0]])
	if len(keep) == 0 {
		// `import Default, {}` keeps the default.
		if strings.HasSuffix(before, ",") && before != "import ," {
			return strings.TrimSuffix(before, ",") + line[m[1]:], true
		}
		return "\x00", true
	}
	return line[:m[2]] + " " + strings.Join(keep, ", ") + " " + line[m[3]:], true
}

// correctImportTarget finds the file an unresolvable import meant: an alias or
// src-rooted path that exists, or a unique file with the same name.
func correctImportTarget(root, importer, spec string, files []string) (string, bool) {
	var base string
	switch {
	case strings.HasPrefix(spec, "@/"):
		base = "src/" + strings.TrimPrefix(spec, "@/")
	case strings.HasPrefix(spec, "src/"):
		base = spec
	case strings.HasPrefix(spec, "."):
		base = ""
	default:
		return "", false // a package
	}
	if base != "" {
		for _, ext := range []string{".ts", ".tsx", "/index.ts", "/index.tsx"} {
			if fileExists(root, base+ext) {
				return base + ext, true
			}
		}
	}
	name := filepath.Base(spec)
	var hits []string
	for _, f := range files {
		stem := strings.TrimSuffix(strings.TrimSuffix(f, ".tsx"), ".ts")
		if filepath.Base(stem) == name && f != importer && strings.HasPrefix(f, "src/") {
			hits = append(hits, f)
		}
	}
	if len(hits) == 1 {
		return hits[0], true
	}
	// Several files share the name (features/apps/api.ts, features/clients/api.ts):
	// the importer means the one in its own feature.
	if feat := featureOf(importer); feat != "" {
		var local []string
		for _, h := range hits {
			if featureOf(h) == feat {
				local = append(local, h)
			}
		}
		if len(local) == 1 {
			return local[0], true
		}
	}
	return "", false
}

// relImport is the relative specifier from importer to target, without extension.
func relImport(importer, target string) string {
	t := strings.TrimSuffix(strings.TrimSuffix(target, ".tsx"), ".ts")
	t = strings.TrimSuffix(t, "/index")
	rel, err := filepath.Rel(filepath.Dir(importer), t)
	if err != nil {
		return t
	}
	rel = filepath.ToSlash(rel)
	if !strings.HasPrefix(rel, ".") {
		rel = "./" + rel
	}
	return rel
}

// importSpan finds the import statement that contains line idx (0-based),
// including statements that span several lines.
func importSpan(lines []string, idx int) (int, int, bool) {
	if idx < 0 || idx >= len(lines) {
		return 0, 0, false
	}
	start := -1
	for i := idx; i >= 0 && i > idx-40; i-- {
		t := strings.TrimSpace(lines[i])
		if strings.HasPrefix(t, "import ") {
			start = i
			break
		}
		if i != idx && (strings.HasSuffix(t, ";") || strings.HasSuffix(t, "}")) && !strings.HasSuffix(t, ",") && strings.Contains(t, " from ") {
			return 0, 0, false
		}
	}
	if start < 0 || lines[start] == "\x00" {
		return 0, 0, false
	}
	for i := start; i < len(lines) && i < start+40; i++ {
		if strings.Contains(lines[i], " from ") || strings.Contains(lines[i], "} from") {
			if i < idx {
				return 0, 0, false
			}
			return start, i, true
		}
	}
	return 0, 0, false
}

// collapseImport joins a multi-line import into one line.
func collapseImport(lines []string) string {
	parts := make([]string, 0, len(lines))
	for _, l := range lines {
		parts = append(parts, strings.TrimSpace(l))
	}
	joined := strings.Join(parts, " ")
	joined = strings.ReplaceAll(joined, "{ ", "{ ")
	joined = strings.ReplaceAll(joined, ", }", " }")
	return strings.Join(strings.Fields(joined), " ")
}

// markTypeImport adds "type" before a named import that is only a type.
func markTypeImport(stmt, name string) (string, bool) {
	if strings.HasPrefix(stmt, "import type ") {
		return stmt, false
	}
	pat := regexp.MustCompile(`([{,]\s*)(` + regexp.QuoteMeta(name) + `)(\s*(?:as\s+\w+\s*)?[,}])`)
	if !pat.MatchString(stmt) {
		return stmt, false
	}
	return pat.ReplaceAllString(stmt, "${1}type ${2}${3}"), true
}

// knownPackages may be installed automatically when an import names them:
// the stack the user asked for plus the primitives shadcn components use.
var knownPackages = map[string]bool{
	"react-router-dom": true, "@tanstack/react-query": true, "axios": true, "react-hook-form": true,
	"@hookform/resolvers": true, "zod": true, "lucide-react": true, "recharts": true, "clsx": true,
	"tailwind-merge": true, "class-variance-authority": true,
}

// missingPackages lists known packages that imports need but node_modules lacks.
func missingPackages(root, output string) []string {
	seen := map[string]bool{}
	var out []string
	for raw := range strings.SplitSeq(output, "\n") {
		m := missingModuleErr.FindStringSubmatch(strings.TrimSpace(raw))
		if m == nil {
			continue
		}
		spec := m[2]
		if strings.HasPrefix(spec, ".") || strings.HasPrefix(spec, "@/") || strings.HasPrefix(spec, "src/") {
			continue
		}
		parts := strings.Split(spec, "/")
		pkg := parts[0]
		if strings.HasPrefix(pkg, "@") && len(parts) > 1 {
			pkg = parts[0] + "/" + parts[1]
		}
		if !knownPackages[pkg] && !strings.HasPrefix(pkg, "@radix-ui/react-") {
			continue
		}
		if fileExists(root, filepath.Join("node_modules", pkg, "package.json")) || seen[pkg] {
			continue
		}
		seen[pkg] = true
		out = append(out, pkg)
	}
	return out
}

type exportInfo struct {
	file   string
	isType bool
}

var exportDecl = regexp.MustCompile(`(?m)^export\s+(?:declare\s+)?(?:default\s+)?(?:async\s+)?(function|const|let|class|type|interface|enum)\s+([A-Za-z0-9_$]+)`)

// exportIndex maps each exported name to the project files that export it.
func exportIndex(root string, files []string) map[string][]exportInfo {
	idx := map[string][]exportInfo{}
	for _, f := range files {
		if !(strings.HasSuffix(f, ".ts") || strings.HasSuffix(f, ".tsx")) {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(f)))
		if err != nil {
			continue
		}
		for _, m := range exportDecl.FindAllStringSubmatch(string(raw), -1) {
			idx[m[2]] = append(idx[m[2]], exportInfo{file: f, isType: m[1] == "type" || m[1] == "interface"})
		}
	}
	return idx
}

// pickExporter chooses the file to import a name from: the only exporter, or
// the one in the importer's feature, or the one in src/lib or src/types.
func pickExporter(idx map[string][]exportInfo, importer, name string) (exportInfo, bool) {
	var cands []exportInfo
	for _, e := range idx[name] {
		if e.file != importer {
			cands = append(cands, e)
		}
	}
	if len(cands) == 1 {
		return cands[0], true
	}
	for _, pref := range []func(exportInfo) bool{
		func(e exportInfo) bool { return featureOf(e.file) != "" && featureOf(e.file) == featureOf(importer) },
		func(e exportInfo) bool {
			return strings.HasPrefix(e.file, "src/lib/") || strings.HasPrefix(e.file, "src/types/")
		},
	} {
		var hit []exportInfo
		for _, e := range cands {
			if pref(e) {
				hit = append(hit, e)
			}
		}
		if len(hit) == 1 {
			return hit[0], true
		}
	}
	return exportInfo{}, false
}

// addMissingImports inserts imports for names the file uses but never
// imports, when one project file clearly exports each name.
func addMissingImports(root, file string, names []string, idx map[string][]exportInfo, react bool) bool {
	path := filepath.Join(root, filepath.FromSlash(file))
	raw, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	text := string(raw)
	var adds []string
	if react && !strings.Contains(text, `from "react"`) && !strings.Contains(text, `from 'react'`) {
		adds = append(adds, `import * as React from "react";`)
	} else if react && !regexp.MustCompile(`import\s+(?:\*\s+as\s+)?React\b`).MatchString(text) {
		adds = append(adds, `import * as React from "react";`)
	}
	for _, name := range names {
		if regexp.MustCompile(`(?m)^(?:export\s+)?(?:const|let|function|class|type|interface)\s+` + regexp.QuoteMeta(name) + `\b`).MatchString(text) {
			continue // declared locally
		}
		e, ok := pickExporter(idx, file, name)
		if !ok {
			continue
		}
		kw := "import"
		if e.isType {
			kw = "import type"
		}
		line := fmt.Sprintf(`%s { %s } from "%s";`, kw, name, relImport(file, e.file))
		if !strings.Contains(text, line) {
			adds = append(adds, line)
		}
	}
	if len(adds) == 0 {
		return false
	}
	lines := strings.Split(text, "\n")
	at := 0
	for i, l := range lines {
		if strings.HasPrefix(strings.TrimSpace(l), "import ") {
			// skip to the end of this import statement
			for j := i; j < len(lines) && j < i+40; j++ {
				if strings.Contains(lines[j], " from ") || strings.HasSuffix(strings.TrimSpace(lines[j]), ";") {
					at = j + 1
					break
				}
			}
		}
	}
	out := append(append(append([]string{}, lines[:at]...), adds...), lines[at:]...)
	return os.WriteFile(path, []byte(strings.Join(out, "\n")), 0o644) == nil
}

func appendUnique(list []string, v string) []string {
	if slices.Contains(list, v) {
		return list
	}
	return append(list, v)
}

var unclosedIndexString = regexp.MustCompile(`\["([A-Za-z_$][A-Za-z0-9_$]*)\]`)

// closeBracketStrings repairs index types whose string lost its closing quote,
// e.g. Schema["_input] -> Schema["_input"].
func closeBracketStrings(root, file string) bool {
	path := filepath.Join(root, filepath.FromSlash(file))
	raw, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	fixed := unclosedIndexString.ReplaceAllString(string(raw), `["$1"]`)
	if fixed == string(raw) {
		return false
	}
	return os.WriteFile(path, []byte(fixed), 0o644) == nil
}

func syntaxErrorFilesIn(output string, scope map[string]bool) []string {
	var out []string
	for _, f := range syntaxErrorFiles(output) {
		if scope == nil || scope[f] {
			out = append(out, f)
		}
	}
	return out
}
