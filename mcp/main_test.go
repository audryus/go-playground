package main

// How these tests are organized
//
//  1. Unit tests: call the handler functions (greet, add, explain, readAbout)
//     directly, like any Go function. No MCP protocol involved. Fast and
//     easy to read, but they don't prove the server is wired correctly.
//
//  2. Protocol tests: connect a real MCP client to the real server through an
//     IN-MEMORY transport (a pair of connected pipes, no network, no process).
//     Every call goes through the full JSON-RPC encode → send → decode path,
//     so these show what a real client would see.
//
//  3. Transport tests: run the same client against the server over the two
//     real transports, Streamable HTTP (httptest server) and stdio (a child
//     process). These prove main.go's transport setup works.
//
// Run them with:
//
//	go test ./mcp -v
//	go test ./mcp -v -run TestTool   # only tests whose name starts with TestTool

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ---------------------------------------------------------------------------
// TestMain + stdio helper
// ---------------------------------------------------------------------------

// stdioServerEnv is an environment variable used by TestStdioTransport.
//
// To test stdio we need a child process that is an MCP server. The trick:
// the test re-runs ITS OWN test binary (os.Args[0]) with this variable set.
// TestMain sees it and, instead of running the tests, becomes the stdio
// server. This is a common Go pattern (the os/exec package tests do it too).
const stdioServerEnv = "MCP_TEST_RUN_STDIO_SERVER"

// TestMain runs before any test in this package.
func TestMain(m *testing.M) {
	if os.Getenv(stdioServerEnv) == "1" {
		// We are the child process: act as the MCP server, then exit.
		if err := runStdioServer(context.Background()); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	// Normal case: run the tests.
	os.Exit(m.Run())
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// connectInMemory starts our server and a client, joined by in-memory
// transports, and returns the client's session. The session is closed
// automatically when the test ends (t.Cleanup).
func connectInMemory(t *testing.T) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()

	// Two connected ends: whatever one writes, the other reads.
	serverTransport, clientTransport := mcp.NewInMemoryTransports()

	// The server must be connected first so it is listening when the client
	// sends "initialize".
	serverSession, err := newServer().Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}

	t.Cleanup(func() {
		clientSession.Close()
		serverSession.Wait() // wait for the server side to finish cleanly
	})
	return clientSession
}

// decodeText takes the first TextContent of a tool result and JSON-decodes it
// into v. Our typed tools put their output struct there as JSON.
func decodeText(t *testing.T, result *mcp.CallToolResult, v any) {
	t.Helper()
	text := firstText(result.Content)
	if text == "" {
		t.Fatalf("result has no text content: %#v", result.Content)
	}
	if err := json.Unmarshal([]byte(text), v); err != nil {
		t.Fatalf("decode %q: %v", text, err)
	}
}

// ---------------------------------------------------------------------------
// 1. Unit tests: handlers called directly
// ---------------------------------------------------------------------------

// TestGreetHandler is a "table-driven" test: each row is one scenario, and
// the loop runs each row as its own sub-test (t.Run), so `go test -v` shows
// one line per scenario.
func TestGreetHandler(t *testing.T) {
	tests := []struct {
		name        string // scenario name shown in test output
		input       string
		wantMessage string
		wantErr     bool
	}{
		{name: "simple name", input: "Ana", wantMessage: "Olá, Ana!"},
		{name: "surrounding spaces are trimmed", input: "  Bruno  ", wantMessage: "Olá, Bruno!"},
		{name: "empty name is rejected", input: "", wantErr: true},
		{name: "only spaces is rejected", input: "   ", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, out, err := greet(context.Background(), nil, greetInput{Name: tt.input})

			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got output %+v", out)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if out.Message != tt.wantMessage {
				t.Errorf("message = %q, want %q", out.Message, tt.wantMessage)
			}
		})
	}
}

func TestAddHandler(t *testing.T) {
	tests := []struct {
		name string
		a, b float64
		want float64
	}{
		{name: "positive numbers", a: 2, b: 3, want: 5},
		{name: "negative numbers", a: -2, b: -3, want: -5},
		{name: "decimals", a: 0.5, b: 0.25, want: 0.75},
		{name: "zeros", a: 0, b: 0, want: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, out, err := add(context.Background(), nil, addInput{A: tt.a, B: tt.b})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if out.Sum != tt.want {
				t.Errorf("sum = %v, want %v", out.Sum, tt.want)
			}
		})
	}
}

func TestExplainHandler(t *testing.T) {
	t.Run("builds a user message with the topic", func(t *testing.T) {
		// Handlers receive a request struct; we build a minimal one by hand.
		req := &mcp.GetPromptRequest{Params: &mcp.GetPromptParams{
			Name:      "explain",
			Arguments: map[string]string{"topic": "goroutines"},
		}}

		res, err := explain(context.Background(), req)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(res.Messages) != 1 {
			t.Fatalf("got %d messages, want 1", len(res.Messages))
		}
		msg := res.Messages[0]
		if msg.Role != "user" {
			t.Errorf("role = %q, want %q", msg.Role, "user")
		}
		text := msg.Content.(*mcp.TextContent).Text
		if want := "Explique o tópico de forma simples: goroutines"; text != want {
			t.Errorf("text = %q, want %q", text, want)
		}
	})

	t.Run("missing topic is rejected", func(t *testing.T) {
		req := &mcp.GetPromptRequest{Params: &mcp.GetPromptParams{Name: "explain"}}
		if _, err := explain(context.Background(), req); err == nil {
			t.Fatal("expected an error for missing topic")
		}
	})
}

func TestReadAboutHandler(t *testing.T) {
	req := &mcp.ReadResourceRequest{Params: &mcp.ReadResourceParams{URI: "demo://about"}}

	res, err := readAbout(context.Background(), req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(res.Contents) != 1 {
		t.Fatalf("got %d contents, want 1", len(res.Contents))
	}
	c := res.Contents[0]
	if c.URI != "demo://about" || c.MIMEType != "text/plain" || c.Text == "" {
		t.Errorf("unexpected content: %+v", c)
	}
}

// ---------------------------------------------------------------------------
// 2. Protocol tests: real client ↔ real server over in-memory transport
// ---------------------------------------------------------------------------

// TestServerInfo checks the "initialize" handshake: after connecting, the
// client knows the server's name and version.
func TestServerInfo(t *testing.T) {
	session := connectInMemory(t)

	info := session.InitializeResult().ServerInfo
	if info.Name != "go-playground-example" || info.Version != "1.0.0" {
		t.Errorf("server info = %+v", info)
	}
}

// TestToolsList checks "tools/list": both tools are advertised, and the
// input schema generated from greetInput marks "name" as required.
func TestToolsList(t *testing.T) {
	session := connectInMemory(t)

	res, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}

	byName := map[string]*mcp.Tool{}
	for _, tool := range res.Tools {
		byName[tool.Name] = tool
	}
	for _, want := range []string{"greet", "add"} {
		if byName[want] == nil {
			t.Errorf("tool %q not listed; got %v", want, byName)
		}
	}

	// On the client side InputSchema arrives as generic JSON. Re-encode it so
	// we can inspect it as a map. (Printing it is a great way to learn what
	// the SDK generated: t.Logf shows it with `go test -v`.)
	raw, _ := json.Marshal(byName["greet"].InputSchema)
	t.Logf("greet input schema: %s", raw)
	var schema struct {
		Required []string `json:"required"`
	}
	json.Unmarshal(raw, &schema)
	if len(schema.Required) != 1 || schema.Required[0] != "name" {
		t.Errorf("required = %v, want [name]", schema.Required)
	}
}

// TestToolCallGreet covers the scenarios of calling "greet" over the wire.
// Note the three different kinds of outcome:
//   - success:               err == nil, IsError == false
//   - tool failure:          err == nil, IsError == true  (handler returned an error)
//   - invalid arguments:     err == nil, IsError == true  (SDK schema validation)
func TestToolCallGreet(t *testing.T) {
	session := connectInMemory(t)
	ctx := context.Background()

	t.Run("success", func(t *testing.T) {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name:      "greet",
			Arguments: map[string]any{"name": "Ana"},
		})
		if err != nil {
			t.Fatalf("call: %v", err)
		}
		if res.IsError {
			t.Fatalf("unexpected tool error: %s", firstText(res.Content))
		}

		var out greetOutput
		decodeText(t, res, &out)
		if out.Message != "Olá, Ana!" {
			t.Errorf("message = %q", out.Message)
		}
		// The same data also arrives as structuredContent.
		if res.StructuredContent == nil {
			t.Error("expected structuredContent to be set")
		}
	})

	t.Run("empty name: handler error becomes IsError result", func(t *testing.T) {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name:      "greet",
			Arguments: map[string]any{"name": "  "},
		})
		// Key MCP idea: the CALL succeeded (err == nil)...
		if err != nil {
			t.Fatalf("tool errors should not be protocol errors, got: %v", err)
		}
		// ...but the RESULT says the tool failed, with a readable message.
		if !res.IsError {
			t.Fatal("expected IsError = true")
		}
		if msg := firstText(res.Content); !strings.Contains(msg, "name is required") {
			t.Errorf("error text = %q", msg)
		}
	})

	t.Run("missing name argument: rejected by schema validation", func(t *testing.T) {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name:      "greet",
			Arguments: map[string]any{}, // no "name" at all
		})
		if err != nil {
			t.Fatalf("call: %v", err)
		}
		if !res.IsError {
			t.Fatal("expected IsError = true")
		}
		// Our handler never ran: the message comes from the SDK's validator.
		t.Logf("validation message: %s", firstText(res.Content))
	})

	t.Run("wrong argument type: rejected by schema validation", func(t *testing.T) {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name:      "greet",
			Arguments: map[string]any{"name": 42}, // number instead of string
		})
		if err != nil {
			t.Fatalf("call: %v", err)
		}
		if !res.IsError {
			t.Fatal("expected IsError = true")
		}
	})
}

func TestToolCallAdd(t *testing.T) {
	session := connectInMemory(t)

	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "add",
		Arguments: map[string]any{"a": 1.5, "b": 2},
	})
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	if res.IsError {
		t.Fatalf("unexpected tool error: %s", firstText(res.Content))
	}

	var out addOutput
	decodeText(t, res, &out)
	if out.Sum != 3.5 {
		t.Errorf("sum = %v, want 3.5", out.Sum)
	}
}

// TestToolCallUnknown: calling a tool that doesn't exist IS a protocol
// error (err != nil), unlike a tool that exists and fails.
func TestToolCallUnknown(t *testing.T) {
	session := connectInMemory(t)

	_, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "does-not-exist"})
	if err == nil {
		t.Fatal("expected an error for unknown tool")
	}
	t.Logf("error: %v", err)
}

func TestResources(t *testing.T) {
	session := connectInMemory(t)
	ctx := context.Background()

	t.Run("list shows demo://about", func(t *testing.T) {
		res, err := session.ListResources(ctx, nil)
		if err != nil {
			t.Fatalf("list resources: %v", err)
		}
		if len(res.Resources) != 1 || res.Resources[0].URI != "demo://about" {
			t.Errorf("resources = %+v", res.Resources)
		}
	})

	t.Run("read demo://about", func(t *testing.T) {
		res, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: "demo://about"})
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if got := res.Contents[0].Text; !strings.Contains(got, "MCP") {
			t.Errorf("text = %q", got)
		}
	})

	t.Run("read unknown URI is a protocol error", func(t *testing.T) {
		_, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: "demo://nope"})
		if err == nil {
			t.Fatal("expected an error for unknown resource")
		}
		t.Logf("error: %v", err)
	})
}

func TestPrompts(t *testing.T) {
	session := connectInMemory(t)
	ctx := context.Background()

	t.Run("list shows explain with a required topic", func(t *testing.T) {
		res, err := session.ListPrompts(ctx, nil)
		if err != nil {
			t.Fatalf("list prompts: %v", err)
		}
		if len(res.Prompts) != 1 || res.Prompts[0].Name != "explain" {
			t.Fatalf("prompts = %+v", res.Prompts)
		}
		args := res.Prompts[0].Arguments
		if len(args) != 1 || args[0].Name != "topic" || !args[0].Required {
			t.Errorf("arguments = %+v", args)
		}
	})

	t.Run("get with topic", func(t *testing.T) {
		res, err := session.GetPrompt(ctx, &mcp.GetPromptParams{
			Name:      "explain",
			Arguments: map[string]string{"topic": "channels"},
		})
		if err != nil {
			t.Fatalf("get prompt: %v", err)
		}
		text := res.Messages[0].Content.(*mcp.TextContent).Text
		if !strings.HasSuffix(text, "channels") {
			t.Errorf("text = %q", text)
		}
	})

	// Unlike tools, a prompt handler error comes back as err != nil.
	t.Run("get without topic is an error", func(t *testing.T) {
		_, err := session.GetPrompt(ctx, &mcp.GetPromptParams{Name: "explain"})
		if err == nil {
			t.Fatal("expected an error for missing topic")
		}
		t.Logf("error: %v", err)
	})

	t.Run("get unknown prompt is an error", func(t *testing.T) {
		_, err := session.GetPrompt(ctx, &mcp.GetPromptParams{Name: "nope"})
		if err == nil {
			t.Fatal("expected an error for unknown prompt")
		}
	})
}

// ---------------------------------------------------------------------------
// 3. Transport tests: the full runClient flow over each transport
// ---------------------------------------------------------------------------

// checkClientOutput verifies the text runClient prints.
func checkClientOutput(t *testing.T, out string) {
	t.Helper()
	for _, want := range []string{
		"- greet: Return a greeting for a name",
		"- add: Add two numbers",
		`Resultado da tool: {"message":"Olá, MCP!"}`,
		"Resource: Este servidor demonstra tools, resources e prompts do MCP.",
		"Prompt: Explique o tópico de forma simples: MCP",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q\nfull output:\n%s", want, out)
		}
	}
}

// TestRunClientInMemory runs main.go's client against the server with no
// network or process involved.
func TestRunClientInMemory(t *testing.T) {
	ctx := context.Background()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()

	serverSession, err := newServer().Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}

	var out bytes.Buffer
	if err := runClient(ctx, clientTransport, &out); err != nil {
		t.Fatalf("runClient: %v", err)
	}
	serverSession.Wait()

	checkClientOutput(t, out.String())
}

// TestStreamableHTTPTransport starts the real HTTP handler on a random free
// port (httptest.NewServer) and points the client at it.
func TestStreamableHTTPTransport(t *testing.T) {
	httpServer := httptest.NewServer(newHTTPHandler())
	defer httpServer.Close()

	var out bytes.Buffer
	err := runClient(context.Background(),
		&mcp.StreamableClientTransport{Endpoint: httpServer.URL}, &out)
	if err != nil {
		t.Fatalf("runClient over HTTP: %v", err)
	}
	checkClientOutput(t, out.String())
}

// TestStdioTransport starts a child process speaking MCP on stdin/stdout,
// exactly like `-mode client-stdio` does. The child is this test binary
// with stdioServerEnv set (see TestMain).
func TestStdioTransport(t *testing.T) {
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), stdioServerEnv+"=1")

	var out bytes.Buffer
	if err := runClient(context.Background(), &mcp.CommandTransport{Command: cmd}, &out); err != nil {
		t.Fatalf("runClient over stdio: %v", err)
	}
	checkClientOutput(t, out.String())
}
