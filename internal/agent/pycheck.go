package agent

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/semay-cli/minig-v0/internal/textutil"
)

// Facts about planned Python code that no model has to judge: which programs
// a command needs, whether imports resolve in the project's environment,
// whether each module loads, and whether models match the live tables.

var (
	venvProgram  = regexp.MustCompile(`(?:^|[\s;&|/])\.?venv/bin/([\w.-]+)(?:\s+-m\s+([\w.]+))?`)
	stdlibRunner = map[string]bool{"venv": true, "pip": true, "http": true, "unittest": true, "compileall": true, "py_compile": true, "json": true, "site": true, "ensurepip": true, "timeit": true, "sysconfig": true, "zipfile": true}
	pythonName   = regexp.MustCompile(`^(?:python|pip)[\d.]*$`)
)

// missingPrograms lists programs and modules a command runs from the virtual
// environment that no planned dependency installs.
func (bp *blueprint) missingPrograms(cmd string) []string {
	have := map[string]bool{}
	for _, d := range bp.Dependencies {
		name := packageName(d)
		have[name] = true
		if name == "fastapi" && regexp.MustCompile(`(?i)fastapi\[[^\]]*(?:standard|all)`).MatchString(d) {
			have["uvicorn"] = true
		}
	}
	for _, f := range bp.Files {
		top, _, _ := strings.Cut(f.Path, "/")
		have[packageName(strings.TrimSuffix(top, ".py"))] = true
	}
	var out []string
	for _, m := range venvProgram.FindAllStringSubmatch(cmd, -1) {
		need := m[1]
		if pythonName.MatchString(need) {
			need, _, _ = strings.Cut(m[2], ".")
			if need == "" || stdlibRunner[need] {
				continue
			}
		}
		if !have[packageName(need)] && !contains(out, need) {
			out = append(out, need)
		}
	}
	return out
}

// venvPython is the absolute path of the project environment's interpreter,
// or "". It is absolute because a relative program is looked up from this
// process's folder, not the project's.
func venvPython(root string) string {
	for _, dir := range []string{".venv", "venv"} {
		if fileExists(root, dir+"/bin/python") {
			return filepath.Join(root, dir, "bin", "python")
		}
	}
	return ""
}

// unresolvedImportsScript prints the top-level modules a file imports that
// neither the project nor its environment has. It parses the file and looks
// modules up; it does not run the file.
const unresolvedImportsScript = `import ast, importlib.util, os, sys
sys.path.insert(0, os.getcwd())
missing = set()
for node in ast.walk(ast.parse(open(sys.argv[1], encoding="utf-8").read())):
    names = []
    if isinstance(node, ast.Import):
        names = [a.name for a in node.names]
    elif isinstance(node, ast.ImportFrom) and node.level == 0 and node.module:
        names = [node.module]
    for name in names:
        top = name.split(".")[0]
        if importlib.util.find_spec(top) is None:
            missing.add(top)
print(" ".join(sorted(missing)))`

// unresolvedImports returns the modules a Python file imports that are not
// available, leaving out the plan's own packages that are not written yet.
func (b *planBuild) unresolvedImports(ctx context.Context, file, content string) []string {
	python := venvPython(b.root)
	if python == "" || path.Ext(file) != ".py" {
		return nil
	}
	// The content is checked from a copy outside the project: the file
	// itself is only written once nothing is wrong with it.
	tmp, err := os.CreateTemp("", "minig-*.py")
	if err != nil {
		return nil
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.WriteString(content)
	if closeErr := tmp.Close(); err != nil || closeErr != nil {
		return nil
	}
	out, err := runQuiet(ctx, b.root, python, "-c", unresolvedImportsScript, tmp.Name())
	if err != nil {
		return nil
	}
	planned := map[string]bool{}
	for _, f := range b.bp.Files {
		top, _, _ := strings.Cut(f.Path, "/")
		planned[strings.TrimSuffix(top, ".py")] = true
	}
	var missing []string
	for _, name := range strings.Fields(out) {
		if !planned[name] {
			missing = append(missing, name)
		}
	}
	return missing
}

// importable tells the model which third-party packages its code can use.
// The names come from the environment, so packages that came along with the
// planned ones (pydantic with fastapi) are listed as well.
func (b *planBuild) importable() string {
	python := venvPython(b.root)
	if python == "" {
		return ""
	}
	dirs, err := filepath.Glob(filepath.Join(filepath.Dir(filepath.Dir(python)), "lib", "python3*", "site-packages", "*.dist-info"))
	if err != nil || len(dirs) == 0 {
		return ""
	}
	var names []string
	for _, d := range dirs {
		name, _, _ := strings.Cut(strings.TrimSuffix(filepath.Base(d), ".dist-info"), "-")
		if name != "pip" && name != "setuptools" && name != "wheel" && !contains(names, name) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return textutil.TruncateBytes("Installed packages, the only third-party ones this code can import: "+strings.Join(names, ", "), 1500) + ". Nothing else can be installed, even when an error message or REFERENCE suggests it.\n"
}

var (
	environKey    = regexp.MustCompile(`(?m)^KeyError: '([A-Za-z_][A-Za-z0-9_]*)'\s*$`)
	settingMissed = regexp.MustCompile(`(?m)^([A-Za-z_][A-Za-z0-9_]*)\n\s+Field required\b`)
	addressName   = regexp.MustCompile(`URL|URI|DSN|ENDPOINT`)
	databaseName  = regexp.MustCompile(`DATABASE|^DB|_DB|POSTGRES|PG|SQL`)
)

// missingSettings are the environment variables whose absence is why an
// import failed: os.environ["X"] raised KeyError, or a pydantic settings
// class has required fields. Nothing else counts.
func missingSettings(out string) []string {
	var names []string
	if m := environKey.FindStringSubmatch(out); m != nil && strings.Contains(out, "environ[") {
		names = append(names, m[1])
	}
	if strings.Contains(out, "validation error") && strings.Contains(out, "Settings") {
		for _, m := range settingMissed.FindAllStringSubmatch(out, -1) {
			names = append(names, strings.ToUpper(m[1]))
		}
	}
	return names
}

// checkValue stands in for a setting while a module is imported, so that the
// import shows whether the code is right. It is only in the check's own
// environment, never in a file, and it connects nowhere (port 9 is discard).
func checkValue(name string) string {
	upper := strings.ToUpper(name)
	switch {
	case addressName.MatchString(upper) && databaseName.MatchString(upper):
		return "postgresql://load-check@127.0.0.1:9/load_check"
	case addressName.MatchString(upper):
		return "http://127.0.0.1:9/"
	}
	return "1"
}

// importModule imports one module from the project's environment. When the
// only thing missing is a setting the code reads from the environment, it is
// imported again with a stand-in value, and the setting is recorded in the
// plan: the code is not wrong, the person gives the value when it runs.
func (b *planBuild) importModule(ctx context.Context, python, module string) (string, error) {
	var env []string
	for round := 0; ; round++ {
		out, err := runQuietEnv(ctx, b.root, env, python, "-c", "import importlib, sys; importlib.import_module(sys.argv[1])", module)
		if err == nil || ctx.Err() != nil || round == 12 {
			return out, err
		}
		added := false
		for _, name := range missingSettings(out) {
			if !slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, name+"=") }) {
				env = append(env, name+"="+checkValue(name))
				if !contains(b.bp.Settings, name) {
					b.bp.Settings = append(b.bp.Settings, name)
				}
				added = true
			}
		}
		if !added {
			return out, err
		}
	}
}

// loadModules imports every planned module on its own, so broken code is
// found even in a module that nothing uses. It returns a failure report.
func (b *planBuild) loadModules(ctx context.Context) string {
	python := venvPython(b.root)
	if python == "" {
		return ""
	}
	var report strings.Builder
	failed := 0
	for _, f := range b.bp.Files {
		base := path.Base(f.Path)
		if path.Ext(f.Path) != ".py" || f.Status != "done" || base == "__main__.py" || base == "setup.py" || strings.HasPrefix(base, "test_") || strings.HasPrefix(f.Path, "tests/") || strings.HasPrefix(f.Path, "scripts/") {
			continue
		}
		module := strings.TrimSuffix(strings.ReplaceAll(strings.TrimSuffix(f.Path, ".py"), "/", "."), ".__init__")
		out, err := b.importModule(ctx, python, module)
		if err == nil || ctx.Err() != nil {
			continue
		}
		fmt.Fprintf(&report, "The module %s (%s) does not load:\n%s\n\n", module, f.Path, tail(strings.TrimSpace(out), 1500))
		if failed++; failed == 2 {
			break
		}
	}
	return report.String()
}

// loadFailure imports a module that was just written. It reports only an
// error raised in that file itself: when the error is in another module,
// or that module is not written yet, rewriting this one cannot help.
func (b *planBuild) loadFailure(ctx context.Context, f planFile) string {
	python := venvPython(b.root)
	if python == "" || path.Ext(f.Path) != ".py" || strings.HasPrefix(path.Base(f.Path), "test_") || strings.HasPrefix(f.Path, "tests/") || strings.HasPrefix(f.Path, "scripts/") {
		return ""
	}
	for _, o := range b.bp.Files {
		if contains(f.Deps, o.Path) && o.Status != "done" {
			return ""
		}
	}
	module := strings.TrimSuffix(strings.ReplaceAll(strings.TrimSuffix(f.Path, ".py"), "/", "."), ".__init__")
	out, err := b.importModule(ctx, python, module)
	if err == nil || ctx.Err() != nil || strings.Contains(out, "ModuleNotFoundError") {
		return ""
	}
	if frames := projectFrames(b.root, out); len(frames) == 0 || frames[0] != f.Path {
		return ""
	}
	return loadError(out, f.Path)
}

// loadError keeps what helps rewrite a file: its own lines in the traceback
// and the final error. The interpreter's and libraries' frames are dropped.
func loadError(out, file string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	var keep []string
	last := 0
	for i, l := range lines {
		if strings.HasPrefix(strings.TrimSpace(l), "File \"") {
			last = i
			if strings.Contains(l, "/"+file+"\"") && i+1 < len(lines) {
				_, at, _ := strings.Cut(l, "\", ")
				keep = append(keep, file+" "+at+": "+strings.TrimSpace(lines[i+1]))
			}
		}
	}
	for _, l := range lines[last+1:] {
		// The error starts at the first line that is not indented.
		if l != "" && l[0] != ' ' || len(keep) > 0 && strings.Contains(keep[len(keep)-1], "Error") {
			keep = append(keep, l)
		}
	}
	text := textutil.TruncateBytes(strings.Join(keep, "\n"), 900)
	return text + "\nIf the error suggests a package that is not installed, do not use it; solve it with the installed packages or the standard library."
}

var (
	liveTableLine = regexp.MustCompile(`(?m)^([\w-]+)\.([\w-]+) \(`)
	modelTable    = regexp.MustCompile(`(?m)(?:__tablename__\s*=\s*|\bTable\(\s*)["']([\w.-]+)["']`)
	makesTables   = regexp.MustCompile(`\.(?:create_all|drop_all)\b`)
)

// tableProblem is why a file does not fit the live database: it maps a table
// that is not one of the plan's live tables, or creates or drops tables.
// It only applies when the plan uses live tables.
func (bp *blueprint) tableProblem(file, content string) string {
	if path.Ext(file) != ".py" {
		return ""
	}
	live := map[string]bool{}
	var names []string
	for _, m := range liveTableLine.FindAllStringSubmatch(bp.Database, -1) {
		live[m[2]], live[m[1]+"."+m[2]] = true, true
		names = append(names, m[1]+"."+m[2])
	}
	if len(live) == 0 {
		return ""
	}
	var made []string
	for _, m := range modelTable.FindAllStringSubmatch(content, -1) {
		if !live[m[1]] && !contains(made, m[1]) {
			made = append(made, m[1])
		}
	}
	if len(made) > 0 {
		sort.Strings(made)
		return "it maps tables that are not in the plan's live tables: " + strings.Join(made, ", ") + ". Map only: " + strings.Join(names, ", ")
	}
	if makesTables.MatchString(content) {
		return "it creates or drops tables; the tables already exist in a live database, so only map them"
	}
	return ""
}

// catalogTables lists the "schema.table" names of a schemas listing.
func catalogTables(catalog string, limit int) []string {
	var out []string
	for _, line := range strings.Split(catalog, "\n") {
		head, tables, ok := strings.Cut(line, "): ")
		schema, _, named := strings.Cut(head, " (")
		if !ok || !named {
			continue
		}
		for _, t := range strings.Split(tables, ", ") {
			// A view is listed as "name (view)".
			if name, _, _ := strings.Cut(strings.TrimSpace(t), " "); name != "" && len(out) < limit {
				out = append(out, schema+"."+name)
			}
		}
	}
	return out
}

// fullTableName adds the schema to a bare table name that exists only once.
func fullTableName(name string, all []string) string {
	name = strings.TrimSpace(name)
	if strings.Contains(name, ".") {
		return name
	}
	match := ""
	for _, full := range all {
		if strings.HasSuffix(full, "."+name) {
			if match != "" {
				return name
			}
			match = full
		}
	}
	return firstNonEmpty(match, name)
}

func importProblem(missing []string, bp *blueprint) string {
	return textutil.TruncateBytes(fmt.Sprintf("it imports %s, which the project's environment does not have. It cannot be installed. Use only the standard library and the approved dependencies (%s); to read settings, os.environ is enough", strings.Join(missing, ", "), strings.Join(bp.Dependencies, "; ")), 800)
}
