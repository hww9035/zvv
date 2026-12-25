package skill

import (
	"strings"
	"testing"
	"testing/fstest"
)

func TestParseMarkdown(t *testing.T) {
	raw := []byte("---\nname: code-review\ndescription: Review code changes\ntools:\n  - read_file\n  - grep\n---\n\nCheck for bugs and security issues.\n")
	s, err := ParseMarkdown(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if s.Name != "code-review" || s.Description != "Review code changes" {
		t.Errorf("unexpected metadata: %#v", s)
	}
	if len(s.Tools) != 2 || s.Tools[0] != "read_file" {
		t.Errorf("tools = %v", s.Tools)
	}
	if s.Prompt != "Check for bugs and security issues." {
		t.Errorf("prompt = %q", s.Prompt)
	}

	if _, err := ParseMarkdown([]byte("no frontmatter")); err == nil {
		t.Errorf("expected error without frontmatter")
	}
	if _, err := ParseMarkdown([]byte("---\nname: x\n")); err == nil {
		t.Errorf("expected unclosed frontmatter error")
	}
}

func TestLoadFSAndRender(t *testing.T) {
	fsys := fstest.MapFS{
		"coding/SKILL.md":      {Data: []byte("---\nname: coding\ndescription: coding\n---\nWrite clean code.\n")},
		"review/SKILL.md":      {Data: []byte("---\nname: review\ndescription: review\n---\nFind bugs.\n")},
		"review/README.md":     {Data: []byte("ignored")},
	}
	skills, err := LoadFS(fsys)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(skills) != 2 {
		t.Fatalf("expected 2 skills, got %d", len(skills))
	}
	out := Render(skills...)
	if !strings.Contains(out, "## Skill: coding") || !strings.Contains(out, "Find bugs.") {
		t.Errorf("render = %q", out)
	}
}
