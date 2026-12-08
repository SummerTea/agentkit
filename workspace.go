package agentkit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

// TokenCounter estimates token counts for prompts and conversation messages.
// Hosts can plug in a TikToken implementation (e.g. github.com/pkoukk/tiktoken-go)
// via Config.TokenCounter; by default a zero-dependency CJK+ASCII heuristic counter is used.
type TokenCounter interface {
	Count(text string) int
}

// TokenCounterFunc adapts an ordinary function to TokenCounter.
type TokenCounterFunc func(text string) int

func (f TokenCounterFunc) Count(text string) int {
	if f == nil {
		return EstimateTokens(text)
	}
	return f(text)
}

// EstimateTokens provides a fast, offline-safe token count estimate that accounts for
// both ASCII (~4 chars/token) and CJK/multibyte text (~1.5 runes/token).
func EstimateTokens(text string) int {
	if text == "" {
		return 0
	}
	var asciiChars, multibyteRunes int
	for _, r := range text {
		if r < utf8.RuneSelf {
			asciiChars++
		} else {
			multibyteRunes++
		}
	}
	tokens := (asciiChars+3)/4 + (multibyteRunes*2+2)/3
	if tokens < 1 {
		return 1
	}
	return tokens
}

// SkillMetadata describes a skill discovered under .agents/skills/<name>/SKILL.md.
type SkillMetadata struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Path        string   `json:"path"`
	References  []string `json:"references,omitempty"`
	body        string
	dir         string
}

// WorkspaceContext holds project instructions (AGENTS.md) and discovered Agent Skills.
type WorkspaceContext struct {
	RootDir         string          `json:"rootDir,omitempty"`
	AgentsMDPath    string          `json:"agentsMDPath,omitempty"`
	AgentsMDContent string          `json:"-"`
	Skills          []SkillMetadata `json:"skills,omitempty"`
	byName          map[string]SkillMetadata
}

// LoadWorkspaceContext scans rootDir for AGENTS.md (or agents.md) and .agents/skills/*/SKILL.md.
func LoadWorkspaceContext(rootDir string) (*WorkspaceContext, error) {
	if strings.TrimSpace(rootDir) == "" {
		return nil, nil
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, err
	}
	wc := &WorkspaceContext{
		RootDir: absRoot,
		byName:  make(map[string]SkillMetadata),
	}

	// 1. Load AGENTS.md (check common casing).
	for _, name := range []string{"AGENTS.md", "agents.md"} {
		candidate := filepath.Join(absRoot, name)
		data, err := os.ReadFile(candidate)
		if err == nil {
			wc.AgentsMDPath = name
			wc.AgentsMDContent = strings.TrimSpace(string(data))
			break
		}
	}

	// 2. Discover skills under .agents/skills/*/SKILL.md (open Agent Skills standard).
	skillsDir := filepath.Join(absRoot, ".agents", "skills")
	entries, err := os.ReadDir(skillsDir)
	if err == nil {
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			skillDir := filepath.Join(skillsDir, entry.Name())
			skillFile := filepath.Join(skillDir, "SKILL.md")
			raw, rerr := os.ReadFile(skillFile)
			if rerr != nil {
				continue
			}
			meta := parseSkillMarkdown(entry.Name(), string(raw), skillDir, absRoot)
			wc.Skills = append(wc.Skills, meta)
			wc.byName[strings.ToLower(meta.Name)] = meta
		}
		sort.Slice(wc.Skills, func(i, j int) bool {
			return wc.Skills[i].Name < wc.Skills[j].Name
		})
	}

	return wc, nil
}

// PromptSupplement formats AGENTS.md and Stage-1 Skill metadata (name + description)
// for injection into the system prompt following progressive disclosure.
func (wc *WorkspaceContext) PromptSupplement() string {
	if wc == nil {
		return ""
	}
	var sb strings.Builder
	if wc.AgentsMDContent != "" {
		sb.WriteString("\n\n[Project Instructions (")
		sb.WriteString(wc.AgentsMDPath)
		sb.WriteString(")]\n")
		sb.WriteString(wc.AgentsMDContent)
	}
	if len(wc.Skills) > 0 {
		sb.WriteString("\n\n[Available Agent Skills (.agents/skills)]\n")
		sb.WriteString("Use the `load_skill` tool to read a skill's full instructions before following it:\n")
		for _, sk := range wc.Skills {
			sb.WriteString(fmt.Sprintf("- %s: %s\n", sk.Name, sk.Description))
		}
	}
	return sb.String()
}

// LoadSkillTool returns a read-only tool that loads a skill's full SKILL.md body
// or a bundled reference file on demand (Stage 2 & Stage 3 progressive disclosure).
func (wc *WorkspaceContext) LoadSkillTool() Tool {
	if wc == nil || len(wc.Skills) == 0 {
		return nil
	}
	return NewFuncTool(
		"load_skill",
		"Load the full SKILL.md instructions (or an optional reference file under references/) for a discovered workspace skill.",
		ObjectSchema(map[string]JSONSchemaProperty{
			"name":      {Type: "string", Description: "Skill name from the available skills list"},
			"reference": {Type: "string", Description: "Optional relative filename under the skill's references/ directory"},
		}, "name"),
		func(_ context.Context, args json.RawMessage) (string, error) {
			var in struct {
				Name      string `json:"name"`
				Reference string `json:"reference"`
			}
			if err := json.Unmarshal(args, &in); err != nil {
				return "", err
			}
			sk, ok := wc.byName[strings.ToLower(strings.TrimSpace(in.Name))]
			if !ok {
				return "", fmt.Errorf("skill %q not found", in.Name)
			}
			if ref := strings.TrimSpace(in.Reference); ref != "" {
				refsRoot := filepath.Join(sk.dir, "references")
				candidate := filepath.Join(refsRoot, filepath.Clean(ref))
				rel, err := filepath.Rel(refsRoot, candidate)
				if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
					return "", errors.New("reference path escapes skill references directory")
				}
				data, err := os.ReadFile(candidate)
				if err != nil {
					return "", err
				}
				b, _ := json.Marshal(map[string]any{
					"name":      sk.Name,
					"reference": filepath.ToSlash(rel),
					"content":   string(data),
				})
				return string(b), nil
			}
			b, _ := json.Marshal(map[string]any{
				"name":        sk.Name,
				"description": sk.Description,
				"path":        sk.Path,
				"references":  sk.References,
				"content":     sk.body,
			})
			return string(b), nil
		},
	)
}

func parseSkillMarkdown(folderName, raw, skillDir, absRoot string) SkillMetadata {
	meta := SkillMetadata{
		Name: folderName,
		dir:  skillDir,
	}
	if rel, err := filepath.Rel(absRoot, filepath.Join(skillDir, "SKILL.md")); err == nil {
		meta.Path = filepath.ToSlash(rel)
	}

	body := strings.TrimSpace(raw)
	if strings.HasPrefix(body, "---") {
		rest := strings.TrimPrefix(body, "---")
		rest = strings.TrimLeft(rest, "\r\n")
		if idx := strings.Index(rest, "\n---"); idx >= 0 {
			fm := rest[:idx]
			after := rest[idx+4:]
			body = strings.TrimSpace(after)
			for _, line := range strings.Split(fm, "\n") {
				k, v, ok := strings.Cut(line, ":")
				if !ok {
					continue
				}
				key := strings.TrimSpace(strings.ToLower(k))
				val := strings.Trim(strings.TrimSpace(v), `"'`)
				switch key {
				case "name":
					if val != "" {
						meta.Name = val
					}
				case "description":
					meta.Description = val
				}
			}
		}
	}
	meta.body = body

	// List optional references/ files.
	refsDir := filepath.Join(skillDir, "references")
	if entries, err := os.ReadDir(refsDir); err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				meta.References = append(meta.References, e.Name())
			}
		}
		sort.Strings(meta.References)
	}
	return meta
}
