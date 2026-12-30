package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"capscope/internal/auth"
	"capscope/internal/store"
)

// Exercise the actual command with an open WAL and a session from a different
// process. Any log line on stdout breaks the one-message-per-line contract.
func TestMCPStdio(t *testing.T) {
	if os.Getenv("CAPSCOPE_TEST_STDIO_CHILD") == "1" {
		os.Args = []string{"capscope", "mcp"}
		main()
		os.Exit(0)
	}

	path := t.TempDir() + "/stdio.db"
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if _, err := st.InsertSnapshot(store.Snapshot{
		TS: 500000, App: "shop", ContainerID: "shop1", ExitCode: 137, Kind: "oom", OOMKilled: true,
	}); err != nil {
		t.Fatal(err)
	}
	manager := auth.NewPersistentSessionManager(path+".sessions", slog.Default())
	token, err := manager.CreateSession(1, "operator", auth.RoleAdmin)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMCPStdio$")
	cmd.Env = append(os.Environ(), "CAPSCOPE_TEST_STDIO_CHILD=1", "DB_PATH="+path, "CAPSCOPE_MCP_TOKEN="+token)
	cmd.Stdin = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":2,"method":"tools/list"}
{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"replay_incident","arguments":{"id":1}}}
`)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.Output()
	if err != nil {
		t.Fatalf("stdio command: %v, %s", err, stderr.String())
	}
	lines := bytes.Split(bytes.TrimSpace(stdout), []byte("\n"))
	if len(lines) != 3 || bytes.Contains(stdout, []byte(token)) || strings.Contains(stderr.String(), token) {
		t.Fatal("unexpected stdio framing or session token disclosure")
	}
	for i, line := range lines {
		var reply struct {
			ID     int
			Result json.RawMessage
		}
		if json.Unmarshal(line, &reply) != nil || reply.ID != i+1 || reply.Result == nil {
			t.Fatalf("invalid reply %d", i+1)
		}
	}
	if !bytes.Contains(lines[1], []byte("replay_incident")) || !bytes.Contains(lines[2], []byte(`\"code\":\"oom\"`)) {
		t.Fatal("expected incident tool and observed OOM")
	}
}
