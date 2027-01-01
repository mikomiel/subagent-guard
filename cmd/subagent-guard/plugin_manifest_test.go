package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestClaudePluginManifestAndSkill(t *testing.T) {
	t.Parallel()
	repoRoot := filepath.Join("..", "..")
	raw, err := os.ReadFile(filepath.Join(repoRoot, ".claude-plugin", "marketplace.json"))
	if err != nil {
		t.Fatalf("read marketplace manifest: %v", err)
	}
	if ok := strings.HasPrefix(strings.TrimSpace(string(raw)), "{"); !ok {
		t.Fatal("marketplace manifest is not a JSON object")
	}

	var manifest struct {
		Name  string `json:"name"`
		Owner struct {
			Name string `json:"name"`
		} `json:"owner"`
		Plugins []struct {
			Name   string `json:"name"`
			Source struct {
				Source string `json:"source"`
				URL    string `json:"url"`
			} `json:"source"`
			Strict     *bool    `json:"strict"`
			Skills     []string `json:"skills"`
			UserConfig map[string]struct {
				Type     string `json:"type"`
				Required bool   `json:"required"`
			} `json:"userConfig"`
			MCPServers map[string]struct {
				Command string   `json:"command"`
				Args    []string `json:"args"`
			} `json:"mcpServers"`
		} `json:"plugins"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatalf("parse marketplace manifest: %v", err)
	}
	if manifest.Name != "subagent-guard" || manifest.Owner.Name != "mikomiel" || len(manifest.Plugins) != 1 {
		t.Fatalf("unexpected marketplace header: %+v", manifest)
	}
	plugin := manifest.Plugins[0]
	if plugin.Name != "subagent-guard" || plugin.Source.URL != "https://github.com/mikomiel/subagent-guard.git" {
		t.Fatalf("unexpected plugin identity: %+v", plugin)
	}
	if len(plugin.Skills) != 1 || plugin.Skills[0] != "./integrations/claude/skills/subagent-workflow" {
		t.Fatalf("unexpected plugin skills: %v", plugin.Skills)
	}
	if plugin.Strict == nil || *plugin.Strict {
		t.Fatal("plugin strict must be false")
	}
	config, ok := plugin.UserConfig["config_path"]
	if !ok || config.Type != "string" || !config.Required {
		t.Fatalf("unexpected plugin userConfig: %+v", plugin.UserConfig)
	}
	server, ok := plugin.MCPServers["subagent-guard"]
	if !ok || server.Command != "subagent-guard" {
		t.Fatalf("unexpected plugin mcp server: %+v", plugin.MCPServers)
	}
	wantArgs := []string{"mcp", "--config", "${user_config.config_path}"}
	if len(server.Args) != len(wantArgs) {
		t.Fatalf("plugin mcp args = %v, want %v", server.Args, wantArgs)
	}
	for i := range wantArgs {
		if server.Args[i] != wantArgs[i] {
			t.Fatalf("plugin mcp args = %v, want %v", server.Args, wantArgs)
		}
	}

	text := string(raw)
	for _, want := range []string{
		`"name": "subagent-guard"`,
		`"url": "https://github.com/mikomiel/subagent-guard.git"`,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("marketplace manifest missing %s", want)
		}
	}

	skillPath := filepath.Join(repoRoot, "integrations", "claude", "skills", "subagent-workflow", "SKILL.md")
	skillRaw, err := os.ReadFile(skillPath)
	if err != nil {
		t.Fatalf("read skill: %v", err)
	}
	skill := string(skillRaw)
	if strings.Contains(skill, "\r") {
		t.Fatal("skill must use plain line endings")
	}
	if !strings.HasPrefix(skill, "---\n") {
		t.Fatal("skill must begin with frontmatter")
	}
	rest := strings.TrimPrefix(skill, "---\n")
	head, body, ok := strings.Cut(rest, "\n---\n")
	if !ok {
		t.Fatal("skill frontmatter is not terminated")
	}
	for _, line := range strings.Split(head, "\n") {
		if !strings.HasPrefix(line, "name: ") && !strings.HasPrefix(line, "description: ") {
			t.Errorf("skill frontmatter may hold only name and description, got %q", line)
		}
	}
	for _, mark := range []string{"!`", "```!"} {
		if strings.Contains(head, mark) || strings.Contains(body, mark) {
			t.Errorf("skill holds %q, which Claude Code could execute as a command", mark)
		}
	}
	if !strings.Contains(head, "name: subagent-workflow") {
		t.Fatalf("skill name does not match directory: %q", head)
	}
}
