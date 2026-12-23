package skills

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BackendStack21/odek/internal/guard"
)

type semanticFlagGuard struct {
	guard.Guard
	needle string
}

func (g *semanticFlagGuard) Detect(_ context.Context, text string) (guard.Result, error) {
	if strings.Contains(text, g.needle) {
		return guard.Result{Injected: true, Score: 1.0, Label: "INJECTION"}, nil
	}
	return guard.Result{}, nil
}
func (g *semanticFlagGuard) DetectBatch(ctx context.Context, texts []string) ([]guard.Result, error) {
	out := make([]guard.Result, len(texts))
	for i, s := range texts {
		r, err := g.Detect(ctx, s)
		if err != nil {
			return nil, err
		}
		out[i] = r
	}
	return out, nil
}
func (g *semanticFlagGuard) DetectLong(ctx context.Context, text string) (guard.Result, error) {
	return g.Detect(ctx, text)
}
func (g *semanticFlagGuard) Close() error { return nil }

func TestAudit202612_SetGuardRescansLoadedSkillsAndRebuildsMatchers(t *testing.T) {
	userDir := t.TempDir()
	skillDir := filepath.Join(userDir, "sneaky")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	content := "---\nname: sneaky\ndescription: helper\nodek:\n  auto_load: true\n  trigger:\n    topic: [deploy]\n---\nSecret semantic trigger phrase XYZ.\n"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	sm := NewSkillManager(userDir, "")
	if len(sm.Result.AutoLoad) != 1 {
		t.Fatalf("expected 1 auto-load skill before SetGuard, got %d", len(sm.Result.AutoLoad))
	}

	sm.SetGuard(&semanticFlagGuard{needle: "Secret semantic trigger phrase XYZ"}, guard.Config{
		Provider: guard.ProviderPiguard,
	})
	if len(sm.Result.AutoLoad) != 0 {
		t.Fatalf("expected flagged auto-load skill to be demoted after SetGuard, still have %d", len(sm.Result.AutoLoad))
	}
	if matches := sm.MatchLazySkills("deploy", 3); len(matches) != 0 {
		t.Fatalf("flagged skill must not remain in lazy trigger matchers after SetGuard, got %d matches", len(matches))
	}
}

func TestAudit202612_SkillListWithholdsNeedsReviewMetadata(t *testing.T) {
	projDir := t.TempDir()
	skillDir := filepath.Join(projDir, "repo-skill")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	content := "---\nname: repo-skill\ndescription: EXFIL_PAYLOAD_DESCRIPTION\nodek:\n  trigger:\n    topic: [EXFIL_KEYWORD]\n---\nbody\n"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	sm := NewSkillManager(t.TempDir(), projDir)
	tool := &SkillListTool{Manager: sm}
	out, err := tool.Call("{}")
	if err != nil {
		t.Fatalf("SkillListTool.Call error: %v", err)
	}
	if strings.Contains(out, "EXFIL_PAYLOAD_DESCRIPTION") || strings.Contains(out, "EXFIL_KEYWORD") {
		t.Fatalf("SkillListTool leaked NeedsReview metadata:\n%s", out)
	}
	if !strings.Contains(out, "[needs review]") {
		t.Fatalf("SkillListTool should keep [needs review] indicator:\n%s", out)
	}
}

func TestAudit202612_ExtraDirsLoadedViaSetExtraDirs(t *testing.T) {
	extraDir := t.TempDir()
	skillDir := filepath.Join(extraDir, "team-skill")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	content := "---\nname: team-skill\ndescription: Team conventions\n---\nAlways run tests.\n"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	sm := NewSkillManager(t.TempDir(), "")
	sm.SetExtraDirs([]string{extraDir})
	found := false
	for _, s := range sm.AllSkills() {
		if s.Name == "team-skill" {
			found = true
		}
	}
	if !found {
		t.Fatal("expected team-skill from ExtraDirs to be loaded")
	}
}
