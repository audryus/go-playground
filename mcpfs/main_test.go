package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// connect runs the server over an in-memory transport: no process, no FUSE.
func connect(t *testing.T) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	serverT, clientT := mcp.NewInMemoryTransports()
	ss, err := newServer().Connect(ctx, serverT, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func TestServerTools(t *testing.T) {
	cs := connect(t)
	ctx := context.Background()

	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "add", Arguments: map[string]any{"a": 2, "b": 3}})
	if err != nil || res.IsError {
		t.Fatalf("add: %v %+v", err, res)
	}
	if got := res.StructuredContent.(map[string]any)["sum"]; got != 5.0 {
		t.Errorf("sum = %v, want 5", got)
	}

	res, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "divide", Arguments: map[string]any{"a": 1, "b": 0}})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError {
		t.Error("divide by zero: want IsError")
	}

	res, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "word_count", Arguments: map[string]any{"text": "a b\nc"}})
	if err != nil || res.IsError {
		t.Fatalf("word_count: %v %+v", err, res)
	}
	got := res.StructuredContent.(map[string]any)
	if got["words"] != 3.0 || got["lines"] != 2.0 {
		t.Errorf("word_count = %v, want 3 words, 2 lines", got)
	}
}

func TestServerResources(t *testing.T) {
	cs := connect(t)
	ctx := context.Background()

	list, err := cs.ListResources(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Resources) != len(notes) {
		t.Errorf("listed %d resources, want %d", len(list.Resources), len(notes))
	}

	res, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: "shout://hey"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Contents[0].Text != "HEY!\n" {
		t.Errorf("shout = %q", res.Contents[0].Text)
	}

	if _, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: "notes://nope"}); err == nil {
		t.Error("unknown note: want error")
	}
}

// TestFUSEMount mounts the real server with mcpfs and runs explore on it.
// It needs the mcpfs-fusefs binary: MCPFS_FUSEFS=/path/to/mcpfs-fusefs
// (./mcpfs/run.sh test sets it).
func TestFUSEMount(t *testing.T) {
	fusefs := os.Getenv("MCPFS_FUSEFS")
	if fusefs == "" {
		t.Skip("set MCPFS_FUSEFS to the mcpfs-fusefs binary to run")
	}

	dir := t.TempDir()
	server := filepath.Join(dir, "server")
	if out, err := exec.Command("go", "build", "-o", server, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	mount := filepath.Join(dir, "mnt")
	if err := os.Mkdir(mount, 0o755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(fusefs, "mount", "stdio://", mount, "--resource", "shout://hello", "--", server, "-mode", "server")
	var logs bytes.Buffer
	cmd.Stderr = &logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		exec.Command("fusermount3", "-u", "--", mount).Run()
		cmd.Wait()
	})

	// The mount is ready once the mcpfs root (with its tools dir) is visible.
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(mount, "tools")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("mount not ready; mcpfs logs:\n%s", logs.String())
		}
		time.Sleep(100 * time.Millisecond)
	}

	var out bytes.Buffer
	if err := explore(mount, &out); err != nil {
		t.Fatalf("explore: %v\n%s", err, out.String())
	}
	for _, want := range []string{"- add", "uri=notes://go/channels.md", "uri=shout://hello", `{"sum":42}`, "exit status 1"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("explore output missing %q:\n%s", want, out.String())
		}
	}

	data, err := os.ReadFile(filepath.Join(mount, "resources", "shout", "hello"))
	if err != nil || string(data) != "HELLO!\n" {
		t.Errorf("shout file = %q, %v", data, err)
	}
}
