// Package main shows openai/mcpfs (https://github.com/openai/mcpfs) used with
// an MCP server written in Go.
//
// # What is mcpfs?
//
// mcpfs is an MCP *client* written in Rust. It does not give you an API: it
// gives you a filesystem. It connects to an MCP server and mounts what the
// server offers as a read-only FUSE filesystem:
//
//	<mount>/
//	├── search                       executable: local substring search over the catalog
//	├── resources/<scheme>/<path>    one file per resource ("notes://go/x.md" -> resources/notes/go/x.md)
//	├── skills/...                   MCP Skills extension (not used here)
//	└── tools/<name>                 one executable Bash script per tool
//
// So after mounting, "MCP" becomes plain Unix:
//
//	cat  <mount>/resources/notes/go/channels.md   -> resources/read
//	<mount>/tools/add --a 2 --b 3                  -> tools/call
//	<mount>/tools/add --help                       -> the tool's description + JSON Schemas
//	ls   <mount>/tools                              -> tools/list
//
// Prompts have no filesystem mapping, so this server doesn't register any.
//
// Compare with ../mcp: there we wrote both sides with the Go SDK. Here we only
// write the server; mcpfs is the client, and the "client code" is cat, ls and
// exec. The explore mode below proves the point: it is a Go program that uses
// an MCP server without importing any MCP library, only os, os/exec and xattrs.
//
// # Modes
//
//	go run ./mcpfs -mode server               # stdio MCP server (mcpfs starts this itself)
//	go run ./mcpfs -mode explore -mount DIR   # walk an existing mount using only file ops
//
// The whole thing (build, mount, demo, unmount) is in run.sh:
//
//	./mcpfs/run.sh
//
// Tests: go test ./mcpfs -v (the FUSE test runs only if MCPFS_FUSEFS is set; run.sh sets it).
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/sys/unix"
)

func main() {
	mode := flag.String("mode", "server", "server or explore")
	mount := flag.String("mount", "", "mcpfs mount point (explore mode)")
	flag.Parse()

	var err error
	switch *mode {
	case "server":
		// stdout belongs to JSON-RPC. Only log (stderr) from here on.
		err = newServer().Run(context.Background(), &mcp.StdioTransport{})
	case "explore":
		if *mount == "" {
			err = errors.New("-mount is required")
			break
		}
		err = explore(*mount, os.Stdout)
	default:
		err = fmt.Errorf("unknown mode %q", *mode)
	}
	if err != nil {
		log.Printf("mcpfs example failed: %v", err)
		os.Exit(1)
	}
}

// ---------------------------------------------------------------------------
// Server side: an ordinary Go SDK server. Nothing here knows about mcpfs.
// ---------------------------------------------------------------------------

// notes are served as resources. The URI shape decides the file path in the
// mount: mcpfs takes "<scheme>://<rest>" and creates resources/<scheme>/<rest>.
var notes = map[string]string{
	"notes://go/goroutines.md": "# Goroutines\n\nA goroutine is a function running concurrently, started with `go f()`.\nThey are cheap (a few KB of stack) and scheduled by the Go runtime.\n",
	"notes://go/channels.md":   "# Channels\n\nChannels connect goroutines: `ch <- v` sends, `v := <-ch` receives.\nAn unbuffered channel blocks until both sides are ready.\n",
	"notes://mcp/mcpfs.md":     "# mcpfs\n\nmcpfs mounts an MCP server as a filesystem: resources are files, tools are executables.\n",
}

type addInput struct {
	A float64 `json:"a" jsonschema:"first number"`
	B float64 `json:"b" jsonschema:"second number"`
}

type addOutput struct {
	Sum float64 `json:"sum"`
}

type divideInput struct {
	A float64 `json:"a" jsonschema:"dividend"`
	B float64 `json:"b" jsonschema:"divisor, must not be zero"`
}

type divideOutput struct {
	Quotient float64 `json:"quotient"`
}

type wordCountInput struct {
	Text string `json:"text" jsonschema:"text to count words in"`
}

type wordCountOutput struct {
	Words int `json:"words"`
	Lines int `json:"lines"`
}

func newServer() *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{Name: "go-playground-mcpfs", Version: "1.0.0"}, nil)

	// Each tool becomes <mount>/tools/<name>. The name, description and the
	// generated JSON Schemas show up as comments in that script and in --help.
	mcp.AddTool(server, &mcp.Tool{Name: "add", Description: "Add two numbers"}, add)
	mcp.AddTool(server, &mcp.Tool{Name: "divide", Description: "Divide a by b (fails when b is 0)"}, divide)
	mcp.AddTool(server, &mcp.Tool{Name: "word_count", Description: "Count words and lines in a text"}, wordCount)

	for uri := range notes {
		server.AddResource(&mcp.Resource{
			URI:      uri,
			Name:     filepath.Base(uri),
			MIMEType: "text/markdown",
		}, readNote)
	}

	// A resource template is a family of URIs; it isn't listed as concrete
	// files, so mcpfs can't know which ones to create. You ask for specific
	// ones at mount time: --resource 'shout://hello' -> resources/shout/hello.
	server.AddResourceTemplate(&mcp.ResourceTemplate{
		URITemplate: "shout://{word}",
		Name:        "shout",
		Description: "Upper-cases the word in the URI",
		MIMEType:    "text/plain",
	}, readShout)

	return server
}

func add(_ context.Context, _ *mcp.CallToolRequest, in addInput) (*mcp.CallToolResult, addOutput, error) {
	return nil, addOutput{Sum: in.A + in.B}, nil
}

// divide returns an error for b == 0. The SDK turns it into a result with
// IsError=true, and mcpfs turns that into a nonzero exit status of the tool
// script, so `if tools/divide ...; then` works as you'd hope in a shell.
func divide(_ context.Context, _ *mcp.CallToolRequest, in divideInput) (*mcp.CallToolResult, divideOutput, error) {
	if in.B == 0 {
		return nil, divideOutput{}, errors.New("division by zero")
	}
	return nil, divideOutput{Quotient: in.A / in.B}, nil
}

func wordCount(_ context.Context, _ *mcp.CallToolRequest, in wordCountInput) (*mcp.CallToolResult, wordCountOutput, error) {
	lines := 0
	if in.Text != "" {
		lines = strings.Count(strings.TrimRight(in.Text, "\n"), "\n") + 1
	}
	return nil, wordCountOutput{Words: len(strings.Fields(in.Text)), Lines: lines}, nil
}

func readNote(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	text, ok := notes[req.Params.URI]
	if !ok {
		return nil, mcp.ResourceNotFoundError(req.Params.URI)
	}
	return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{
		{URI: req.Params.URI, MIMEType: "text/markdown", Text: text},
	}}, nil
}

func readShout(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	word := strings.TrimPrefix(req.Params.URI, "shout://")
	return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{
		{URI: req.Params.URI, MIMEType: "text/plain", Text: strings.ToUpper(word) + "!\n"},
	}}, nil
}

// ---------------------------------------------------------------------------
// "Client" side: using the mount from Go with no MCP library at all.
// ---------------------------------------------------------------------------

// explore walks a mount and exercises it with plain file operations:
// ReadDir = tools/list, ReadFile = resources/read, Getxattr = metadata,
// exec = tools/call.
func explore(mount string, out io.Writer) error {
	fmt.Fprintln(out, "== tools (os.ReadDir) ==")
	tools, err := os.ReadDir(filepath.Join(mount, "tools"))
	if err != nil {
		return err
	}
	for _, t := range tools {
		fmt.Fprintln(out, "-", t.Name())
	}

	fmt.Fprintln(out, "\n== resources (filepath.WalkDir + os.ReadFile) ==")
	resources := filepath.Join(mount, "resources")
	err = filepath.WalkDir(resources, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		// mcpfs keeps the MCP metadata in user.mcp.* extended attributes.
		uri := xattr(path, "user.mcp.uri")
		rel, _ := filepath.Rel(mount, path)
		fmt.Fprintf(out, "%s  (uri=%s, %d bytes)\n", rel, uri, len(data))
		return nil
	})
	if err != nil {
		return err
	}

	fmt.Fprintln(out, "\n== calling tools (os/exec) ==")
	// Arguments as flags...
	res, err := runTool(mount, "add", "", "--a", "2", "--b", "40")
	if err != nil {
		return err
	}
	fmt.Fprintln(out, "add --a 2 --b 40 ->", res)

	// ...or as a JSON object on stdin.
	res, err = runTool(mount, "word_count", `{"text":"mcpfs turns tools\ninto executables"}`)
	if err != nil {
		return err
	}
	fmt.Fprintln(out, "word_count <<json ->", res)

	// A tool error is a nonzero exit status: *exec.ExitError in Go.
	_, err = runTool(mount, "divide", "", "--a", "1", "--b", "0")
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return fmt.Errorf("divide by zero: expected a nonzero exit, got %v", err)
	}
	fmt.Fprintf(out, "divide --a 1 --b 0 -> exit status %d\n", exitErr.ExitCode())
	return nil
}

// runTool executes <mount>/tools/<name>. Each run is exactly one tools/call.
func runTool(mount, name, stdin string, args ...string) (string, error) {
	cmd := exec.Command(filepath.Join(mount, "tools", name), args...)
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%s: %w: %s", name, err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

// xattr reads one extended attribute, returning "" if it is missing.
func xattr(path, name string) string {
	buf := make([]byte, 4096)
	n, err := unix.Getxattr(path, name, buf)
	if err != nil {
		return ""
	}
	return string(buf[:n])
}
