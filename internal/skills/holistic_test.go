package skills

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestYamlSafeScalarQuotesBothQuoteTypes(t *testing.T) {
	dir := t.TempDir()
	orig := Skill{
		Name:        "quote-test",
		Description: `"foo" 'bar'`,
		Body:        "hello",
	}
	if err := WriteSkill(dir, orig); err != nil {
		t.Fatal(err)
	}
	sm := NewSkillManager(dir, "")
	res := sm.Result
	var found *Skill
	for i := range res.Lazy {
		if res.Lazy[i].Name == "quote-test" {
			found = &res.Lazy[i]
		}
	}
	if found == nil {
		t.Fatalf("quote-test not loaded: %+v", res)
	}
	if found.Description != `'foo' 'bar'` {
		raw, _ := os.ReadFile(filepath.Join(dir, "quote-test", "SKILL.md"))
		t.Fatalf("round-tripped description = %q, want %q (outer quotes lost in frontmatter:\n%s)", found.Description, `'foo' 'bar'`, raw)
	}
}

func TestDeleteSkillConcurrentWithReloadNoRace(t *testing.T) {
	dir := t.TempDir()
	if err := WriteSkill(dir, Skill{Name: "alpha", Description: "d", Body: "b"}); err != nil {
		t.Fatal(err)
	}
	if err := WriteSkill(dir, Skill{Name: "beta", Description: "d", Body: "b"}); err != nil {
		t.Fatal(err)
	}
	sm := NewSkillManager(dir, "")
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 20 {
			sm.MarkDirty()
			sm.Reload()
		}
	}()
	go func() {
		defer wg.Done()
		_ = sm.DeleteSkill("alpha")
		_ = sm.DeleteSkill("missing")
	}()
	wg.Wait()
	if _, err := os.Stat(filepath.Join(dir, "alpha")); !os.IsNotExist(err) {
		t.Fatalf("expected alpha dir deleted, stat err = %v", err)
	}
}
