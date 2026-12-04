package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBoundDeviceScansOnlySelectedScope(t *testing.T) {
	dir := t.TempDir()
	add := func(path, body string) {
		t.Helper()
		path = filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	add(".agents/skills/docs/SKILL.md", "sample")
	add(".agents/skills/docs/assets/demo.txt", "example")
	add(".agents/skills/single.md", "single")
	add(".agents/skills/huge/SKILL.md", strings.Repeat("x", importFileLimit+1))
	outside := filepath.Join(t.TempDir(), "private")
	if err := os.WriteFile(outside, []byte("never-read-secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, ".agents/skills/docs/link")); err != nil {
		t.Skip("symlinks unavailable", err)
	}
	add(".mcp.json", `{"mcpServers":{"demo":{"command":"node","args":["demo.mjs"],"env":{"TOKEN":"device-only"},"enabled":true,"id":"untrusted"},"unknown":{"type":"sse","url":"https://example.invalid"}}}`)
	add(".claude.json", `{"mcpServers":{"global":{"command":"npx"}}}`)
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	result := scanDeviceImports(root, "skill", true)
	if len(result.Candidates) != 2 || result.Skipped < 1 {
		t.Fatalf("unexpected skill scan: count=%d skipped=%d", len(result.Candidates), result.Skipped)
	}
	b, _ := json.Marshal(result)
	if strings.Contains(string(b), "never-read") || !strings.Contains(string(b), "assets/demo.txt") {
		t.Fatal("invalid skill resources")
	}
	project := scanDeviceImports(root, "mcp", true)
	if len(project.Candidates) != 1 || project.Candidates[0].Entry["name"] != "demo" || project.Candidates[0].Entry["id"] != nil || project.Skipped != 1 {
		t.Fatal("unexpected project configuration")
	}
	global := scanDeviceImports(root, "mcp", false)
	if len(global.Candidates) != 1 || global.Candidates[0].Entry["name"] != "global" {
		t.Fatal("unexpected global configuration")
	}
}
