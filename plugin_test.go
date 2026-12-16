package main

import (
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

func repoRoot(t *testing.T) string {
	t.Helper()

	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot resolve the path of plugin_test.go")
	}
	return filepath.Dir(thisFile)
}

// Other tests in this package chdir into temp directories, so these read
// from the repo root resolved off this source file rather than from the
// working directory, which is not ours to rely on.
func repoFile(t *testing.T, rel string) []byte {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join(repoRoot(t), rel))
	if err != nil {
		t.Fatalf("reading %s: %v", rel, err)
	}
	return raw
}

// One skill file, and only one. Every plugin manifest points at skills/,
// the binary embeds it (see the go:embed in main.go), and the moment a
// second copy appears somewhere it starts going stale in silence.
func TestExactlyOneSkillFile(t *testing.T) {
	root := repoRoot(t)

	var found []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == ".git" || d.Name() == "node_modules") {
			return fs.SkipDir
		}
		if d.Name() == "SKILL.md" {
			rel, _ := filepath.Rel(root, path)
			found = append(found, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walking the repo: %v", err)
	}

	if len(found) != 1 || found[0] != filepath.Join("skills", "suppyhq", "SKILL.md") {
		t.Errorf("expected exactly skills/suppyhq/SKILL.md, found %v", found)
	}
}

// Every manifest names the same plugin, and a version that disagrees across
// them means one client installs something it shouldn't.
func TestPluginManifestsAgree(t *testing.T) {
	manifests := map[string]string{
		"plugin.json":                     "", // Agent Plugins 1.0.0 (Copilot CLI, Codex)
		".claude-plugin/plugin.json":      "", // Claude Code
		".claude-plugin/marketplace.json": "", // Claude Code, Codex, Copilot CLI
		".cursor-plugin/plugin.json":      "", // Cursor
		".cursor-plugin/marketplace.json": "", // Cursor
		".codex-plugin/plugin.json":       "", // Codex
		"gemini-extension.json":           "", // Gemini CLI
	}

	versions := map[string]string{}
	for path := range manifests {
		raw := repoFile(t, path)

		var parsed map[string]any
		if err := json.Unmarshal(raw, &parsed); err != nil {
			t.Fatalf("%s is not valid JSON: %v", path, err)
		}

		// The marketplace file wraps its entry in a plugins array.
		if plugins, ok := parsed["plugins"].([]any); ok {
			if len(plugins) != 1 {
				t.Fatalf("%s: expected exactly one plugin entry, got %d", path, len(plugins))
			}
			parsed = plugins[0].(map[string]any)
		}

		if name, _ := parsed["name"].(string); name != "suppyhq" {
			t.Errorf("%s: name is %q, want \"suppyhq\"", path, name)
		}
		if v, ok := parsed["version"].(string); ok {
			versions[path] = v
		}
	}

	var first, firstPath string
	for path, v := range versions {
		if first == "" {
			first, firstPath = v, path
			continue
		}
		if v != first {
			t.Errorf("version mismatch: %s says %q, %s says %q", firstPath, first, path, v)
		}
	}
}

// The MCP server every client registers is the CLI's own `suppyhq mcp`.
func TestMCPManifestPointsAtThisCLI(t *testing.T) {
	raw := repoFile(t, "mcp.json")

	var parsed struct {
		Schema     string `json:"$schema"`
		MCPServers map[string]struct {
			Type    string   `json:"type"`
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("mcp.json is not valid JSON: %v", err)
	}

	if parsed.Schema != "https://agent-plugins.org/schemas/1.0.0/mcp.schema.json" {
		t.Errorf("mcp.json $schema is %q", parsed.Schema)
	}

	server, ok := parsed.MCPServers["suppyhq"]
	if !ok {
		t.Fatal("mcp.json declares no \"suppyhq\" server")
	}
	if server.Type != "stdio" {
		t.Errorf("server type is %q, want \"stdio\"", server.Type)
	}
	if server.Command != "suppyhq" {
		t.Errorf("server command is %q, want \"suppyhq\"", server.Command)
	}
	if len(server.Args) != 1 || server.Args[0] != "mcp" {
		t.Errorf("server args are %v, want [mcp]", server.Args)
	}
}

// Every `suppyhq ...` command the skill tells an agent to run has to exist.
//
// This is the drift that actually costs something: the skill is the contract
// an agent reads, so a renamed command or a dropped flag means the agent
// confidently runs something that fails. basecamp-cli checks this against a
// generated .surface snapshot; commandCatalog() already is that surface, so
// there's nothing to generate.
func TestSkillOnlyReferencesRealCommands(t *testing.T) {
	paths := map[string]bool{}
	flags := map[string]bool{}

	// Catalog paths carry argument placeholders ("suppyhq thread <id>",
	// "suppyhq reply <id> [body]"). Index the command words only.
	commandWords := func(path string) string {
		var words []string
		for _, w := range strings.Fields(path) {
			if strings.HasPrefix(w, "<") || strings.HasPrefix(w, "[") {
				break
			}
			words = append(words, w)
		}
		return strings.Join(words, " ")
	}

	var walk func(specs []commandSpec)
	walk = func(specs []commandSpec) {
		for _, spec := range specs {
			paths[commandWords(spec.Path)] = true
			for _, f := range spec.Flags {
				flags["--"+f.Name] = true
			}
			walk(spec.Subcommands)
		}
	}
	walk(commandCatalog())

	allowed := map[string]bool{}
	for _, line := range strings.Split(string(repoFile(t, ".skill-drift-allowlist")), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			allowed[line] = true
		}
	}

	skill := string(repoFile(t, "skills/suppyhq/SKILL.md"))

	// Longest match wins: "suppyhq setup claude" before "suppyhq setup".
	commandRef := regexp.MustCompile(`suppyhq(?: [a-z][a-z-]*){1,3}`)
	for _, ref := range commandRef.FindAllString(skill, -1) {
		words := strings.Fields(ref)
		resolved := false
		for i := len(words); i > 1; i-- {
			if paths[strings.Join(words[:i], " ")] {
				resolved = true
				break
			}
		}
		if !resolved && !allowed[ref] {
			t.Errorf("SKILL.md references %q, which is not in commandCatalog(). "+
				"Add it to the catalog, or to .skill-drift-allowlist if the skill "+
				"mentions it on purpose.", ref)
		}
	}

	// Global flags from usage() apply to every command, so no single
	// catalog entry declares them.
	for _, global := range []string{"--help", "--version", "--json", "--quiet", "--agent"} {
		flags[global] = true
	}
	flagRef := regexp.MustCompile(`--[a-z][a-z-]*`)
	for _, f := range flagRef.FindAllString(skill, -1) {
		if !flags[f] && !allowed[f] {
			t.Errorf("SKILL.md references flag %q, which no command in commandCatalog() declares", f)
		}
	}
}

// Native manifests that don't read mcp.json by default must point at it, or
// the client installs the skill and silently drops the MCP server.
func TestNativeManifestsLoadTheMCPServer(t *testing.T) {
	for _, path := range []string{".claude-plugin/plugin.json", ".cursor-plugin/plugin.json", ".codex-plugin/plugin.json"} {
		var parsed struct {
			MCPServers string `json:"mcpServers"`
		}
		if err := json.Unmarshal(repoFile(t, path), &parsed); err != nil {
			t.Fatalf("%s is not valid JSON: %v", path, err)
		}

		if parsed.MCPServers != "./mcp.json" {
			t.Errorf("%s: mcpServers is %q, want \"./mcp.json\"", path, parsed.MCPServers)
		}
	}

	t.Run("gemini inlines the same server", func(t *testing.T) {
		var parsed struct {
			MCPServers map[string]struct {
				Command string   `json:"command"`
				Args    []string `json:"args"`
			} `json:"mcpServers"`
		}
		if err := json.Unmarshal(repoFile(t, "gemini-extension.json"), &parsed); err != nil {
			t.Fatalf("gemini-extension.json is not valid JSON: %v", err)
		}

		server := parsed.MCPServers["suppyhq"]
		if server.Command != "suppyhq" || len(server.Args) != 1 || server.Args[0] != "mcp" {
			t.Errorf("gemini suppyhq server is %+v, want suppyhq [mcp]", server)
		}
	})
}

// Without the CLI, the plugin's MCP tools can't start, and Claude Code only
// says that a server failed. The session hook tells the agent why, and the
// one line that installs it.
func TestSessionHookWithoutTheCLI(t *testing.T) {
	out := runSessionHook(t, t.TempDir())

	var payload map[string]any
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("the hook printed %q, not JSON: %v", out, err)
	}
	if payload["cli_installed"] != false {
		t.Errorf("cli_installed = %v, want false", payload["cli_installed"])
	}
	if hint, _ := payload["hint"].(string); !strings.Contains(hint, "curl -fsSL https://suppyhq.com/install-cli | bash") {
		t.Errorf("hint %q doesn't name the install line", hint)
	}
}

func TestSessionHookWithTheCLI(t *testing.T) {
	bin := t.TempDir()
	fake := "#!/bin/sh\necho \"suppyhq $*\"\n"
	if err := os.WriteFile(filepath.Join(bin, "suppyhq"), []byte(fake), 0o700); err != nil {
		t.Fatal(err)
	}

	out := runSessionHook(t, bin)

	if got := strings.TrimSpace(string(out)); got != "suppyhq agent-hook session-start" {
		t.Errorf("the hook ran %q, want the CLI's own session-start hook", got)
	}
}

// runSessionHook runs the Claude Code session hook as Claude Code does, in
// a shell, with dir first on an otherwise minimal PATH.
func runSessionHook(t *testing.T, dir string) []byte {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the hook is a POSIX shell command")
	}

	var config struct {
		Hooks map[string][]struct {
			Hooks []struct{ Command string }
		}
	}
	if err := json.Unmarshal(repoFile(t, ".claude-plugin/hooks/hooks.json"), &config); err != nil {
		t.Fatal(err)
	}
	command := config.Hooks["SessionStart"][0].Hooks[0].Command

	cmd := exec.Command("/bin/sh", "-c", command)
	cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin"}
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("the hook failed: %v", err)
	}
	return out
}
