package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProjectInstructionsScopeAndOverride(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := root.Mkdir("src", 0755); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"AGENTS.md": "root rule", "AGENTS.override.md": "root override", "src/AGENTS.md": "inner rule"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0644); err != nil {
			t.Fatal(err)
		}
	}
	rules, err := projectRules(root, "src", false)
	if err != nil || !strings.Contains(rules, "root override") || !strings.Contains(rules, "inner rule") || strings.Contains(rules, "root rule") || strings.Index(rules, "root override") > strings.Index(rules, "inner rule") {
		t.Fatalf("incorrect instruction precedence: %s (%v)", rules, err)
	}
	sub, err := projectRules(root, "src", true)
	if err != nil || strings.Contains(sub, "root override") || !strings.Contains(sub, "inner rule") {
		t.Fatalf("subdirectory rules: %s (%v)", sub, err)
	}
	if _, err = projectRules(root, "../outside", false); err == nil {
		t.Fatal("outside project accepted")
	}
}

func TestSessionGrantScopeAndQuestionAnswer(t *testing.T) {
	a := &agent{}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	pending := func(item *proposal) chan error {
		out := make(chan error, 1)
		go func() { out <- a.awaitApproval(ctx, item) }()
		for len(a.pendingCommands(item.Chat)) == 0 {
			select {
			case <-ctx.Done():
				t.Fatal("missing request")
			case <-time.After(time.Millisecond):
			}
		}
		return out
	}
	p := proposal{ID: "original", Chat: "A", Project: "project", Kind: "run_command", Command: "pwd"}
	done := pending(&p)
	if _, err := a.decideWithAnswer(p.ID, p.Chat, "allowed", "session", ""); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	p.ID = "repeat"
	if err := a.awaitApproval(ctx, &p); err != nil {
		t.Fatal(err)
	}
	p.ID = "other"
	p.Chat = "B"
	done = pending(&p)
	if _, err := a.decide(p.ID, p.Chat, "denied"); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil {
		t.Fatal("leaked grant across sessions")
	}
	q := &proposal{ID: "question", Chat: "A", Kind: "question", Command: "Which directory?", Options: `["src","lib"]`}
	done = pending(q)
	if _, err := a.decideWithAnswer(q.ID, q.Chat, "allowed", "session", ""); err == nil {
		t.Fatal("question answered without text")
	}
	if _, err := a.decideWithAnswer(q.ID, q.Chat, "allowed", "session", "new"); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil || q.answerText != "new" {
		t.Fatalf("answer %q, %v", q.answerText, err)
	}
}
