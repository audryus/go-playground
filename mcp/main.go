// Package main demonstrates MCP servers and clients using the official Go SDK
// (github.com/modelcontextprotocol/go-sdk).
//
// # What is MCP?
//
// MCP (Model Context Protocol) is a protocol that lets an AI application (the
// "client", e.g. Claude Code, an IDE, a chat app) talk to a program that offers
// capabilities (the "server"). A server can offer three kinds of things:
//
//   - Tools:     actions the client can ask the server to run ("add 2 + 3").
//   - Resources: data the client can read, identified by a URI ("demo://about").
//   - Prompts:   reusable message templates with arguments ("explain <topic>").
//
// # How do the messages travel?
//
// Every MCP message is a JSON-RPC 2.0 message, for example:
//
//	{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"add","arguments":{"a":1,"b":2}}}
//
// A "transport" is the pipe those JSON messages travel through. The standard
// transports are:
//
//   - stdio:           the client starts the server as a child process and
//     writes to its stdin / reads from its stdout. This is what "CLI" MCP
//     servers are: it describes how the server is launched, not a different
//     protocol.
//   - Streamable HTTP: the server listens on an HTTP endpoint (here /mcp) and
//     the client POSTs JSON-RPC messages to it.
//
// HTTP+SSE is the legacy transport from an older MCP specification. REST APIs
// can be wrapped by MCP tools or resources, but REST itself is not an MCP
// transport.
//
// # The lifecycle of a session
//
//  1. The client connects and sends "initialize" (who am I, which protocol
//     version I speak). The server answers with its own name and capabilities.
//  2. The client sends "notifications/initialized". The session is ready.
//  3. The client calls things: "tools/list", "tools/call", "resources/read",
//     "prompts/get", ...
//  4. Either side closes the session.
//
// The SDK does steps 1, 2 and 4 for us inside client.Connect / session.Close.
//
// # Examples
//
//	go run ./mcp -mode server-stdio   # a server that waits for JSON on stdin
//	go run ./mcp -mode client-stdio   # a client that starts the server above as a child process
//	go run ./mcp -mode server-http    # a server on http://127.0.0.1:8080/mcp
//	go run ./mcp -mode client-http    # a client that talks to the HTTP server (start it first)
//
// Tests live in main_test.go: go test ./mcp -v
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ---------------------------------------------------------------------------
// Tool input/output types
//
// With the Go SDK you describe a tool's input and output as plain Go structs.
// mcp.AddTool reads these structs (via reflection) and generates a JSON Schema
// for them. That schema is sent to the client in "tools/list", so the client
// (or the LLM behind it) knows which arguments the tool accepts.
//
//   - The `json` tag is the field name on the wire.
//   - The `jsonschema` tag becomes the field's "description" in the schema.
//   - A field WITHOUT `omitempty` is marked as "required" in the schema. If the
//     client omits it, the SDK rejects the call before our handler even runs.
// ---------------------------------------------------------------------------

// greetInput is what the client must send when calling the "greet" tool:
//
//	{"name": "Ana"}
type greetInput struct {
	Name string `json:"name" jsonschema:"name to greet"`
}

// greetOutput is what the "greet" tool returns. The SDK sends it twice:
// as "structuredContent" (a JSON object) and, for older clients, as a text
// block containing the same JSON.
type greetOutput struct {
	Message string `json:"message"`
}

// addInput: {"a": 1, "b": 2}
type addInput struct {
	A float64 `json:"a" jsonschema:"first number"`
	B float64 `json:"b" jsonschema:"second number"`
}

// addOutput: {"sum": 3}
type addOutput struct {
	Sum float64 `json:"sum"`
}

func main() {
	mode := flag.String("mode", "server-stdio", "server-stdio, client-stdio, server-http, or client-http")
	addr := flag.String("addr", "127.0.0.1:8080", "address for the Streamable HTTP server")
	endpoint := flag.String("endpoint", "http://127.0.0.1:8080/mcp", "Streamable HTTP endpoint for the client")
	flag.Parse()

	ctx := context.Background()

	var err error
	switch *mode {
	case "server-stdio":
		err = runStdioServer(ctx)
	case "client-stdio":
		// CommandTransport starts a child process and uses its stdin/stdout
		// as the transport. Here the child is this same binary (os.Args[0])
		// running in server-stdio mode. A real client (e.g. Claude Code) does
		// exactly this with whatever command you put in its MCP config.
		err = runClient(ctx, &mcp.CommandTransport{
			Command: exec.Command(os.Args[0], "-mode=server-stdio"),
		}, os.Stdout)
	case "server-http":
		err = runHTTPServer(*addr)
	case "client-http":
		// StreamableClientTransport sends each JSON-RPC message as an HTTP
		// POST to the endpoint. The server must already be running.
		err = runClient(ctx, &mcp.StreamableClientTransport{Endpoint: *endpoint}, os.Stdout)
	default:
		err = fmt.Errorf("unknown mode %q", *mode)
	}
	if err != nil {
		log.Printf("MCP example failed: %v", err)
		os.Exit(1)
	}
}

// ---------------------------------------------------------------------------
// Server side
// ---------------------------------------------------------------------------

// newServer builds the MCP server and registers everything it offers.
// It does not open any connection: the same *mcp.Server can be attached to a
// stdio transport, an HTTP handler, or an in-memory transport (used by tests).
func newServer() *mcp.Server {
	// Implementation is the server's "name card", sent to the client during
	// "initialize". The second argument (options) is nil = defaults.
	server := mcp.NewServer(&mcp.Implementation{
		Name:    "go-playground-example",
		Version: "1.0.0",
	}, nil)

	// Tools are actions the client can ask the server to perform.
	//
	// mcp.AddTool is generic: it infers the input type (greetInput) and output
	// type (greetOutput) from the handler's signature, generates the JSON
	// Schemas, and wraps the handler so that:
	//   1. incoming JSON arguments are validated against the input schema,
	//   2. then decoded into greetInput,
	//   3. our handler runs,
	//   4. the greetOutput we return is encoded back to JSON for the client.
	mcp.AddTool(server, &mcp.Tool{
		Name:        "greet",
		Description: "Return a greeting for a name",
	}, greet)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "add",
		Description: "Add two numbers",
	}, add)

	// Resources expose data for the client to read. The client finds them
	// with "resources/list" and reads one with "resources/read" + its URI.
	// The URI scheme ("demo://") is ours to choose.
	server.AddResource(&mcp.Resource{
		URI:         "demo://about",
		Name:        "about",
		Description: "A short description of this MCP example",
		MIMEType:    "text/plain",
	}, readAbout)

	// Prompts provide reusable, parameterized message templates. The client
	// asks for one with "prompts/get" + arguments, and receives ready-made
	// chat messages it can send to an LLM.
	server.AddPrompt(&mcp.Prompt{
		Name:        "explain",
		Description: "Ask for an explanation of a topic",
		Arguments: []*mcp.PromptArgument{
			{Name: "topic", Description: "Topic to explain", Required: true},
		},
	}, explain)

	return server
}

// greet is the handler for the "greet" tool.
//
// The signature is the one mcp.AddTool expects:
//
//	func(ctx, *CallToolRequest, In) (*CallToolResult, Out, error)
//
//   - Returning a nil *CallToolResult is fine: the SDK builds one for us from Out.
//   - Returning an error does NOT break the connection. The SDK turns it into
//     a normal result with IsError=true and the error text as content. That is
//     what the MCP spec wants: tool failures are reported to the model so it
//     can react (e.g. retry with a name), they are not protocol failures.
func greet(_ context.Context, _ *mcp.CallToolRequest, input greetInput) (*mcp.CallToolResult, greetOutput, error) {
	// The schema only guarantees that "name" is present and is a string.
	// It can still be "" or "   ", so business rules are checked here.
	name := strings.TrimSpace(input.Name)
	if name == "" {
		return nil, greetOutput{}, errors.New("name is required")
	}
	return nil, greetOutput{Message: "Olá, " + name + "!"}, nil
}

// add is the handler for the "add" tool. It cannot fail, so it never returns
// an error.
func add(_ context.Context, _ *mcp.CallToolRequest, input addInput) (*mcp.CallToolResult, addOutput, error) {
	return nil, addOutput{Sum: input.A + input.B}, nil
}

// readAbout is the handler for the "demo://about" resource.
//
// Unlike tools, resource handlers build the full result themselves. A result
// can contain several ResourceContents (e.g. a folder with many files); here
// there is just one, with plain text.
func readAbout(_ context.Context, request *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	return &mcp.ReadResourceResult{
		Contents: []*mcp.ResourceContents{
			{
				URI:      request.Params.URI, // echo back which resource this is
				MIMEType: "text/plain",
				Text:     "Este servidor demonstra tools, resources e prompts do MCP.",
			},
		},
	}, nil
}

// explain is the handler for the "explain" prompt.
//
// Prompt arguments always arrive as map[string]string (no schema/struct like
// tools). The result is a list of chat messages, each with a role ("user" or
// "assistant") and content.
//
// Returning an error here DOES become a JSON-RPC error for the client
// (session.GetPrompt returns err), unlike tool errors.
func explain(_ context.Context, request *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
	topic := request.Params.Arguments["topic"]
	if strings.TrimSpace(topic) == "" {
		return nil, errors.New("argument topic is required")
	}
	return &mcp.GetPromptResult{
		Description: "Prompt de explicação",
		Messages: []*mcp.PromptMessage{
			{
				Role:    "user",
				Content: &mcp.TextContent{Text: "Explique o tópico de forma simples: " + topic},
			},
		},
	}, nil
}

// runStdioServer serves MCP over this process's stdin/stdout.
// It blocks until the client closes stdin (or ctx is cancelled).
func runStdioServer(ctx context.Context) error {
	server := newServer()
	// IMPORTANT: stdout is reserved for MCP JSON-RPC messages. A stray
	// fmt.Println here would corrupt the stream and break the client.
	// The log package writes to stderr, so logging is safe.
	return server.Run(ctx, &mcp.StdioTransport{})
}

// newHTTPHandler returns an http.Handler that speaks Streamable HTTP MCP.
// It is separated from runHTTPServer so tests can mount it on httptest.Server.
func newHTTPHandler() http.Handler {
	server := newServer()
	// The callback chooses which *mcp.Server handles each incoming HTTP
	// request. You could pick different servers per user/path; here every
	// request goes to the same one. Each client still gets its own session
	// (tracked by the "Mcp-Session-Id" HTTP header).
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return server
	}, nil)
}

// runHTTPServer serves MCP at http://<addr>/mcp. It blocks forever.
func runHTTPServer(addr string) error {
	mux := http.NewServeMux()
	mux.Handle("/mcp", newHTTPHandler())

	log.Printf("MCP Streamable HTTP listening on http://%s/mcp", addr)
	log.Printf("For local learning only; configure authentication before exposing it beyond localhost.")
	return http.ListenAndServe(addr, mux)
}

// ---------------------------------------------------------------------------
// Client side
// ---------------------------------------------------------------------------

// runClient connects to a server through the given transport and exercises
// each feature once: list tools, call a tool, read a resource, get a prompt.
// Output goes to out (os.Stdout in main, a buffer in tests).
//
// Note: the client code is the same no matter the transport. That is the
// point of the transport abstraction.
func runClient(ctx context.Context, transport mcp.Transport, out io.Writer) error {
	client := mcp.NewClient(&mcp.Implementation{
		Name:    "go-playground-client",
		Version: "1.0.0",
	}, nil)

	// Connect opens the transport (for CommandTransport: starts the child
	// process) and performs the "initialize" handshake.
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer session.Close()

	// "tools/list": ask which tools exist (and their input schemas).
	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		return fmt.Errorf("list tools: %w", err)
	}
	fmt.Fprintln(out, "Tools disponíveis:")
	for _, tool := range tools.Tools {
		fmt.Fprintf(out, "- %s: %s\n", tool.Name, tool.Description)
	}

	// "tools/call": run the greet tool. Arguments can be any value that
	// marshals to a JSON object (a map or a struct).
	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "greet",
		Arguments: map[string]any{"name": "MCP"},
	})
	if err != nil {
		// err != nil means a protocol-level failure (unknown tool, broken
		// connection...). A failing tool does NOT end up here; see IsError.
		return fmt.Errorf("call greet: %w", err)
	}
	if result.IsError {
		// The tool ran but reported a failure; the message is in Content.
		return fmt.Errorf("greet tool failed: %s", firstText(result.Content))
	}
	// Content is a list of blocks (text, image, audio...). Our typed tool
	// produced one TextContent containing the JSON of greetOutput.
	fmt.Fprintf(out, "\nResultado da tool: %s\n", firstText(result.Content))

	// "resources/read": fetch the resource by its URI.
	resource, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: "demo://about"})
	if err != nil {
		return fmt.Errorf("read resource: %w", err)
	}
	if len(resource.Contents) == 0 {
		return errors.New("read resource: no contents returned")
	}
	fmt.Fprintf(out, "\nResource: %s\n", resource.Contents[0].Text)

	// "prompts/get": fill the "explain" template with topic=MCP.
	prompt, err := session.GetPrompt(ctx, &mcp.GetPromptParams{
		Name:      "explain",
		Arguments: map[string]string{"topic": "MCP"},
	})
	if err != nil {
		return fmt.Errorf("get prompt: %w", err)
	}
	if len(prompt.Messages) == 0 {
		return errors.New("get prompt: no messages returned")
	}
	// Content is an interface (mcp.Content); use the "comma ok" type
	// assertion so an unexpected content type doesn't panic.
	text, ok := prompt.Messages[0].Content.(*mcp.TextContent)
	if !ok {
		return fmt.Errorf("get prompt: unexpected content type %T", prompt.Messages[0].Content)
	}
	fmt.Fprintf(out, "Prompt: %s\n", text.Text)
	return nil
}

// firstText returns the text of the first TextContent block, or "" if none.
func firstText(contents []mcp.Content) string {
	for _, content := range contents {
		if text, ok := content.(*mcp.TextContent); ok {
			return text.Text
		}
	}
	return ""
}
