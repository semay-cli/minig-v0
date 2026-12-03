package agent

import (
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/semay-cli/minig-v0/internal/textutil"
)

// A blueprint is the approved plan of a run that changes files. The local
// model designs it; Go validates it, keeps it on disk, and refuses to write
// code without it. It holds no template: every file, command and check comes
// from the model.

const (
	blueprintName      = "blueprint.json"
	planDocName        = "PLAN.md"
	maxBlueprintFiles  = 28
	maxBlueprintChecks = 10
	maxPerCheck        = 3 // requirements one check may prove
)

// Scopes of a request, decided by the analysis call.
const (
	scopeAnswer  = "answer"  // information or a check; nothing changes
	scopeChange  = "change"  // edits to an existing project
	scopeProject = "project" // a new program or service
)

// textList accepts a JSON list or a single string; small models mix them up.
type textList []string

func (l *textList) UnmarshalJSON(raw []byte) error {
	var many []any
	if json.Unmarshal(raw, &many) == nil {
		for _, v := range many {
			switch x := v.(type) {
			case nil:
			case string:
				*l = append(*l, x)
			default:
				b, _ := json.Marshal(x)
				*l = append(*l, string(b))
			}
		}
		return nil
	}
	var one string
	if json.Unmarshal(raw, &one) == nil && strings.TrimSpace(one) != "" {
		*l = textList{one}
	}
	return nil
}

// requirement is one verifiable part of the request.
type requirement struct {
	ID     string `json:"id"`
	Text   string `json:"text"`
	Source string `json:"source"` // goal, done_when or constraint
}

type researchNote struct {
	Query   string   `json:"query"`
	Results []string `json:"results,omitempty"`
	Source  string   `json:"source,omitempty"`
	Excerpt string   `json:"excerpt,omitempty"`
	Error   string   `json:"error,omitempty"`
}

// statusSkipped is a file or setup command the build set aside, because it
// could not be made to work or the person said to move on. The rest of the
// plan is built without it.
const statusSkipped = "skipped"

type planFile struct {
	Path    string   `json:"path"`
	Purpose string   `json:"purpose"`
	Deps    textList `json:"deps,omitempty"`
	Status  string   `json:"status,omitempty"`
	Skipped string   `json:"skipped,omitempty"` // why it was set aside
}

type planCommand struct {
	Command string   `json:"command"`
	Purpose string   `json:"purpose,omitempty"`
	Needs   textList `json:"needs,omitempty"`
	Status  string   `json:"status,omitempty"`
	Skipped string   `json:"skipped,omitempty"` // why it was set aside
}

type planRun struct {
	Command string `json:"command,omitempty"`
	URL     string `json:"url,omitempty"`
}

type planCheck struct {
	Requirements textList `json:"requirements"`
	Type         string   `json:"type"` // command, http or browser
	Target       string   `json:"target"`
	Expect       textList `json:"expect,omitempty"`
	Status       string   `json:"status,omitempty"` // met or not met
	Evidence     string   `json:"evidence,omitempty"`
}

type blueprint struct {
	TaskID       string         `json:"task_id,omitempty"`
	Request      string         `json:"request,omitempty"`
	Goal         string         `json:"goal,omitempty"`
	Scope        string         `json:"scope,omitempty"`
	Requirements []requirement  `json:"requirements,omitempty"`
	Research     []researchNote `json:"research,omitempty"`
	Facts        string         `json:"facts,omitempty"`
	Database     string         `json:"database,omitempty"`
	API          string         `json:"api,omitempty"` // summary of the API spec the request gave

	Architecture textList      `json:"architecture"`
	Dependencies textList      `json:"dependencies"`
	Files        []planFile    `json:"files"`
	Setup        []planCommand `json:"setup"`
	Run          planRun       `json:"run"`
	Checks       []planCheck   `json:"checks"`

	Rounds   int  `json:"rounds,omitempty"`
	Approved bool `json:"approved"`
	// Pending is a plan with problems left that waits for the person to
	// confirm it.
	Pending bool `json:"pending,omitempty"`
	// Settings are environment variables the code reads when it loads, as
	// found by importing it. Their values are the person's to give.
	Settings textList `json:"settings,omitempty"`
}

// parseBlueprint reads the design part of a model reply.
func parseBlueprint(raw string) (*blueprint, bool) {
	obj, ok := extractJSONObject(raw)
	if !ok {
		return nil, false
	}
	var wrapped struct {
		Plan json.RawMessage `json:"plan"`
	}
	if json.Unmarshal([]byte(obj), &wrapped) == nil && len(wrapped.Plan) > 0 && wrapped.Plan[0] == '{' {
		obj = string(wrapped.Plan)
	}
	var bp blueprint
	if json.Unmarshal([]byte(obj), &bp) != nil || (len(bp.Files) == 0 && len(bp.Checks) == 0 && len(bp.Setup) == 0) {
		return nil, false
	}
	bp.normalize()
	return &bp, true
}

// normalize cleans the text of a plan without changing its design.
func (bp *blueprint) normalize() {
	bp.Approved = false
	bp.Architecture = compactList(bp.Architecture)
	bp.Dependencies = compactList(bp.Dependencies)
	rel := func(p string) string {
		p = strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
		if p == "" {
			return ""
		}
		// .minig is minig's own folder, never a place for project files;
		// a model that saw it named took it for the project root.
		return strings.TrimPrefix(path.Clean(p), ".minig/")
	}
	for i := range bp.Files {
		f := &bp.Files[i]
		f.Path, f.Purpose, f.Status = rel(f.Path), textutil.CompactWhitespace(f.Purpose), ""
		for j := range f.Deps {
			f.Deps[j] = rel(f.Deps[j])
		}
	}
	for i := range bp.Setup {
		c := &bp.Setup[i]
		c.Command, c.Status = strings.TrimSpace(c.Command), ""
		for j := range c.Needs {
			c.Needs[j] = rel(c.Needs[j])
		}
	}
	for i := range bp.Files {
		f := &bp.Files[i]
		var deps textList
		for _, d := range f.Deps {
			// A file does not import itself, and a list of packages
			// imports nothing.
			if d = bp.plannedPath(d); d != "" && d != f.Path && !isManifest(f.Path) && !contains(deps, d) {
				deps = append(deps, d)
			}
		}
		f.Deps = deps
	}
	// The environment exists once an earlier command has created it.
	created := ""
	for i := range bp.Setup {
		c := &bp.Setup[i]
		var needs textList
		for _, n := range c.Needs {
			if n != "" && (created == "" || n != created && !strings.HasPrefix(n, created+"/")) {
				needs = append(needs, n)
			}
		}
		c.Needs = needs
		if m := venvCreate.FindStringSubmatch(c.Command); m != nil {
			created = path.Clean(strings.Trim(firstNonEmpty(m[1], m[2], ".venv"), `"'`))
		}
	}
	bp.Run.Command = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(bp.Run.Command), "&"))
	bp.Run.URL = strings.TrimSpace(bp.Run.URL)
	for i := range bp.Checks {
		c := &bp.Checks[i]
		c.Type, c.Target = strings.ToLower(strings.TrimSpace(c.Type)), strings.TrimSpace(c.Target)
		c.Status, c.Evidence = "", ""
		c.Expect = compactList(c.Expect)
		for j := range c.Requirements {
			c.Requirements[j] = strings.ToUpper(strings.TrimSpace(c.Requirements[j]))
		}
	}
}

func isManifest(p string) bool {
	base := path.Base(p)
	return base == "package.json" || base == "pyproject.toml" || strings.HasPrefix(base, "requirements") && strings.HasSuffix(base, ".txt")
}

// applyOrder makes the dependencies follow an order in which each file only
// imports files before it. A link that points forward is turned around: the
// two files are related, only the direction was wrong. It reports false, and
// changes nothing, unless the order names every file once.
func (bp *blueprint) applyOrder(order []string) bool {
	at := map[string]int{}
	for _, p := range order {
		if _, twice := at[p]; twice {
			return false
		}
		at[p] = len(at)
	}
	index := map[string]int{}
	for i, f := range bp.Files {
		index[f.Path] = i
		if _, ok := at[f.Path]; !ok {
			return false
		}
	}
	if len(at) != len(index) {
		return false
	}
	deps := make([]textList, len(bp.Files))
	add := func(file, dep string) {
		if i := index[file]; !contains(deps[i], dep) && !isManifest(file) {
			deps[i] = append(deps[i], dep)
		}
	}
	for _, f := range bp.Files {
		for _, d := range f.Deps {
			switch pos, planned := at[d]; {
			case planned && pos > at[f.Path]:
				add(d, f.Path)
			default:
				add(f.Path, d)
			}
		}
	}
	for i := range bp.Files {
		bp.Files[i].Deps = deps[i]
	}
	return true
}

// plannedPath resolves a module name ("config", "app.config") to the planned
// file it can only mean. Anything ambiguous or unknown is left as it is.
func (bp *blueprint) plannedPath(dep string) string {
	if dep == "" {
		return dep
	}
	want := strings.ReplaceAll(dep, ".", "/")
	var match []string
	for _, f := range bp.Files {
		if f.Path == dep {
			return dep
		}
		stem := strings.TrimSuffix(f.Path, path.Ext(f.Path))
		if stem == dep || stem == want || strings.HasSuffix(stem, "/"+want) || strings.HasSuffix(stem, "/"+dep) {
			match = append(match, f.Path)
		}
	}
	if len(match) == 1 {
		return match[0]
	}
	return dep
}

// commandPrograms lists the programs a shell command line starts, outside
// quotes, skipping variable assignments.
func commandPrograms(cmd string) []string {
	var parts []string
	var cur strings.Builder
	quote := rune(0)
	for _, r := range cmd {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			}
			cur.WriteRune('_')
			continue
		case r == '\'' || r == '"':
			quote = r
			cur.WriteRune('_')
			continue
		case r == '|' || r == ';' || r == '\n':
			parts = append(parts, cur.String())
			cur.Reset()
			continue
		}
		cur.WriteRune(r)
		if strings.HasSuffix(cur.String(), "&&") {
			parts = append(parts, strings.TrimSuffix(cur.String(), "&&"))
			cur.Reset()
		}
	}
	parts = append(parts, cur.String())
	var out []string
	for _, part := range parts {
		for _, w := range strings.Fields(part) {
			if regexp.MustCompile(`^[A-Za-z_]\w*=`).MatchString(w) || w == "!" {
				continue
			}
			out = append(out, w)
			break
		}
	}
	return out
}

var plainProgram = regexp.MustCompile(`^[a-zA-Z][\w.+-]*$`)

// shellWords are built into sh, so they are not looked up on the PATH.
var shellWords = map[string]bool{"cd": true, "echo": true, "test": true, "export": true, "set": true, "if": true, "then": true, "else": true, "fi": true, "for": true, "do": true, "done": true, "while": true, "case": true, "exit": true, "true": true, "false": true, "command": true, "printf": true, "read": true, "trap": true, "wait": true, "exec": true, "eval": true, "unset": true, "type": true, "ulimit": true, "umask": true}

// vendoredAsset is a library's built file.
var vendoredAsset = regexp.MustCompile(`(?i)(?:\.min\.(?:js|css)|[-.]bundle\.(?:js|css)|-preset\.js|(?:^|/)(?:vendor|third[_-]party)/.*|(?:^|/)(?:swagger-ui|redoc|jquery|bootstrap)[\w.-]*\.(?:js|css))$`)

var (
	asgiApp        = regexp.MustCompile(`(?i)\b(?:fastapi|starlette|litestar)\b`)
	fastapiCLI     = regexp.MustCompile(`(?:^|[\s/])fastapi\s+(?:run|dev)\b`)
	asgiServer     = regexp.MustCompile(`(?i)\b(?:uvicorn|hypercorn|granian|daphne)\b|fastapi\[[^\]]*(?:standard|all)`)
	scriptRun      = regexp.MustCompile(`python[\d.]*\s+([\w.-]+/[\w./-]+\.py)\b`)
	installCommand = regexp.MustCompile(`(?i)(?:^|[\s;&|/])(?:pip3?|uv\s+pip)\s+install\s+([^;&|\n]*)`)
	addCommand     = regexp.MustCompile(`(?i)(?:^|[\s;&|/])(?:(?:npm\s+(?:install|i|add)|pnpm\s+(?:add|install)|yarn\s+add|bun\s+(?:add|install)|uv\s+add|poetry\s+add|pipx\s+(?:install|run)|uvx|cargo\s+(?:add|install)|go\s+(?:get|install))\b)([^;&|\n]*)`)
	npxDownload    = regexp.MustCompile(`(?:^|[\s;&|/])npx\s`)
	ormPackage     = regexp.MustCompile(`(?i)\b(sqlalchemy|sqlmodel|tortoise|peewee|prisma|typeorm|drizzle|sequelize|gorm)\b`)
)

// installsByName returns a package a command installs by name. Small models
// make package names up, and anyone can publish a made-up name, so packages
// are only installed from the dependency file, whose content is checked.
func installsByName(cmd string) string {
	for _, m := range installCommand.FindAllStringSubmatch(cmd, -1) {
		words := strings.Fields(m[1])
		for i := 0; i < len(words); i++ {
			w := strings.Trim(words[i], `"'`)
			switch {
			case w == "-r" || w == "--requirement" || w == "-e" || w == "--editable" || w == "-c" || w == "--constraint":
				i++
				if i < len(words) && strings.Contains(words[i], "://") {
					return words[i]
				}
			case strings.Contains(w, "://"), strings.HasPrefix(w, "git+"), strings.HasPrefix(w, "--index"), strings.HasPrefix(w, "--extra-index"), w == "-i":
				return w
			case strings.HasPrefix(w, "-"), w == ".", w == "pip", w == "setuptools", w == "wheel", strings.Contains(w, "/dev/null"), w == "2>&1":
			default:
				return w
			}
		}
	}
	for _, m := range addCommand.FindAllStringSubmatch(cmd, -1) {
		for _, w := range strings.Fields(m[1]) {
			if !strings.HasPrefix(w, "-") && !strings.HasPrefix(w, "./") && w != "." {
				return strings.Trim(w, `"'`)
			}
		}
	}
	return ""
}

// packageName is the bare, normalised name in "Pydantic_Settings[x]>=2: why".
func packageName(spec string) string {
	m := regexp.MustCompile(`^\s*(@?[A-Za-z0-9][\w.-]*(?:/[\w.-]+)?)`).FindStringSubmatch(spec)
	if m == nil {
		return ""
	}
	return strings.ToLower(strings.NewReplacer("_", "-", ".", "-").Replace(m[1]))
}

// unplannedPackages lists the packages a dependency file names that the
// approved plan does not.
func (bp *blueprint) unplannedPackages(file, content string) []string {
	approved := map[string]bool{"pip": true, "setuptools": true, "wheel": true}
	for _, d := range bp.Dependencies {
		approved[packageName(d)] = true
	}
	var names []string
	switch base := path.Base(file); {
	case strings.HasPrefix(base, "requirements") && strings.HasSuffix(base, ".txt"):
		for _, line := range strings.Split(content, "\n") {
			line = strings.TrimSpace(line)
			switch {
			case line == "" || strings.HasPrefix(line, "#"):
			case strings.HasPrefix(line, "-") || strings.Contains(line, "://") || strings.Contains(line, " @ "):
				// Another index or a direct download bypasses the names.
				return []string{line}
			default:
				names = append(names, line)
			}
		}
	case base == "package.json":
		var pkg struct {
			Dependencies    map[string]string `json:"dependencies"`
			DevDependencies map[string]string `json:"devDependencies"`
			Optional        map[string]string `json:"optionalDependencies"`
			Peer            map[string]string `json:"peerDependencies"`
			Scripts         map[string]string `json:"scripts"`
		}
		if json.Unmarshal([]byte(content), &pkg) != nil {
			return []string{"unreadable JSON"}
		}
		for _, hook := range []string{"preinstall", "install", "postinstall", "prepublish", "preprepare", "prepare", "postprepare"} {
			if pkg.Scripts[hook] != "" {
				// npm runs these by itself during an install.
				return []string{"the " + hook + " script"}
			}
		}
		for _, set := range []map[string]string{pkg.Dependencies, pkg.DevDependencies, pkg.Optional, pkg.Peer} {
			for name, version := range set {
				if strings.Contains(version, ":") || strings.Contains(version, "/") {
					return []string{name + " from " + version}
				}
				names = append(names, name)
			}
		}
	}
	var out []string
	for _, n := range names {
		if !approved[packageName(n)] {
			out = append(out, packageName(n))
		}
	}
	sort.Strings(out)
	return out
}

var (
	// unsafeCommand is never part of a plan: it reaches outside the project
	// or installs system-wide.
	unsafeCommand = regexp.MustCompile(`(?i)\bsudo\b|\b(?:apt(?:-get)?|dnf|yum|pacman|brew)\s+(?:install|-S)|--break-system-packages|\b(?:curl|wget)\b[^|;&]*\|\s*(?:sudo\s+)?(?:ba|z)?sh\b|\brm\s+-\w*[rf]\w*\s+(?:/|~|\$HOME|\.\.|\*|\.(?:\s|$))|\b(?:kill|pkill|killall|fuser)\b|\bgit\s+(?:push|commit|reset|clean)\b|\b(?:DROP|TRUNCATE)\s+(?:TABLE|SCHEMA|DATABASE)\b`)
	pipInstall    = regexp.MustCompile(`(?:^|[\s;&|])((?:\S*/)?(?:pip3?|python3?))\s+(?:-m\s+pip\s+)?install\b`)
	venvCreate    = regexp.MustCompile(`-m\s+(?:venv|virtualenv)\s+(\S+)|\bvirtualenv\s+(\S+)|\buv\s+venv\b`)
	barePython    = regexp.MustCompile(`(?:^|&&|;|\|\|)\s*(?:\w+=\S+\s+)*(python3?|pip3?|uvicorn|gunicorn|flask|alembic|pytest|fastapi|hypercorn)\s`)
	shellSource   = regexp.MustCompile(`(?:^|&&|;)\s*source\s`)
	wantsVenv     = regexp.MustCompile(`(?i)\bv(?:irtual)?[ -]?env(?:ironment)?\b`)
	configFile    = regexp.MustCompile(`(?i)(?:^|/)(?:requirements[\w.-]*\.txt|pyproject\.toml|package\.json|go\.mod|cargo\.toml|pom\.xml|[\w.-]*\.(?:md|json|ya?ml|toml|ini|cfg|txt|env|example|lock)|\.[\w.-]+|dockerfile|makefile|__init__\.py)$`)
	manifestFor   = map[string][]string{".py": {"requirements.txt", "pyproject.toml"}, ".ts": {"package.json"}, ".tsx": {"package.json"}, ".js": {"package.json"}, ".jsx": {"package.json"}}
	generatedDirs = regexp.MustCompile(`(?:^|/)(?:\.?venv|env|node_modules|__pycache__|\.git|\.minig|dist)(?:/|$)`)
)

// validate lists what makes a plan unfit to build. Only facts count here: a
// missing file, an unproved requirement, a command that cannot work. Design
// quality is the reviewer's job.
func (bp *blueprint) validate(root string) []string {
	design, checks := bp.findProblems(root)
	return append(design, checks...)
}

// findProblems separates problems of the design from problems of the checks,
// so a wrong check is corrected without rewriting a sound design.
func (bp *blueprint) findProblems(root string) (design, checks []string) {
	var out []string
	add := func(format string, args ...any) { out = append(out, fmt.Sprintf(format, args...)) }
	exists := func(p string) bool {
		if root == "" {
			return false
		}
		_, err := os.Stat(filepath.Join(root, filepath.FromSlash(p)))
		return err == nil
	}

	planned := map[string]bool{}
	sources, sourceExts := 0, map[string]bool{}
	if len(bp.Files) == 0 {
		add("files is empty: list every file to create or change")
	}
	if len(bp.Files) > maxBlueprintFiles {
		add("%d files is more than one run can build (%d at most); keep the files the request needs", len(bp.Files), maxBlueprintFiles)
	}
	for _, f := range bp.Files {
		clean, ok := cleanRelPath(f.Path)
		switch {
		case !ok || clean != f.Path || generatedDirs.MatchString(f.Path):
			add("file path %q is not a source file inside the project", f.Path)
			continue
		case planned[f.Path]:
			add("%s is listed twice", f.Path)
		case path.Ext(f.Path) == "" && !strings.HasPrefix(path.Base(f.Path), ".") && !regexp.MustCompile(`^(?:Dockerfile|Makefile|Procfile|LICENSE)$`).MatchString(path.Base(f.Path)):
			add("%s looks like a directory; list files only", f.Path)
		}
		planned[f.Path] = true
		if vendoredAsset.MatchString(f.Path) {
			add("%s is a third-party asset, which cannot be written by hand; use what the framework or an approved dependency already serves", f.Path)
		}
		if len(f.Purpose) < 12 && path.Base(f.Path) != "__init__.py" {
			add("%s has no purpose: say what it defines and exports", f.Path)
		}
		if !configFile.MatchString(f.Path) {
			sources++
			sourceExts[path.Ext(f.Path)] = true
		}
	}
	for _, f := range bp.Files {
		for _, d := range f.Deps {
			if d != f.Path && !planned[d] && !exists(d) {
				add("%s depends on %s, which is neither planned nor an existing file (deps lists project files, not libraries); the planned files are: %s", f.Path, d, strings.Join(bp.paths(), ", "))
			}
		}
	}
	for p := range planned {
		name, isPy := strings.CutSuffix(p, ".py")
		if isPy && planned[name+"/__init__.py"] {
			add("%s and the package %s/ have the same import name, so one hides the other; rename the file or move it into the package (for example %s/main.py)", p, name, name)
		}
	}
	if cycle := bp.cycle(); cycle != "" {
		add("the files depend on each other in a circle: %s; remove one of these deps (move what both need into a file neither imports)", cycle)
	}

	text := bp.requestText()
	isProject := bp.Scope == scopeProject
	if isProject && sources > 2 {
		used := map[string]bool{}
		for _, f := range bp.Files {
			for _, d := range f.Deps {
				used[d] = true
			}
		}
		for _, f := range bp.Files {
			if len(f.Deps) == 0 && !used[f.Path] && !configFile.MatchString(f.Path) && planned[f.Path] {
				add("%s is connected to nothing: list in deps the planned files it imports (and have the file that uses it list it), or remove it", f.Path)
			}
		}
	}
	if isProject {
		if len(bp.Architecture) == 0 {
			add("architecture is empty: state the layers, how configuration is read, and how the parts connect")
		}
		if bp.Run.URL != "" && sources < 3 {
			add("a service must not be one file: split it into modules by responsibility (for example settings, database, models, schemas, routes, entry point), %d source file(s) planned", sources)
		}
		if bp.Run.URL != "" && sources >= 3 && sources < 5 && ormPackage.MatchString(strings.Join(bp.Dependencies, " ")) {
			add("%d source files are too few for a service with a database layer: give settings, database engine and session, models, request and response schemas, routes, and the entry point their own files", sources)
		}
		installs := false
		for _, c := range bp.Setup {
			installs = installs || pipInstall.MatchString(c.Command)
		}
		if len(bp.Dependencies) > 0 || installs {
			for ext, names := range manifestFor {
				if !sourceExts[ext] {
					continue
				}
				found := false
				for _, n := range names {
					found = found || planned[n] || exists(n)
				}
				if !found {
					add("packages are needed but no dependency file is planned (%s); add it to files, list the packages in dependencies, and install from it", strings.Join(names, " or "))
				}
				break
			}
		}
	}

	// Commands.
	venvDir, usesVenv := "", false
	for _, c := range bp.Setup {
		if m := venvCreate.FindStringSubmatch(c.Command); m != nil {
			usesVenv = true
			venvDir = strings.Trim(firstNonEmpty(m[1], m[2], ".venv"), `"'`)
			if strings.Contains(c.Command, venvDir+"/bin/python -m venv") || strings.Contains(c.Command, venvDir+"/bin/python3 -m venv") {
				add("setup creates %s with a program inside %s, which does not exist yet; use python3 -m venv %s", venvDir, venvDir, venvDir)
			}
		}
	}
	if isProject && wantsVenv.MatchString(text) && sourceExts[".py"] && !usesVenv && !exists("venv") && !exists(".venv") {
		add("the request asks for a virtual environment but setup never creates one (python3 -m venv .venv)")
	}
	if usesVenv {
		for i, c := range bp.Setup {
			if venvCreate.MatchString(c.Command) {
				break
			}
			if strings.Contains(c.Command, venvDir+"/bin/") {
				add("setup command %d uses %s before a later command creates it; create the environment first: %s", i+1, venvDir, c.Command)
			}
		}
	}
	if isProject && bp.Run.URL != "" {
		deps := strings.Join(bp.Dependencies, " ")
		if asgiApp.MatchString(deps) && !asgiServer.MatchString(deps) {
			// A small model that was only told to "add one" left it out
			// round after round. A run command that names uvicorn has its
			// own message.
			if fastapiCLI.MatchString(bp.Run.Command) {
				add("run.command uses the fastapi command, which needs \"fastapi[standard]\" in dependencies; list that instead of fastapi, or add \"uvicorn: the server that runs the app\" and start the app with uvicorn")
			} else if !asgiServer.MatchString(bp.Run.Command) {
				add("the dependencies hold a web framework but no server to run it; add \"uvicorn: the server that runs the app\" to dependencies, and start the app with it in run.command")
			}
		}
	}
	if m := scriptRun.FindStringSubmatch(bp.Run.Command); m != nil && planned[path.Dir(m[1])+"/__init__.py"] {
		add("run.command runs %s as a script, so imports of its package fail; start it as a module (-m) instead: %s", m[1], bp.Run.Command)
	}
	checkCommand := func(where, cmd string) {
		switch {
		case cmd == "":
			add("%s has an empty command", where)
		case unsafeCommand.MatchString(cmd):
			add("%s is not allowed (it reaches outside the project, stops processes, or destroys data): %s", where, cmd)
		case shellSource.MatchString(cmd):
			add("%s uses source, which sh does not have; call the programs inside the environment directly (.venv/bin/pip, .venv/bin/python): %s", where, cmd)
		case usesVenv && !venvCreate.MatchString(cmd) && barePython.MatchString(cmd):
			add("%s must use the virtual environment's programs (%s/bin/...): %s", where, venvDir, cmd)
		}
		for _, prog := range commandPrograms(cmd) {
			if strings.HasSuffix(prog, "/") {
				add("%s starts with %q, which is a directory, not a program: %s", where, prog, cmd)
			}
			if !plainProgram.MatchString(prog) || shellWords[prog] || (usesVenv && barePython.MatchString(prog+" ")) {
				continue
			}
			if _, err := exec.LookPath(prog); err != nil {
				add("%s uses %q, which is not installed here; use another way: %s", where, prog, cmd)
			}
		}
		if missing := bp.missingPrograms(cmd); isProject && len(missing) > 0 {
			add("%s runs %s, which no entry in dependencies installs; add it to dependencies and the dependency file: %s", where, strings.Join(missing, ", "), cmd)
		}
		if why := commandProblem(cmd); why != "" {
			add("%s is not allowed: %s: %s", where, why, cmd)
		}
		if name := installsByName(cmd); name != "" {
			add("%s installs %q by name; list packages in dependencies and the dependency file, and install only from that file (pip install -r requirements.txt, npm install): %s", where, name, cmd)
		}
		if npxDownload.MatchString(cmd) && !strings.Contains(cmd, "--no-install") {
			add("%s may download a program with npx; add it to the dependencies and use npx --no-install: %s", where, cmd)
		}
		if m := pipInstall.FindStringSubmatch(cmd); m != nil && !strings.Contains(m[1], "/bin/") && !shellSource.MatchString(cmd) && !(usesVenv && barePython.MatchString(cmd)) {
			add("%s installs packages system-wide; create a virtual environment and use its pip: %s", where, cmd)
		}
	}
	for i, c := range bp.Setup {
		checkCommand(fmt.Sprintf("setup command %d", i+1), c.Command)
		for _, n := range c.Needs {
			if !planned[n] && !exists(n) {
				add("setup command %d needs %s, which is neither planned nor an existing file", i+1, n)
			}
		}
	}
	if bp.Run.Command != "" {
		checkCommand("run.command", bp.Run.Command)
		if strings.Contains(bp.Run.Command, "--reload") {
			add("run.command must not use --reload: the run starts and stops the server itself")
		}
	}
	if bp.Run.URL != "" {
		if bp.Run.Command == "" {
			add("run.url is set but run.command is empty: say how the server starts")
		}
		if !isLoopbackURL(bp.Run.URL) {
			add("run.url must be a local http URL, got %q", bp.Run.URL)
		}
		if port := urlPort(bp.Run.URL); port != "" && strings.Contains(bp.Facts, "port "+port+" is IN USE") {
			add("run.url uses port %s, where another program already runs and must not be stopped; that address is not this project's. Run the new service on a free port: %s", port, bp.Run.URL)
		}
	}

	// Every requirement needs a check that observes it. From here on, every
	// problem found is one of the checks.
	design, out = out, nil
	if len(bp.Checks) == 0 {
		add("checks is empty: prove each requirement with a command, an http request, or a browser check")
	}
	if len(bp.Checks) > maxBlueprintChecks {
		add("%d checks is too many (%d at most); let one check cover several requirements", len(bp.Checks), maxBlueprintChecks)
	}
	ids, covered := map[string]bool{}, map[string]bool{}
	for _, r := range bp.Requirements {
		ids[r.ID] = true
	}
	targets := map[string]map[string]bool{}
	for i, c := range bp.Checks {
		where := fmt.Sprintf("check %d", i+1)
		for _, id := range c.Requirements {
			if !ids[id] {
				add("%s names requirement %s, which does not exist", where, id)
			}
			covered[id] = true
		}
		switch c.Type {
		case "command":
			checkCommand(where, c.Target)
			for _, prog := range commandPrograms(c.Target) {
				if prog == "curl" || prog == "wget" {
					add("%s uses %s, which succeeds even on an error page; make it an http check with the URL as its target", where, prog)
					break
				}
			}
		case "http", "browser":
			if !isLoopbackURL(c.Target) {
				add("%s must open a local http URL, got %q", where, c.Target)
				break
			}
			key := normalizeURL(c.Target)
			if targets[key] == nil {
				targets[key] = map[string]bool{}
			}
			targets[key][c.Type] = true
			if isProject && bp.Run.Command == "" {
				add("%s needs a running server, but run.command is empty", where)
			}
		default:
			add("%s has type %q; use command, http, or browser", where, c.Type)
		}
	}
	for i, c := range bp.Checks {
		if len(c.Requirements) > maxPerCheck {
			add("check %d claims %d requirements; one check can prove %d at most, so add checks that observe the others", i+1, len(c.Requirements), maxPerCheck)
		}
	}
	if isProject && sourceExts[".py"] {
		for _, r := range bp.Requirements {
			if r.Source != "constraint" || !wantsVenv.MatchString(r.Text) || !covered[r.ID] {
				continue
			}
			byCommand := false
			for _, c := range bp.Checks {
				byCommand = byCommand || (c.Type == "command" && contains(c.Requirements, r.ID))
			}
			if !byCommand {
				add("%s is about the environment, which a page cannot show; prove it with a command check that runs the environment's own python", r.ID)
			}
		}
	}
	for _, r := range bp.Requirements {
		if !covered[r.ID] {
			add("no check proves requirement %s (%s)", r.ID, clip(r.Text, 120))
		}
	}
	if isProject {
		for _, raw := range localURLs(text) {
			if bp.Run.URL != "" && isLoopbackURL(bp.Run.URL) && urlPort(bp.Run.URL) != urlPort(raw) {
				design = append(design, fmt.Sprintf("the request serves on port %s but run.url uses port %s", urlPort(raw), urlPort(bp.Run.URL)))
			}
			types := targets[normalizeURL(raw)]
			if len(types) == 0 {
				add("the request names %s but no http or browser check opens exactly that URL", raw)
			} else if needsBrowser.MatchString(text) && !types["browser"] && looksLikePage(text, raw) {
				add("the request is about what %s shows in a browser, so it needs a browser check", raw)
			}
		}
	}
	return design, out
}

func (bp *blueprint) paths() []string {
	var out []string
	for _, f := range bp.Files {
		out = append(out, f.Path)
	}
	return out
}

func (bp *blueprint) requestText() string {
	text := bp.Request
	for _, r := range bp.Requirements {
		text += "\n" + r.Text
	}
	return text
}

// pageURLs lists the URLs the request says are opened in a browser.
func (bp *blueprint) pageURLs() []string {
	text := bp.requestText()
	if !needsBrowser.MatchString(text) {
		return nil
	}
	var out []string
	for _, raw := range localURLs(text) {
		if looksLikePage(text, raw) {
			out = append(out, raw)
		}
	}
	return out
}

// pageFacts states what a page URL must serve. A name such as doc.json
// otherwise makes a model serve JSON where the request asks for a page.
func (bp *blueprint) pageFacts() string {
	var b strings.Builder
	for _, raw := range bp.pageURLs() {
		u, err := url.Parse(raw)
		if err != nil {
			continue
		}
		fmt.Fprintf(&b, "Fact: the request opens %s in a browser, so GET %s itself must answer with an HTML page (text/html), whatever its name suggests. Data that page loads, such as an API schema in JSON, needs a different path.\n", raw, u.Path)
	}
	return b.String()
}

// looksLikePage is false for a URL the request only fetches data from.
func looksLikePage(text, raw string) bool {
	i := strings.Index(text, raw)
	if i < 0 {
		return true
	}
	around := text[max(0, i-120):min(len(text), i+len(raw)+120)]
	return regexp.MustCompile(`(?i)\b(page|ui|browser|render|console|screen|swagger|redoc)`).MatchString(around)
}

// localURLs lists the loopback URLs a text names, once each.
func localURLs(text string) []string {
	var out []string
	seen := map[string]bool{}
	for _, raw := range httpURLPattern.FindAllString(text, -1) {
		raw = strings.TrimRight(raw, "`.,);]*_")
		if i := strings.IndexByte(raw, '`'); i >= 0 {
			raw = raw[:i]
		}
		if key := normalizeURL(raw); isLoopbackURL(raw) && !seen[key] {
			seen[key] = true
			out = append(out, raw)
		}
	}
	return out
}

func isLoopbackURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
		return false
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// normalizeURL treats localhost and 127.0.0.1, and a trailing slash, alike.
func normalizeURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return raw
	}
	out := urlPort(raw) + strings.TrimRight(u.EscapedPath(), "/")
	if u.RawQuery != "" {
		out += "?" + u.RawQuery
	}
	return out
}

func urlPort(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	if p := u.Port(); p != "" {
		return p
	}
	if u.Scheme == "https" {
		return "443"
	}
	return "80"
}

// cycle names one dependency cycle in order ("a -> b -> a"), or "".
func (bp *blueprint) cycle() string {
	_, stuck := bp.orderFiles()
	if len(stuck) == 0 {
		return ""
	}
	inCycle := map[string]planFile{}
	for _, f := range bp.Files {
		if contains(stuck, f.Path) {
			inCycle[f.Path] = f
		}
	}
	// Every stuck file waits on another stuck file, so following them
	// comes back to one already seen.
	at := map[string]int{}
	var walk []string
	for cur := stuck[0]; ; {
		if i, seen := at[cur]; seen {
			return strings.Join(append(walk[i:], cur), " -> ")
		}
		at[cur] = len(walk)
		walk = append(walk, cur)
		next := ""
		for _, d := range inCycle[cur].Deps {
			if _, ok := inCycle[d]; ok && d != cur {
				next = d
				break
			}
		}
		if next == "" {
			return strings.Join(stuck, ", ")
		}
		cur = next
	}
}

// orderFiles sorts files so each comes after the planned files it depends
// on, otherwise keeping the plan's order. stuck lists files in a cycle.
func (bp *blueprint) orderFiles() (order []int, stuck []string) {
	index := map[string]int{}
	for i, f := range bp.Files {
		index[f.Path] = i
	}
	done := make([]bool, len(bp.Files))
	for len(order) < len(bp.Files) {
		progressed := false
		for i, f := range bp.Files {
			if done[i] {
				continue
			}
			ready := true
			for _, d := range f.Deps {
				if j, ok := index[d]; ok && j != i && !done[j] {
					ready = false
				}
			}
			if ready {
				done[i], progressed = true, true
				order = append(order, i)
				break
			}
		}
		if !progressed {
			for i, f := range bp.Files {
				if !done[i] {
					stuck = append(stuck, f.Path)
				}
			}
			return order, stuck
		}
	}
	return order, nil
}

// unit is one build step: a file to write or a setup command to run.
type unit struct {
	file    int // index into Files, or -1
	command int // index into Setup, or -1
}

// units orders the build. A setup command runs as soon as the files it needs
// exist, so the environment is ready before the code that uses it is checked;
// setup commands keep their own order.
func (bp *blueprint) units() []unit {
	order, _ := bp.orderFiles()
	index := map[string]int{}
	for i, f := range bp.Files {
		index[f.Path] = i
	}
	var out []unit
	written := make([]bool, len(bp.Files))
	var write func(i int)
	write = func(i int) {
		if written[i] {
			return
		}
		written[i] = true
		for _, d := range bp.Files[i].Deps {
			if j, ok := index[d]; ok {
				write(j)
			}
		}
		out = append(out, unit{file: i, command: -1})
	}
	for ci, c := range bp.Setup {
		needs := append([]string{}, c.Needs...)
		for _, word := range strings.Fields(c.Command) {
			// "pip install -r requirements.txt" needs that file even when
			// the plan does not say so.
			needs = append(needs, strings.Trim(word, `"'`))
		}
		for _, n := range needs {
			if j, ok := index[path.Clean(n)]; ok {
				write(j)
			}
		}
		out = append(out, unit{file: -1, command: ci})
	}
	for _, i := range order {
		write(i)
	}
	return out
}

// design is the plan as the model wrote it, for review and revision.
func (bp *blueprint) design() string {
	raw, err := json.Marshal(struct {
		Architecture textList      `json:"architecture"`
		Dependencies textList      `json:"dependencies"`
		Files        []planFile    `json:"files"`
		Setup        []planCommand `json:"setup"`
		Run          planRun       `json:"run"`
		Checks       []planCheck   `json:"checks"`
	}{bp.Architecture, bp.Dependencies, bp.Files, bp.Setup, bp.Run, bp.Checks})
	if err != nil {
		return ""
	}
	return string(raw)
}

// tree renders the planned files as a directory tree.
func (bp *blueprint) tree() string {
	paths := make([]string, 0, len(bp.Files))
	for _, f := range bp.Files {
		paths = append(paths, f.Path)
	}
	sort.Strings(paths)
	var b strings.Builder
	seen := map[string]bool{}
	for _, p := range paths {
		parts := strings.Split(p, "/")
		for i := 1; i < len(parts); i++ {
			if dir := strings.Join(parts[:i], "/"); !seen[dir] {
				seen[dir] = true
				fmt.Fprintf(&b, "%s%s/\n", strings.Repeat("  ", i-1), parts[i-1])
			}
		}
		fmt.Fprintf(&b, "%s%s\n", strings.Repeat("  ", len(parts)-1), parts[len(parts)-1])
	}
	return b.String()
}

// digest is the short form later planner calls of a change see.
func (bp *blueprint) digest() string {
	var b strings.Builder
	b.WriteString("APPROVED PLAN (follow it; when a tool output proves part of it wrong, adapt only that part):\n")
	for _, a := range bp.Architecture {
		fmt.Fprintf(&b, "- %s\n", clip(a, 200))
	}
	for _, f := range bp.Files {
		fmt.Fprintf(&b, "file %s: %s\n", f.Path, clip(f.Purpose, 160))
	}
	for _, c := range bp.Setup {
		fmt.Fprintf(&b, "setup: %s\n", clip(c.Command, 160))
	}
	for _, c := range bp.Checks {
		fmt.Fprintf(&b, "check %s: %s %s\n", strings.Join(c.Requirements, ","), c.Type, clip(c.Target, 160))
	}
	return textutil.TruncateBytes(b.String(), 2400)
}

// markdown is .minig/PLAN.md: the whole plan, readable before any code exists.
func (bp *blueprint) markdown() string {
	var b strings.Builder
	state := "not approved; nothing is built from it"
	if bp.Pending {
		state = "waiting for your confirmation; reply \"yes\" to build it as it is"
	}
	if bp.Approved {
		state = fmt.Sprintf("approved after %d review round(s)", bp.Rounds)
	}
	fmt.Fprintf(&b, "# Plan\n\nGoal: %s\n\nStatus: %s\n\n## Requirements\n\n", bp.Goal, state)
	for _, r := range bp.Requirements {
		fmt.Fprintf(&b, "- %s (%s): %s\n", r.ID, r.Source, r.Text)
	}
	b.WriteString("\n## Research\n\n")
	if len(bp.Research) == 0 {
		b.WriteString("None needed.\n")
	}
	for _, n := range bp.Research {
		switch {
		case n.Error != "":
			fmt.Fprintf(&b, "- %s: no result (%s)\n", n.Query, n.Error)
		default:
			fmt.Fprintf(&b, "- %s (%s)\n", n.Query, firstNonEmpty(n.Source, "search results only"))
		}
	}
	if bp.Database != "" {
		fmt.Fprintf(&b, "\n## Database\n\n```text\n%s\n```\n", strings.TrimSpace(bp.Database))
	}
	b.WriteString("\n## Architecture\n\n")
	for _, a := range bp.Architecture {
		fmt.Fprintf(&b, "- %s\n", a)
	}
	fmt.Fprintf(&b, "\n## Files\n\n```text\n%s```\n\n## Dependencies\n\n", bp.tree())
	for _, d := range bp.Dependencies {
		fmt.Fprintf(&b, "- %s\n", d)
	}
	b.WriteString("\n## Steps\n\n")
	for i, u := range bp.units() {
		if u.file >= 0 {
			f := bp.Files[u.file]
			fmt.Fprintf(&b, "%d. [%s] write `%s`: %s\n", i+1, tick(f.Status == "done"), f.Path, f.Purpose)
			continue
		}
		c := bp.Setup[u.command]
		fmt.Fprintf(&b, "%d. [%s] run `%s`: %s\n", i+1, tick(c.Status == "done"), c.Command, c.Purpose)
	}
	if bp.Run.Command != "" {
		fmt.Fprintf(&b, "\n## Run\n\n`%s` %s\n", bp.Run.Command, bp.Run.URL)
	}
	b.WriteString("\n## Checks\n\n")
	for _, c := range bp.Checks {
		fmt.Fprintf(&b, "- [%s] %s: %s `%s`", tick(c.Status == "met"), strings.Join(c.Requirements, ", "), c.Type, c.Target)
		if c.Status != "" {
			fmt.Fprintf(&b, " (%s: %s)", c.Status, clip(textutil.CompactWhitespace(c.Evidence), 240))
		}
		b.WriteString("\n")
	}
	return b.String()
}

func tick(done bool) string {
	if done {
		return "x"
	}
	return " "
}

func (bp *blueprint) save(root string) error {
	dir := filepath.Join(root, ".minig")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(bp, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, blueprintName+".tmp")
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(dir, blueprintName)); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, planDocName), []byte(bp.markdown()), 0o644)
}

// loadBlueprint returns the approved project plan saved for a task.
// resumeFailed prepares a resumed build. Steps that failed or were set aside
// are tried again, or, when the person said to move on, left out. It returns
// the steps it changed.
func (bp *blueprint) resumeFailed(moveOn bool) []string {
	var changed []string
	mark := func(status, skipped *string, name string) {
		switch {
		case *status != "failed" && *status != statusSkipped:
			return
		case moveOn && *status == statusSkipped:
			return
		case moveOn:
			*status, *skipped = statusSkipped, "you said to move on"
		default:
			*status, *skipped = "", ""
		}
		changed = append(changed, name)
	}
	for i := range bp.Files {
		mark(&bp.Files[i].Status, &bp.Files[i].Skipped, bp.Files[i].Path)
	}
	for i := range bp.Setup {
		mark(&bp.Setup[i].Status, &bp.Setup[i].Skipped, "setup `"+clip(bp.Setup[i].Command, 80)+"`")
	}
	return changed
}

func loadBlueprint(root, taskID string) (*blueprint, bool) {
	raw, err := os.ReadFile(filepath.Join(root, ".minig", blueprintName))
	if err != nil {
		return nil, false
	}
	var bp blueprint
	if json.Unmarshal(raw, &bp) != nil || taskID == "" || bp.TaskID != taskID || !bp.Approved || bp.Scope != scopeProject {
		return nil, false
	}
	return &bp, true
}
