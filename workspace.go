package agentkit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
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

// SkillMetadata describes a skill discovered under .agents/skills/<name>/SKILL.md or skills/<name>/SKILL.md.
type SkillMetadata struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Path        string   `json:"path"`
	References  []string `json:"references,omitempty"`
	body        string
	skillRelDir string
	fsys        fs.FS
}

// WorkspaceContext holds project instructions (AGENTS.md) and discovered Agent Skills.
type WorkspaceContext struct {
	RootDir             string          `json:"rootDir,omitempty"`
	AgentsMDPath        string          `json:"agentsMDPath,omitempty"`
	AgentsMDContent     string          `json:"-"`
	Skills              []SkillMetadata `json:"skills,omitempty"`
	byName              map[string]SkillMetadata
	fsys                fs.FS
	skillPromptMode     string
	maxPromptSkillBytes int
}

// LoadWorkspace loads AGENTS.md and workspace skills according to WorkspaceConfig,
// layering embedded FS and on-disk Dir when both are supplied.
func LoadWorkspace(cfg WorkspaceConfig) (*WorkspaceContext, error) {
	hasDir := strings.TrimSpace(cfg.Dir) != ""
	hasAgents := strings.TrimSpace(cfg.AgentsMD) != ""
	if cfg.FS == nil && !hasDir && !hasAgents {
		return nil, nil
	}

	wc := &WorkspaceContext{
		byName:              make(map[string]SkillMetadata),
		skillPromptMode:     strings.ToLower(strings.TrimSpace(cfg.SkillPromptMode)),
		maxPromptSkillBytes: cfg.MaxPromptSkillBytes,
	}
	if wc.skillPromptMode == "" {
		wc.skillPromptMode = "auto"
	}
	if wc.maxPromptSkillBytes <= 0 {
		wc.maxPromptSkillBytes = DefaultMaxPromptSkillBytes
	}

	skillDirs := normalizeSkillDirs(cfg.SkillsDirs)

	if cfg.FS != nil {
		wc.fsys = cfg.FS
		wc.RootDir = "embedded"
		wc.loadLayerFromFS(cfg.FS, skillDirs)
	}
	if hasDir {
		absRoot, err := filepath.Abs(cfg.Dir)
		if err != nil {
			return nil, err
		}
		dirFS := os.DirFS(absRoot)
		wc.RootDir = absRoot
		if wc.fsys == nil {
			wc.fsys = dirFS
		}
		wc.loadLayerFromFS(dirFS, skillDirs)
	}

	wc.mergeInlineAgentsMD(cfg.AgentsMD)
	wc.finalizeSkills()
	return wc, nil
}

func normalizeSkillDirs(extra []string) []string {
	seen := make(map[string]struct{})
	var out []string
	add := func(dir string) {
		d := strings.Trim(path.Clean(filepath.ToSlash(strings.TrimSpace(dir))), "/")
		if d == "" || d == "." || strings.HasPrefix(d, "..") {
			return
		}
		if _, ok := seen[d]; ok {
			return
		}
		seen[d] = struct{}{}
		out = append(out, d)
	}
	add(".agents/skills")
	add("skills")
	for _, d := range extra {
		add(d)
	}
	return out
}

func (wc *WorkspaceContext) loadLayerFromFS(fsys fs.FS, skillDirs []string) {
	if fsys == nil || wc == nil {
		return
	}
	if wc.byName == nil {
		wc.byName = make(map[string]SkillMetadata)
	}
	for _, name := range []string{"AGENTS.md", "agents.md"} {
		if data, err := fs.ReadFile(fsys, name); err == nil {
			content := strings.TrimSpace(string(data))
			if content == "" {
				continue
			}
			if wc.AgentsMDContent == "" {
				wc.AgentsMDPath = name
				wc.AgentsMDContent = content
			} else if wc.AgentsMDContent != content {
				wc.AgentsMDPath = wc.AgentsMDPath + " + " + name
				wc.AgentsMDContent = wc.AgentsMDContent + "\n\n" + content
			}
			break
		}
	}

	for _, skillsRoot := range skillDirs {
		entries, err := fs.ReadDir(fsys, skillsRoot)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			skillRelDir := path.Join(skillsRoot, entry.Name())
			skillFile := path.Join(skillRelDir, "SKILL.md")
			raw, rerr := fs.ReadFile(fsys, skillFile)
			if rerr != nil {
				continue
			}
			meta := parseSkillMarkdownFS(fsys, entry.Name(), string(raw), skillRelDir)
			meta.fsys = fsys
			wc.byName[strings.ToLower(meta.Name)] = meta
		}
	}
}

func (wc *WorkspaceContext) finalizeSkills() {
	if wc == nil {
		return
	}
	skills := make([]SkillMetadata, 0, len(wc.byName))
	for _, sk := range wc.byName {
		skills = append(skills, sk)
	}
	sort.Slice(skills, func(i, j int) bool {
		return skills[i].Name < skills[j].Name
	})
	wc.Skills = skills
}

func (wc *WorkspaceContext) mergeInlineAgentsMD(inline string) {
	inline = strings.TrimSpace(inline)
	if inline == "" || wc == nil {
		return
	}
	if wc.AgentsMDPath == "" {
		wc.AgentsMDPath = "AGENTS.md (inline)"
		wc.AgentsMDContent = inline
		return
	}
	wc.AgentsMDContent = wc.AgentsMDContent + "\n\n" + inline
}

// PromptSupplement formats AGENTS.md and discovered skills for injection into the system prompt.
// Depending on WorkspaceConfig.SkillPromptMode ("auto", "full", or "summary"), SKILL.md bodies
// are proactively inlined up to MaxPromptSkillBytes, with load_skill available for remaining skills and references/.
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
	if len(wc.Skills) == 0 {
		return sb.String()
	}

	mode := strings.ToLower(strings.TrimSpace(wc.skillPromptMode))
	if mode == "" {
		mode = "auto"
	}
	maxBytes := wc.maxPromptSkillBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxPromptSkillBytes
	}

	if mode == "summary" {
		sb.WriteString("\n\n[Available Agent Skills]\n")
		sb.WriteString("Use the `load_skill` tool to read a skill's full instructions before following it:\n")
		for _, sk := range wc.Skills {
			sb.WriteString(fmt.Sprintf("- %s: %s\n", sk.Name, sk.Description))
		}
		return sb.String()
	}

	var inlineSkills []SkillMetadata
	var summarySkills []SkillMetadata
	usedBytes := 0
	for _, sk := range wc.Skills {
		bodyLen := len(sk.body)
		if bodyLen > 0 && usedBytes+bodyLen <= maxBytes {
			inlineSkills = append(inlineSkills, sk)
			usedBytes += bodyLen
		} else {
			summarySkills = append(summarySkills, sk)
		}
	}

	if len(inlineSkills) > 0 {
		sb.WriteString("\n\n[Workspace Skills (Preloaded)]\n")
		for _, sk := range inlineSkills {
			sb.WriteString(fmt.Sprintf("\n### Skill: %s (%s)\n", sk.Name, sk.Path))
			if sk.Description != "" {
				sb.WriteString("Description: ")
				sb.WriteString(sk.Description)
				sb.WriteByte('\n')
			}
			if len(sk.References) > 0 {
				sb.WriteString("References (read on demand with `load_skill` + `reference`): ")
				sb.WriteString(strings.Join(sk.References, ", "))
				sb.WriteByte('\n')
			}
			sb.WriteString(sk.body)
			sb.WriteByte('\n')
		}
	}

	if len(summarySkills) > 0 {
		sb.WriteString("\n\n[Additional Agent Skills (load on demand)]\n")
		sb.WriteString("Use the `load_skill` tool to read full instructions for these skills:\n")
		for _, sk := range summarySkills {
			sb.WriteString(fmt.Sprintf("- %s: %s\n", sk.Name, sk.Description))
		}
	}
	return sb.String()
}

const maxSkillReferenceBytes = 256 * 1024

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
				slashRef := filepath.ToSlash(ref)
				if path.IsAbs(slashRef) || strings.HasPrefix(slashRef, "/") {
					return "", errors.New("reference path escapes skill references directory")
				}
				cleaned := path.Clean(slashRef)
				if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
					return "", errors.New("reference path escapes skill references directory")
				}
				candidate := path.Join(sk.skillRelDir, "references", cleaned)
				targetFS := sk.fsys
				if targetFS == nil {
					targetFS = wc.fsys
				}
				f, err := targetFS.Open(candidate)
				if err != nil {
					return "", err
				}
				data, err := io.ReadAll(io.LimitReader(f, maxSkillReferenceBytes+1))
				_ = f.Close()
				if err != nil {
					return "", err
				}
				truncated := len(data) > maxSkillReferenceBytes
				if truncated {
					data = data[:maxSkillReferenceBytes]
					for i := 0; i < utf8.UTFMax-1 && len(data) > 0; i++ {
						r, size := utf8.DecodeLastRune(data)
						if r != utf8.RuneError || size != 1 {
							break
						}
						data = data[:len(data)-1]
					}
				}
				resp := map[string]any{
					"name":      sk.Name,
					"reference": cleaned,
					"content":   string(data),
				}
				if truncated {
					resp["truncated"] = true
				}
				b, _ := json.Marshal(resp)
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

func parseSkillMarkdownFS(fsys fs.FS, folderName, raw, skillRelDir string) SkillMetadata {
	meta := SkillMetadata{
		Name:        folderName,
		Path:        path.Join(skillRelDir, "SKILL.md"),
		skillRelDir: skillRelDir,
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

	refsDir := path.Join(skillRelDir, "references")
	if entries, err := fs.ReadDir(fsys, refsDir); err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				meta.References = append(meta.References, e.Name())
			}
		}
		sort.Strings(meta.References)
	}
	return meta
}
