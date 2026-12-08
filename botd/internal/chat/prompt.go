package chat

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Prompts loads the layered system prompt: shared core, a private/group
// context, optional modes, one persona and a dynamic state tail. Order matters
// for provider prefix caching, so the most-shared content always comes first
// and the per-message state stays last.
type Prompts struct {
	Dir      string
	Core     string
	Private  string
	Groups   map[string]string
	Modes    map[string]string
	Personas map[string]string
}

// LoadPrompts reads prompts/core.md, private.md, groups/<id>.md, modes/<name>.md
// and personas/<name>.md (all optional except core).
func LoadPrompts(dir string) (*Prompts, error) {
	p := &Prompts{Dir: dir,
		Groups: map[string]string{}, Modes: map[string]string{},
		Personas: map[string]string{}}

	core, err := os.ReadFile(filepath.Join(dir, "core.md"))
	if err != nil {
		return nil, fmt.Errorf("prompts: read core.md: %w", err)
	}
	p.Core = strings.TrimSpace(string(core))

	if body, err := os.ReadFile(filepath.Join(dir, "private.md")); err == nil {
		p.Private = strings.TrimSpace(string(body))
	}

	for _, kind := range []string{"groups", "modes", "personas"} {
		entries, err := os.ReadDir(filepath.Join(dir, kind))
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
				continue
			}
			body, err := os.ReadFile(filepath.Join(dir, kind, e.Name()))
			if err != nil {
				return nil, fmt.Errorf("prompts: read %s/%s: %w", kind, e.Name(), err)
			}
			name := strings.TrimSuffix(e.Name(), ".md")
			switch kind {
			case "groups":
				p.Groups[name] = strings.TrimSpace(string(body))
			case "modes":
				p.Modes[name] = strings.TrimSpace(string(body))
			default:
				p.Personas[name] = strings.TrimSpace(string(body))
			}
		}
	}
	return p, nil
}

// PersonaNames lists personas in a stable order.
func (p *Prompts) PersonaNames() []string {
	names := make([]string, 0, len(p.Personas))
	for n := range p.Personas {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// System assembles the system prompt for one session. Everything here is stable
// for the whole session (mode switches start a new session), so it stays
// byte-identical across turns and rides the provider's prefix cache; volatile
// state such as the clock travels with the current user message instead.
func (p *Prompts) System(groupKey, persona string, modes []string) string {
	var b strings.Builder
	b.WriteString(p.Core)
	if groupKey == "private" {
		if p.Private != "" {
			b.WriteString("\n\n## 私聊设定\n\n")
			b.WriteString(p.Private)
		}
	} else if g := p.Groups[groupKey]; g != "" {
		b.WriteString("\n\n## 本群补充设定\n\n")
		b.WriteString(g)
	}
	for _, m := range modes {
		body := p.Modes[m]
		if body == "" {
			continue
		}
		b.WriteString("\n\n## 当前模式：" + m + "\n\n")
		b.WriteString(body)
	}
	if persona != "" {
		body := p.Personas[persona]
		if body == "" {
			body = fmt.Sprintf("`[%s]`\n（该人设未定义，保持自然、简洁的聊天语气。）", persona)
		}
		b.WriteString("\n\n## 当前人设\n\n")
		b.WriteString(body)
	}
	return b.String()
}
