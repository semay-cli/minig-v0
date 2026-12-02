package agent

import (
	"os/exec"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// A Python project gets its own environment in the project folder. Creating
// it, installing the dependency file into it, and calling its programs is
// the same for every project, so Go does it instead of sending the plan back
// to the model: a small model forgot it round after round.

// venvProgramAt finds a Python program called by name where a command
// starts, after any VAR=value settings.
var venvProgramAt = regexp.MustCompile(`(^\s*|&&\s*|;\s*|\|\|\s*)((?:\w+=\S+\s+)*)(python3?|pip3?|uvicorn|gunicorn|flask|alembic|pytest|fastapi|hypercorn)(\s|$)`)

var changesFolder = regexp.MustCompile(`(?:^|[\s;&|])cd\s`)

// pythonEnv adds what a Python project's environment needs and says what it
// added. It changes nothing for another kind of project, or for a plan whose
// environment has a name the build does not run (only .venv and venv).
func (bp *blueprint) pythonEnv(root string) (added []string) {
	if bp.Scope != scopeProject || !slices.ContainsFunc(bp.Files, func(f planFile) bool { return path.Ext(f.Path) == ".py" }) {
		return nil
	}
	planned := func(p string) bool {
		return slices.ContainsFunc(bp.Files, func(f planFile) bool { return f.Path == p })
	}

	// The environment: the one setup creates, else one already on disk,
	// else a new .venv as the first command.
	dir, made := bp.envDir(root)
	if dir == "" {
		dir, made = ".venv", 0
		bp.Setup = append([]planCommand{{Command: "python3 -m venv .venv", Purpose: "create the project's own Python environment"}}, bp.Setup...)
		added = append(added, "python3 -m venv .venv")
	}
	if dir != ".venv" && dir != "venv" {
		return added
	}

	// A package the user named belongs in the plan, even when the model
	// left it out. Only the user's words count, so no name is made up here.
	for _, name := range requestedPackages(bp.Request) {
		if !slices.ContainsFunc(bp.Dependencies, func(d string) bool { return packageName(d) == name }) {
			bp.Dependencies = append(bp.Dependencies, name+": named in the request")
			added = append(added, name+" to dependencies (named in the request)")
		}
	}

	// The dependency file. Packages without one get requirements.txt.
	manifest := ""
	for _, f := range bp.Files {
		if b := path.Base(f.Path); f.Path == b && strings.HasPrefix(b, "requirements") && strings.HasSuffix(b, ".txt") {
			manifest = f.Path
			break
		}
	}
	if manifest == "" && root != "" && fileExists(root, "requirements.txt") {
		manifest = "requirements.txt"
	}
	if manifest == "" && len(bp.Dependencies) > 0 && !planned("pyproject.toml") && (root == "" || !fileExists(root, "pyproject.toml")) {
		manifest = "requirements.txt"
		bp.Files = append(bp.Files, planFile{Path: manifest, Purpose: "lists the Python packages from dependencies, one per line"})
		added = append(added, "requirements.txt for the dependencies")
	}

	// Programs called by name are the environment's. An install of planned
	// packages by name becomes the install from the dependency file below,
	// which lists them.
	kept := bp.Setup[:0]
	for i, c := range bp.Setup {
		var parts []string
		for _, part := range strings.Split(c.Command, "&&") {
			switch {
			case venvCreate.MatchString(part):
				parts = append(parts, part)
			case manifest != "" && bp.plannedByName(part):
				added = append(added, "the install from "+manifest+" instead of "+strings.TrimSpace(part))
			default:
				parts = append(parts, inVenv(dir, part))
			}
		}
		if len(parts) == 0 {
			if i < made {
				made--
			}
			continue
		}
		c.Command = strings.TrimSpace(strings.Join(parts, "&&"))
		kept = append(kept, c)
	}
	bp.Setup = kept
	bp.Run.Command = inVenv(dir, bp.Run.Command)
	bp.checksInEnv(root, bp.Checks)

	// The install, right after the environment exists.
	if manifest != "" && !slices.ContainsFunc(bp.Setup, func(c planCommand) bool {
		return pipInstall.MatchString(c.Command) && slices.Contains(strings.Fields(c.Command), manifest)
	}) {
		install := planCommand{Command: dir + "/bin/pip install -r " + manifest, Purpose: "install the packages into the project's environment", Needs: textList{manifest}}
		bp.Setup = slices.Insert(bp.Setup, made+1, install)
		added = append(added, install.Command)
	}
	return added
}

// plannedByName is true for a pip install that names only packages the
// plan's dependencies list, and nothing else to install.
func (bp *blueprint) plannedByName(part string) bool {
	part = strings.TrimSpace(part)
	at := strings.Index(part, " install ")
	if !pipInstall.MatchString(part) || at < 0 {
		return false
	}
	approved := map[string]bool{}
	for _, d := range bp.Dependencies {
		approved[packageName(d)] = true
	}
	names := 0
	for _, w := range strings.Fields(part[at+len(" install "):]) {
		w = strings.Trim(w, `"'`)
		switch {
		case w == "-q" || w == "--quiet" || w == "-U" || w == "--upgrade" || w == "--no-cache-dir":
		case approved[packageName(w)] && packageName(w) != "" && !strings.ContainsAny(w, ":/@"):
			names++
		default:
			return false
		}
	}
	return names > 0
}

// envDir is the environment the plan's commands use: the one setup creates
// (made is that command's index), else one already on disk (made is -1).
func (bp *blueprint) envDir(root string) (dir string, made int) {
	for i, c := range bp.Setup {
		if m := venvCreate.FindStringSubmatch(c.Command); m != nil {
			return path.Clean(strings.Trim(firstNonEmpty(m[1], m[2], ".venv"), `"'`)), i
		}
	}
	for _, d := range []string{".venv", "venv"} {
		if root != "" && fileExists(root, d+"/bin/python") {
			return d, -1
		}
	}
	return "", -1
}

// checksInEnv points command checks at the environment's programs, for
// checks planned after the environment was added.
func (bp *blueprint) checksInEnv(root string, checks []planCheck) {
	if dir, _ := bp.envDir(root); dir == ".venv" || dir == "venv" {
		for i := range checks {
			if checks[i].Type == "command" {
				checks[i].Target = inVenv(dir, checks[i].Target)
			}
		}
	}
}

// inVenv calls the environment's own programs in cmd. A command that
// changes folder is left as it is: the relative path would be wrong there.
func inVenv(dir, cmd string) string {
	if changesFolder.MatchString(cmd) {
		return cmd
	}
	return venvProgramAt.ReplaceAllString(cmd, "${1}${2}"+dir+"/bin/${3}${4}")
}

// reinstalls are the setup commands that install from a dependency file a
// repair changed. Without them, a package the repair added is never there.
func (bp *blueprint) reinstalls(changed []string, already []string) []string {
	var out []string
	for _, c := range bp.Setup {
		if !onlyKnownSteps(c.Command) || contains(already, c.Command) || contains(out, c.Command) {
			continue
		}
		words := strings.Fields(c.Command)
		for _, p := range changed {
			if slices.Contains(words, p) || p == "package.json" && npmFromFile.MatchString(strings.TrimSpace(c.Command)) {
				out = append(out, c.Command)
				break
			}
		}
	}
	return out
}

// namedLibrary is "the rich library", "rich package", or "using rich module".
var namedLibrary = regexp.MustCompile(`(?i)\b([a-z][\w.-]*[a-z0-9])\s+(?:python\s+)?(?:library|package|module|framework)\b`)

// notAPackage are words that come before "library" without naming one.
var notAPackage = map[string]bool{"standard": true, "python": true, "web": true, "the": true, "a": true, "this": true, "that": true, "same": true, "own": true, "any": true, "some": true, "external": true, "third-party": true, "orm": true, "http": true, "cli": true, "ui": true, "test": true, "testing": true, "database": true, "client": true, "server": true, "new": true, "main": true, "one": true, "single": true, "small": true, "core": true, "built-in": true, "builtin": true, "official": true, "popular": true, "other": true, "extra": true, "additional": true, "no": true, "only": true, "its": true, "their": true, "your": true, "my": true}

// requestedPackages lists the third-party packages a request names, in
// order. Standard library modules are not packages to install.
func requestedPackages(request string) []string {
	var out []string
	for _, m := range namedLibrary.FindAllStringSubmatch(request, -1) {
		name := packageName(m[1])
		if name == "" || notAPackage[name] || stdlibModule(name) || contains(out, name) {
			continue
		}
		out = append(out, name)
	}
	return out
}

var (
	stdlibOnce  sync.Once
	stdlibNames map[string]bool
)

// stdlibModule asks this machine's python3 for its standard library names.
// Without python3, a short list stands in.
func stdlibModule(name string) bool {
	stdlibOnce.Do(func() {
		stdlibNames = map[string]bool{}
		out, err := exec.Command("python3", "-c", "import sys; print(' '.join(sys.stdlib_module_names))").Output()
		if err != nil || len(out) == 0 {
			out = []byte("os sys json re datetime time math random sqlite3 csv argparse logging pathlib typing collections itertools functools subprocess threading asyncio unittest http urllib socket email tkinter curses")
		}
		for _, n := range strings.Fields(string(out)) {
			stdlibNames[strings.ToLower(n)] = true
		}
	})
	return stdlibNames[strings.ReplaceAll(name, "-", "_")]
}
