package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestPlanCannotInvokeWriteCommandOrMCP(t *testing.T) {
	w, pr := projectForTest(t)
	a := &agent{ctx: t.Context(), projects: w}
	for _, tool := range []string{"write_file", "make_directory", "edit_file", "mcp.invoke", "run_command"} {
		_, err := a.tool(t.Context(), toolInput{Tool: tool, Project: pr.ID, Mode: "plan", Permission: "auto"})
		if err == nil || !strings.Contains(err.Error(), "规划模式") {
			t.Fatalf("plan allowed %s: %v", tool, err)
		}
	}
}

func TestWriteRequiresWebApprovalInAskMode(t *testing.T) {
	w, pr := projectForTest(t)
	a := &agent{ctx: t.Context(), projects: w}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	done := make(chan error, 1)
	q := toolInput{ID: "abcdef", Chat: "session", Project: pr.ID, Tool: "write_file", Path: "pending.txt", Version: "new", Text: "candidate", Permission: "ask"}
	go func() { _, err := a.tool(ctx, q); done <- err }()
	for len(a.pendingCommands(q.Chat)) == 0 {
		select {
		case <-ctx.Done():
			t.Fatal("missing web approval")
		case <-time.After(time.Millisecond):
		}
	}
	if _, err := w.files(pr, "files.read", q.Path, "", "", ""); err == nil {
		t.Fatal("wrote before approval")
	}
	if _, err := a.decide(q.ID, q.Chat, "denied"); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil {
		t.Fatal("denied write succeeded")
	}
	q.Permission = "edits"
	if _, err := a.tool(ctx, q); err != nil {
		t.Fatal(err)
	}
}

func TestChatKeysAreAccountScopedCoalescedAndInvalidated(t *testing.T) {
	var hits atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		key := workspaceKey{ID: 9, Group: 7, Name: "聊天", Key: "test-" + r.Header.Get("Authorization"), Status: "active"}
		json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"items": []workspaceKey{key}, "pages": 1, "total": 1}})
	}))
	defer server.Close()
	api := newUpstream(server.URL)
	var group sync.WaitGroup
	for i := 0; i < 16; i++ {
		group.Add(1)
		go func() {
			defer group.Done()
			key, err := api.chatKey(t.Context(), "A", 1, 7)
			if err != nil || key != "test-Bearer A" {
				t.Errorf("wrong key %q %v", key, err)
			}
		}()
	}
	group.Wait()
	key, err := api.chatKey(t.Context(), "B", 2, 7)
	if err != nil || key != "test-Bearer B" || hits.Load() != 2 {
		t.Fatalf("scope or coalescing failure: %s %d %v", key, hits.Load(), err)
	}
	api.invalidateChatKey(1, 7)
	if _, err = api.chatKey(t.Context(), "A", 1, 7); err != nil || hits.Load() != 3 {
		t.Fatalf("revoked cache was reused: %v", err)
	}
}
