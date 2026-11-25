package agent

import "testing"

func TestCoverServicesPlacesAssociationsWithParent(t *testing.T) {
	r := &authorRun{spec: &apiSpec{Services: []apiService{
		{Tag: "Apps", Kind: "resource"},
		{Tag: "AppClients", Kind: "relation", Parent: "Apps"},
		{Tag: "JwtSalts", Kind: "resource"},
	}}}
	ms := []milestone{
		{Title: "Setup"},
		{Title: "Apps", Services: []string{"Apps"}},
		{Title: "Docs"},
	}
	out := r.coverServices(ms, []string{"AppClients", "JwtSalts"})
	if len(out) != 4 {
		t.Fatalf("milestones = %+v", out)
	}
	if got := out[1].Services; len(got) != 2 || got[1] != "AppClients" {
		t.Fatalf("association not placed with parent: %v", got)
	}
	if out[2].Services[0] != "JwtSalts" || out[3].Title != "Docs" || out[3].ID != "m4" {
		t.Fatalf("orphan placement = %+v", out)
	}
}

func TestParseStepsRejectsEscapingPaths(t *testing.T) {
	steps, _, ok := parseSteps(`{"steps":[{"type":"file","path":"../x.ts","purpose":"p"},{"type":"file","path":"./src/a.ts","purpose":"p","deps":["src/b.ts"]},{"type":"command","command":"npm i x"}]}`, "m1")
	if !ok || len(steps) != 2 || steps[0].Path != "src/a.ts" || steps[1].Command != "npm i x" || steps[0].ID != "m1.s1" {
		t.Fatalf("steps = %+v", steps)
	}
}
