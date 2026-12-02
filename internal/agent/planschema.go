package agent

import (
	"encoding/json"
	"regexp"
	"strings"

	"github.com/semay-cli/minig-v0/internal/textutil"
)

// Planning replies are constrained by a JSON schema, which llama.cpp turns
// into a grammar: a small model then cannot put files under the wrong key,
// invent a check type, or name a requirement that does not exist. A server
// without schema support ignores it, and the parsers accept looser replies.

type schemaMap = map[string]any

func schemaText(maxLen int) schemaMap {
	return schemaMap{"type": "string", "maxLength": maxLen}
}

func schemaEnum(values ...string) schemaMap {
	return schemaMap{"type": "string", "enum": values}
}

func schemaList(item schemaMap, least, most int) schemaMap {
	return schemaMap{"type": "array", "items": item, "minItems": least, "maxItems": most}
}

// schemaObject requires every property; keys are "name" in the given order.
func schemaObject(names []string, props schemaMap) schemaMap {
	return schemaMap{"type": "object", "additionalProperties": false, "required": names, "properties": props}
}

func schemaFormat(name string, schema schemaMap) json.RawMessage {
	raw, err := json.Marshal(schemaMap{"type": "json_schema", "json_schema": schemaMap{"name": name, "strict": true, "schema": schema}})
	if err != nil {
		return jsonObjectFormat
	}
	return raw
}

func analysisFormat() json.RawMessage {
	return schemaFormat("analysis", schemaObject(
		[]string{"goal", "type", "scope", "done_when", "requirements", "constraints", "missing", "research", "needs_database"},
		schemaMap{
			"goal":      schemaText(400),
			"type":      schemaEnum("question", "research", "coding", "analysis", "writing", "troubleshooting", "data", "build", "other"),
			"scope":     schemaEnum(scopeAnswer, scopeChange, scopeProject),
			"done_when": schemaText(400),
			"requirements": schemaList(schemaObject([]string{"text", "source"}, schemaMap{
				"text": schemaText(300), "source": schemaEnum("goal", "done_when", "constraint"),
			}), 1, 12),
			"constraints":    schemaList(schemaText(240), 0, 8),
			"missing":        schemaList(schemaText(240), 0, 5),
			"research":       schemaList(schemaText(120), 0, maxResearchQueries),
			"needs_database": schemaMap{"type": "boolean"},
		}))
}

func blueprintFormat(reqs []requirement) json.RawMessage {
	var ids []string
	for _, r := range reqs {
		ids = append(ids, r.ID)
	}
	return schemaFormat("plan", schemaObject(
		[]string{"architecture", "dependencies", "files", "setup", "run", "checks"},
		schemaMap{
			"architecture": schemaList(schemaText(300), 1, 10),
			"dependencies": schemaList(schemaText(160), 0, 20),
			"files": schemaList(schemaObject([]string{"path", "purpose", "deps"}, schemaMap{
				"path": schemaText(120), "purpose": schemaText(400), "deps": schemaList(schemaText(120), 0, 10),
			}), 1, maxBlueprintFiles),
			"setup": schemaList(schemaObject([]string{"command", "purpose", "needs"}, schemaMap{
				"command": schemaText(300), "purpose": schemaText(160), "needs": schemaList(schemaText(120), 0, 5),
			}), 0, 8),
			"run": schemaObject([]string{"command", "url"}, schemaMap{"command": schemaText(300), "url": schemaText(200)}),
			"checks": schemaList(schemaObject([]string{"requirements", "type", "target", "expect"}, schemaMap{
				"requirements": schemaList(schemaEnum(ids...), 1, maxPerCheck),
				"type":         schemaEnum("command", "http", "browser"),
				"target":       schemaText(400),
				"expect":       schemaList(schemaText(120), 0, 4),
			}), 1, maxBlueprintChecks),
		}))
}

// tablesFormat only lets the model pick tables that exist.
func tablesFormat(names []string, least int) json.RawMessage {
	return schemaFormat("tables", schemaObject([]string{"tables"}, schemaMap{
		"tables": schemaList(schemaEnum(names...), least, maxPlannedTables),
	}))
}

func researchFormat() json.RawMessage {
	return schemaFormat("research", schemaObject([]string{"research"}, schemaMap{
		"research": schemaList(schemaText(120), 2, maxResearchQueries),
	}))
}

// checksFormat asks for one check under each requirement's id, so none can
// be left out. What the request already settles is fixed: a page it names is
// opened in a browser at that URL, and an environment is proved by a command.
func checksFormat(bp *blueprint) json.RawMessage {
	var ids []string
	props := schemaMap{}
	pages := bp.pageURLs()
	for _, r := range bp.Requirements {
		kind, target := schemaEnum("command", "http", "browser"), schemaText(400)
		named := localURLs(r.Text)
		switch {
		case len(named) > 0 && contains(pages, named[0]):
			kind, target = schemaEnum("browser"), schemaEnum(named[0])
		case r.Source == "constraint" && wantsVenv.MatchString(r.Text):
			kind = schemaEnum("command")
		}
		ids = append(ids, r.ID)
		props[r.ID] = schemaObject([]string{"type", "target", "expect"}, schemaMap{
			"type": kind, "target": target, "expect": schemaList(schemaText(120), 0, 3),
		})
	}
	return schemaFormat("checks", schemaObject(ids, props))
}

// parseChecks reads one check per requirement and joins those that are the
// same check.
func parseChecks(raw string, reqs []requirement) []planCheck {
	obj, ok := extractJSONObject(raw)
	var byID map[string]planCheck
	if !ok || json.Unmarshal([]byte(obj), &byID) != nil {
		return nil
	}
	var out []planCheck
	at := map[string]int{}
	for _, r := range reqs {
		c, found := byID[r.ID]
		if !found {
			continue
		}
		c.Type, c.Target = strings.ToLower(strings.TrimSpace(c.Type)), strings.TrimSpace(c.Target)
		c.Expect = compactList(c.Expect)
		c.Status, c.Evidence = "", ""
		// Checks of one target are joined, unless they look for different
		// text: running a program once per expectation keeps each
		// requirement's proof its own.
		key := c.Type + " " + c.Target
		if c.Type != "command" {
			key = c.Type + " " + normalizeURL(c.Target)
		} else if len(c.Expect) > 0 {
			key += "\x00" + strings.Join(c.Expect, "\x00")
		}
		if i, same := at[key]; same {
			out[i].Requirements = append(out[i].Requirements, r.ID)
			out[i].Expect = mergeFiles(out[i].Expect, c.Expect)
			continue
		}
		c.Requirements = textList{r.ID}
		at[key] = len(out)
		out = append(out, c)
	}
	return out
}

// orderFormat asks for every planned file once. JSON schema cannot forbid
// repeats in a way the grammar enforces, so applyOrder checks that.
func orderFormat(paths []string) json.RawMessage {
	return schemaFormat("order", schemaObject([]string{"order"}, schemaMap{
		"order": schemaList(schemaEnum(paths...), len(paths), len(paths)),
	}))
}

func reviewFormat() json.RawMessage {
	return schemaFormat("review", schemaObject([]string{"approved", "issues"}, schemaMap{
		"approved": schemaMap{"type": "boolean"}, "issues": schemaList(schemaText(300), 0, 5),
	}))
}

func repairFormat() json.RawMessage {
	return schemaFormat("repair", schemaObject([]string{"cause", "files", "replace", "commands", "run"}, schemaMap{
		"cause": schemaText(400),
		"files": schemaList(schemaObject([]string{"path", "instruction"}, schemaMap{
			"path": schemaText(120), "instruction": schemaText(500),
		}), 0, maxRepairFiles),
		"replace":  schemaText(300),
		"commands": schemaList(schemaText(300), 0, 2),
		"run":      schemaText(300),
	}))
}

// --- the user's own requirements ---

// statedPart marks a part of a request the user labelled, in plain text or
// Markdown ("Done When:", "- **Constraints:**").
var statedPart = regexp.MustCompile(`(?im)(?:^|[\n.;])[ \t]*(?:[-*#>]+[ \t]*)*[*_]{0,2}(prompt|task|goal|request|done[ _-]?when|acceptance criteria|success criteria|constraints?|requirements)[*_]{0,2}[ \t]*:[*_]{0,2}[ \t]*`)

// statedRequirements takes the goal, done-when and constraints from a request
// that labels them, word for word. A model's paraphrase can change what is
// asked for; the user's own words cannot. It returns nil unless the request
// states a done-when or constraints.
func statedRequirements(request string) []requirement {
	marks := statedPart.FindAllStringSubmatchIndex(request, -1)
	if len(marks) == 0 {
		return nil
	}
	var out []requirement
	add := func(source, text string) {
		text = strings.Trim(textutil.CompactWhitespace(text), " \"“”*-.;,")
		if len(text) > 2 {
			out = append(out, requirement{Text: clip(text, 300), Source: source})
		}
	}
	goal, explicit := request[:marks[0][0]], false
	for i, m := range marks {
		end := len(request)
		if i+1 < len(marks) {
			end = marks[i+1][0]
		}
		body := request[m[1]:end]
		label := strings.ToLower(request[m[2]:m[3]])
		switch {
		case strings.HasPrefix(label, "done") || strings.Contains(label, "criteria"):
			explicit = true
			for _, part := range splitStated(body) {
				add("done_when", part)
			}
		case strings.HasPrefix(label, "constraint") || label == "requirements":
			explicit = true
			for _, part := range splitStated(body) {
				add("constraint", part)
			}
		default:
			goal += " " + body
		}
	}
	if !explicit || len(out) == 0 {
		return nil
	}
	if goal = strings.Trim(textutil.CompactWhitespace(goal), " \"“”*-"); len(goal) > 2 {
		out = append([]requirement{{Text: clip(goal, 300), Source: "goal"}}, out...)
	}
	return out
}

// splitStated separates list items. A comma list is split only when every
// part is a phrase of its own ("use X, serve on port Y"), not a list of
// names ("use A, B, and C").
func splitStated(body string) []string {
	var out []string
	for _, line := range strings.FieldsFunc(body, func(r rune) bool { return r == '\n' || r == ';' }) {
		line = strings.TrimLeft(strings.TrimSpace(line), "-*0123456789.) ")
		parts := strings.Split(line, ", ")
		phrases := len(parts) > 1
		for _, p := range parts {
			words := strings.Fields(strings.TrimPrefix(strings.TrimSpace(p), "and "))
			phrases = phrases && len(words) >= 3
		}
		if !phrases {
			parts = []string{line}
		}
		out = append(out, parts...)
	}
	return out
}
