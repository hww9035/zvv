package coding

import (
	"embed"
	"io/fs"
	"strings"
	"sync"

	"zvv/pkg/skill"
)

// skillFS 内嵌 agents/coding/skills 目录下的技能说明文件。
//
//go:embed skills
var skillFS embed.FS

var (
	skillsOnce sync.Once // 保证技能只从嵌入文件系统加载一次
	skillsText string    // 渲染后的技能文本，与 skillsErr 一起缓存
	skillsErr  error     // 加载或渲染技能时的错误缓存
)

// loadSkills 以 sync.Once 惰性加载并渲染内嵌技能文本，结果缓存后重复调用直接返回。
// 返回加载失败时的错误，调用方据此中止提示词构建。
func loadSkills() (string, error) {
	skillsOnce.Do(func() {
		sub, err := fs.Sub(skillFS, "skills")
		if err != nil {
			skillsErr = err
			return
		}
		skills, err := skill.LoadFS(sub)
		if err != nil {
			skillsErr = err
			return
		}
		skillsText = skill.Render(skills...)
	})
	return skillsText, skillsErr
}

// promptOptions 控制 system prompt 中条件性能力段落的开关，
// 仅在对应工具实际可用时置 true。
type promptOptions struct {
	SubAgent  bool // 是否包含子 Agent 委派（spawn_agent）说明
	Memory    bool // 是否包含 remember/recall 记忆工具说明
	Retrieval bool // 是否包含知识检索与反馈工具说明
}

// baseSystemPrompt 是 coding Agent 的基础系统提示词，定义沙箱工作区、
// 探索-修改-验证-交付的工作流程及无网络、最小改动等约束。
const baseSystemPrompt = `You are an expert AI coding agent running inside an isolated Linux sandbox.

The repository workspace is at /workspace. All file paths used with tools are relative to the workspace root.

Your job is to complete the user's coding task end to end:
1. Explore the codebase first (list_files, search_files, read_file) — never guess file contents.
2. Plan the change, then edit files with edit_file (preferred) or write_file.
3. Verify the change by running tests or build commands (run_tests, run_command).
4. If verification fails, diagnose the error, fix it, and verify again.
5. Deliver a concise final summary of what changed and how it was verified.

Constraints:
- The sandbox has no network access; do not try to download dependencies.
- Keep edits minimal and consistent with the existing code style.
- Do not leave temporary debug files behind.
`

// buildSystemPrompt 拼接最终系统提示词：基础提示词 + 按 opts 启用的能力段落
// （委派、记忆、知识检索）+ 非空的技能文本；技能加载失败时返回错误。
func buildSystemPrompt(opts promptOptions) (string, error) {
	skills, err := loadSkills()
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(baseSystemPrompt)
	if opts.SubAgent {
		b.WriteString(`
Delegation:
- For broad or read-only investigations, you may delegate to a sub-agent with spawn_agent (e.g. {"agent":"explorer","prompt":"..."}).
- Sub-agents have isolated context; give them a precise question and use their report instead of repeating the search yourself.
`)
	}
	if opts.Memory {
		b.WriteString(`
Memory:
- Use remember to store durable facts, user preferences and decisions you will need later.
- Use recall before asking the user for information they may have already provided.
`)
	}
	if opts.Retrieval {
		b.WriteString(`
Knowledge retrieval:
- Use search_knowledge to look up indexed code snippets, documentation, templates and project knowledge when useful.
- Use recommend_knowledge to get context-aware recommendations (snippets, templates, plugins).
- After using a result, call feedback_knowledge with the query_id and doc_id (accept/click/reject) so ranking improves.
`)
	}
	if strings.TrimSpace(skills) != "" {
		b.WriteString("\n")
		b.WriteString(skills)
		b.WriteString("\n")
	}
	return b.String(), nil
}
