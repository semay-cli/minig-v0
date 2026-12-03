package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// What a planned build may run. Commands come from a model, and the shell has
// endless ways to write a file or start an installer, so this does not try to
// list the bad ones for the risky cases: repairs and installs only run in the
// few forms below. It limits mistakes; it is not a sandbox. Planned code and
// checks still run with the user's rights.

var (
	// The only commands a repair may run, and the only ones that may stand
	// beside an install. Each is matched as a whole.
	makeVenv    = regexp.MustCompile(`^python3(?:\.\d+)? -m venv (?:--clear )?\.?venv$`)
	makeFolder  = regexp.MustCompile(`^mkdir -p(?: [\w][\w./-]*)+$`)
	pipFromFile = regexp.MustCompile(`^\.?venv/bin/(?:pip3?|python3? -m pip) install(?: (?:-q|--quiet|-U|--upgrade|--no-cache-dir|--disable-pip-version-check))*(?: -r requirements[\w.-]*\.txt)+$`)
	pipTools    = regexp.MustCompile(`^\.?venv/bin/(?:pip3?|python3? -m pip) install (?:(?:-q|-U|--upgrade|--no-cache-dir) )*(?:pip|setuptools|wheel)(?: (?:pip|setuptools|wheel))*$`)
	npmFromFile = regexp.MustCompile(`^(?:npm (?:install|ci)(?: --no-audit| --no-fund)*|pnpm install|yarn install)$`)

	// anyInstaller is any mention of a package installer that could add
	// packages, in any form.
	anyInstaller = regexp.MustCompile(`(?i)\b(?:pip3?|pipx|uvx?|poetry|conda|mamba|easy_install|ensurepip|npm|pnpm|yarn|bun|cargo|gem|composer)\b[^;&|]*\b(?:install|i|add|ci|sync|update|upgrade|run)\b|\bgo\s+(?:get|install)\b|\beasy_install\b`)
	// hiddenProgram starts other programs or fetches things from inside
	// an interpreter, an eval, or a nested shell.
	hiddenProgram = regexp.MustCompile("(?i)\\bsubprocess\\b|\\bos\\.(?:system|popen|exec\\w*|spawn\\w*)|\\brunpy\\b|\\b__import__\\b|\\bpip\\._internal|\\b(?:exec|eval)\\s*\\(|child_process|\\burllib\\b|\\brequests\\.(?:get|post)|(?:^|[\\s;&|])(?:eval|xargs|env|nohup|setsid|(?:ba|z|da)?sh)\\s|\\$\\(|`")
	// fileWriter changes files; files are written as planned files, where
	// their content is checked.
	fileWriter = regexp.MustCompile(`(?i)(?:^|[\s;&|])(?:tee|cp|mv|ln|dd|install|truncate|patch|rsync|curl|wget|git)\s|\b(?:sed|perl)\s+(?:-\w+\s+)*-\w*i|\bopen\s*\([^)]*,\s*(?:mode\s*=\s*)?["'][^"']*[wax+]|\.write(?:_text|_bytes|FileSync|File)?\s*\(|<<`)
	nullRedir  = regexp.MustCompile(`\d?>&\d|&?\d?>{1,2}\s*/dev/null`)
	// changesDatabase runs a database client or a migration. The database
	// the project uses is used as it is: a build never creates, alters or
	// grants anything in it.
	changesDatabase = regexp.MustCompile(`(?i)(?:^|[\s;&|/])(?:psql|pg_restore|createdb|dropdb|createuser|dropuser|mysql|mysqladmin|mariadb|sqlite3|mongosh?|redis-cli|sqlcmd)(?:\s|$)|\balembic\s+(?:upgrade|downgrade|stamp)\b|\b(?:flask|manage\.py|django-admin)\s+(?:db\s+)?(?:upgrade|migrate|flush)\b|\b(?:CREATE|DROP|ALTER|TRUNCATE)\s+(?:DATABASE|SCHEMA|TABLE|USER|ROLE|INDEX|EXTENSION)\b|\bGRANT\s+\w+|\bREVOKE\s+\w+`)
)

// withoutQuotes blanks quoted text, so a ">" in a string is not a redirect.
func withoutQuotes(cmd string) string {
	return regexp.MustCompile(`'[^']*'|"(?:\\.|[^"\\])*"`).ReplaceAllString(cmd, "''")
}

// knownStep is a command from the short list above.
func knownStep(part string) bool {
	for _, re := range []*regexp.Regexp{makeVenv, makeFolder, pipFromFile, pipTools, npmFromFile} {
		if re.MatchString(part) {
			return !strings.Contains(part, "..")
		}
	}
	return false
}

// onlyKnownSteps is true when a command is one or more known steps joined
// by && and nothing else.
func onlyKnownSteps(cmd string) bool {
	parts := strings.Split(strings.TrimSpace(cmd), "&&")
	for _, part := range parts {
		if !knownStep(strings.Join(strings.Fields(part), " ")) {
			return false
		}
	}
	// Fields joins lines, which the shell would run as separate commands.
	return !strings.ContainsAny(cmd, "\n\r")
}

// commandProblem is why a planned command may not run, or "".
func commandProblem(cmd string) string {
	if embeddedCredential.MatchString(cmd) {
		return "it contains made-up credentials"
	}
	if onlyKnownSteps(cmd) {
		return ""
	}
	if changesDatabase.MatchString(cmd) {
		return "it runs a database client or a migration; the build uses the database as it is and never changes it"
	}
	if anyInstaller.MatchString(cmd) {
		return "packages are only installed from the dependency file, by a command that does nothing else (python3 -m venv .venv && .venv/bin/pip install -r requirements.txt, or npm install)"
	}
	if hiddenProgram.MatchString(cmd) {
		return "it starts another program or downloads something indirectly"
	}
	if fileWriter.MatchString(cmd) || strings.Contains(nullRedir.ReplaceAllString(withoutQuotes(cmd), ""), ">") {
		return "it writes, copies, or downloads files; plan each file in files so its content is checked"
	}
	return ""
}

// unplannedOnDisk compares the dependency files as they are now with the
// approved plan. It runs right before every command, so it does not matter
// how a file was changed.
func (bp *blueprint) unplannedOnDisk(root string) []string {
	entries, err := os.ReadDir(root)
	if err != nil {
		return []string{"the project folder cannot be read"}
	}
	var out []string
	for _, e := range entries {
		name := e.Name()
		switch {
		case name == "package.json", strings.HasPrefix(name, "requirements") && strings.HasSuffix(name, ".txt"):
		case name == ".npmrc" || name == "pip.conf" || name == ".yarnrc" || name == ".yarnrc.yml":
			// These can point installs at another index.
			out = append(out, name)
			continue
		default:
			continue
		}
		if info, err := e.Info(); err != nil || !info.Mode().IsRegular() {
			out = append(out, name+" (not a regular file)")
			continue
		}
		raw, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			out = append(out, name+" (cannot be read)")
			continue
		}
		for _, p := range bp.unplannedPackages(name, string(raw)) {
			out = append(out, fmt.Sprintf("%s in %s", p, name))
		}
	}
	return out
}

// refuseCommand is the last gate before a planned command runs. It also
// covers plans that were approved by an older version.
func (b *planBuild) refuseCommand(cmd string) string {
	if why := commandProblem(cmd); why != "" {
		return why
	}
	if anyInstaller.MatchString(cmd) {
		if extra := b.bp.unplannedOnDisk(b.root); len(extra) > 0 {
			return "the dependency files hold what the approved plan does not: " + strings.Join(extra, ", ")
		}
	}
	return ""
}
