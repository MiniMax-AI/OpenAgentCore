package store

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// Using a template writes its skills, its environment with a build, and its agent in one
// transaction: when the last step is refused, the earlier ones are not there either.
func TestTemplateUseLeavesNothingWhenAStepFails(t *testing.T) {
	ctx := context.Background()
	db, _ := openScratchMySQL(t)
	agents, skills, envs := NewAgentRegistry(db, nil), NewSkillRegistry(db, nil), NewEnvironmentStore(db, nil)
	outbox := NewOutboxStore(db)
	agents.SetOutbox(outbox)
	skills.SetOutbox(outbox)
	envs.SetOutbox(outbox)
	templates := NewTemplateStore(db, agents, skills, envs, nil)
	const grp = "grp_tpl"

	// The space already has one of the two skills, with other content.
	if _, _, err := skills.CreateCustomSkill(ctx, grp, "", []SkillUploadFile{{RelPath: "greet/SKILL.md", Content: []byte("---\nname: greet\n---\nSay hello.\n")}}); err != nil {
		t.Fatal(err)
	}
	rows := func() map[string]int {
		t.Helper()
		counts := map[string]int{}
		for _, table := range []string{"skill_heads", "skills", "skill_files", "environments", "environment_builds", "agent_heads", "agents", "outbox"} {
			var n int
			if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&n); err != nil {
				t.Fatal(err)
			}
			counts[table] = n
		}
		return counts
	}
	before := rows()

	use := TemplateUse{
		Skills: []TemplateSkillUpload{
			{Name: "greet", Files: []SkillUploadFile{{RelPath: "greet/SKILL.md", Content: []byte("---\nname: greet\n---\nSay good morning.\n")}}},
			{Name: "report", Files: []SkillUploadFile{{RelPath: "report/SKILL.md", Content: []byte("---\nname: report\n---\nWrite it.\n")}, {RelPath: "report/scripts/run.sh", Content: []byte("echo ok\n")}}},
		},
		Environment:     &TemplateEnvironment{Name: "reports", Config: contracts.RawJSON(`{"type":"cloud","packages":{"pip":["requests"]}}`)},
		EnvironmentKind: "cloud",
		AgentName:       "reports",
	}
	// The agent is refused after the skills, the environment and its build are written.
	var seen []TemplateSkillUsed
	use.BuildAgent = func(_ string, _ int64, made []TemplateSkillUsed) (contracts.RawJSON, error) {
		seen = made
		return nil, errors.New("no agent today")
	}
	if _, err := templates.Use(ctx, grp, use); err == nil || err.Error() != "no agent today" {
		t.Fatalf("a refused agent: %v", err)
	}
	if len(seen) != 2 || seen[0].Action != "new_version" || seen[0].Version != "2" || seen[1].Action != "created" {
		t.Fatalf("the skills as the agent step saw them: %+v", seen)
	}
	if after := rows(); !equalCounts(before, after) {
		t.Fatalf("a refused use left rows behind:\nbefore %v\nafter  %v", before, after)
	}

	// The same use with an agent makes all of it, and names what it did with each skill.
	use.BuildAgent = func(id string, _ int64, made []TemplateSkillUsed) (contracts.RawJSON, error) {
		return contracts.RawJSON(`{"id":"` + id + `","version":1,"name":"reports","model":{"id":"m1"}}`), nil
	}
	used, err := templates.Use(ctx, grp, use)
	if err != nil {
		t.Fatal(err)
	}
	if used.Agent == nil || used.EnvironmentID == "" || used.BuildID == "" || len(used.Skills) != 2 {
		t.Fatalf("a use: %+v", used)
	}
	env, err := envs.Get(ctx, grp, used.EnvironmentID)
	if err != nil || env.LatestBuildID != used.BuildID || string(env.NetworkingJSON) != `{"type":"unrestricted"}` {
		t.Fatalf("the environment: %+v %v", env, err)
	}
	after := rows()
	for table, n := range map[string]int{"skill_heads": 1, "skills": 2, "skill_files": 3, "environments": 1, "environment_builds": 1, "agent_heads": 1, "agents": 1} {
		if after[table]-before[table] != n {
			t.Errorf("%s grew by %d, want %d", table, after[table]-before[table], n)
		}
	}

	// A second use under the same names is refused before anything is written, and the
	// skills, now the same as the template's, would have been reused.
	if _, err := templates.Use(ctx, grp, use); err == nil || !strings.Contains(err.Error(), `An agent named "reports" is already in this space (`+used.Agent.AgentID+`)`) {
		t.Fatalf("a name that is taken: %v", err)
	}
	use.AgentName = "reports-2"
	if _, err := templates.Use(ctx, grp, use); err == nil || !strings.Contains(err.Error(), `An environment named "reports" is already in this space (`+used.EnvironmentID+`)`) {
		t.Fatalf("an environment name that is taken: %v", err)
	}
	if again := rows(); !equalCounts(after, again) {
		t.Fatalf("a refused name left rows behind:\nbefore %v\nafter  %v", after, again)
	}
	use.Environment.Name = "reports-2"
	use.BuildAgent = func(id string, _ int64, made []TemplateSkillUsed) (contracts.RawJSON, error) {
		if made[0].Action != "reused" || made[0].Version != "2" || made[1].Action != "reused" || made[1].Version != "1" {
			t.Errorf("skills with the same content: %+v", made)
		}
		return contracts.RawJSON(`{"id":"` + id + `","version":1,"name":"reports-2","model":{"id":"m1"}}`), nil
	}
	if _, err := templates.Use(ctx, grp, use); err != nil {
		t.Fatal(err)
	}
	if again := rows(); again["skills"] != after["skills"] || again["skill_files"] != after["skill_files"] {
		t.Fatalf("reused skills grew: %v then %v", after, again)
	}
}

func equalCounts(a, b map[string]int) bool {
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return len(a) == len(b)
}
