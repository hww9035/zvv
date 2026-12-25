package skill

import (
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"gopkg.in/yaml.v3"
)

// Skill 表示一个由 SKILL.md 定义的技能：元数据来自 frontmatter，Prompt 来自正文。
type Skill struct {
	Name        string   `yaml:"name"`
	Description string   `yaml:"description"`
	Tools       []string `yaml:"tools"` // 该技能声明可用的工具名
	Prompt      string   `yaml:"-"`     // markdown 正文，作为注入模型的提示词
}

// ParseMarkdown parses a SKILL.md document with YAML frontmatter and a markdown body prompt.
func ParseMarkdown(raw []byte) (*Skill, error) {
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	var (
		fm     Skill
		prompt = strings.TrimSpace(text)
	)
	if strings.HasPrefix(text, "---\n") {
		rest := text[len("---\n"):]
		idx := strings.Index(rest, "\n---")
		if idx < 0 {
			return nil, errors.New("skill: unclosed frontmatter")
		}
		if err := yaml.Unmarshal([]byte(rest[:idx]), &fm); err != nil {
			return nil, fmt.Errorf("skill: parse frontmatter: %w", err)
		}
		body := rest[idx+len("\n---"):]
		body = strings.TrimPrefix(body, "\n")
		prompt = strings.TrimSpace(body)
	}
	if fm.Name == "" {
		return nil, errors.New("skill: name is required in frontmatter")
	}
	fm.Prompt = prompt
	return &fm, nil
}

// LoadFS walks fsys and loads every SKILL.md file.
func LoadFS(fsys fs.FS) ([]*Skill, error) {
	var out []*Skill
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || d.Name() != "SKILL.md" {
			return nil
		}
		raw, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		s, err := ParseMarkdown(raw)
		if err != nil {
			return fmt.Errorf("skill %s: %w", p, err)
		}
		out = append(out, s)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Render combines the prompts of the given skills in order.
func Render(skills ...*Skill) string {
	var parts []string
	for _, s := range skills {
		if s == nil || strings.TrimSpace(s.Prompt) == "" {
			continue
		}
		parts = append(parts, fmt.Sprintf("## Skill: %s\n\n%s", s.Name, s.Prompt))
	}
	return strings.Join(parts, "\n\n")
}
