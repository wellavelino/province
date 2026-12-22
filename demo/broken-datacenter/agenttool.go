//go:build !machines

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"
)

// The repair agent gets one tool and no shell on the host: run a command line in
// one machine of its own copy. This is an MCP server on stdin and stdout, with
// just the methods a client needs to call that tool.

const (
	commandTimeout = 2 * time.Minute
	maxOutput      = 20_000 // bytes given back to the agent per command
)

type rpcRequest struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

type rpcResponse struct {
	Version string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

var runTool = map[string]any{
	"name":        "run",
	"description": "Run a shell command line as root in one machine of your copy. Returns its output and exit code. Stops it after two minutes.",
	"inputSchema": map[string]any{
		"type": "object",
		"properties": map[string]any{
			"machine": map[string]any{"type": "string", "enum": []string{"app", "db"}},
			"command": map[string]any{"type": "string"},
		},
		"required": []string{"machine", "command"},
	},
}

// runner runs a command line in a machine and returns its output.
type runner func(ctx context.Context, machine, command string) string

func serveTool(ctx context.Context, in io.Reader, out io.Writer, run runner) error {
	enc := json.NewEncoder(out)
	for dec := json.NewDecoder(in); ; {
		var req rpcRequest
		if err := dec.Decode(&req); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
		if req.ID == nil {
			continue // a notification
		}
		resp := rpcResponse{Version: "2.0", ID: req.ID}
		resp.Result, resp.Error = answer(ctx, req, run)
		if err := enc.Encode(resp); err != nil {
			return err
		}
	}
}

func answer(ctx context.Context, req rpcRequest, run runner) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		return map[string]any{
			"protocolVersion": p.ProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "copy", "version": "1"},
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return map[string]any{"tools": []any{runTool}}, nil
	case "tools/call":
		var p struct {
			Name      string `json:"name"`
			Arguments struct {
				Machine string `json:"machine"`
				Command string `json:"command"`
			} `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, &rpcError{-32602, err.Error()}
		}
		if p.Name != "run" || (p.Arguments.Machine != "app" && p.Arguments.Machine != "db") {
			return nil, &rpcError{-32602, "the only tool is run, on machine app or db"}
		}
		text := run(ctx, p.Arguments.Machine, p.Arguments.Command)
		return map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}}, nil
	}
	return nil, &rpcError{-32601, "unknown method " + req.Method}
}

// limitedBuffer keeps the first maxOutput bytes and drops the rest.
type limitedBuffer struct {
	data []byte
	cut  bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	keep := min(len(p), maxOutput-len(b.data))
	b.data = append(b.data, p[:keep]...)
	b.cut = b.cut || keep < len(p)
	return len(p), nil
}

func provinceRunner(province, copyName string) runner {
	return func(ctx context.Context, machine, command string) string {
		ctx, cancel := context.WithTimeout(ctx, commandTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, province, "group", "exec", copyName, machine, "--", "sh", "-c", command)
		cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
		cmd.WaitDelay = 5 * time.Second
		var buf limitedBuffer
		cmd.Stdout, cmd.Stderr = &buf, &buf
		err := cmd.Run()
		out := buf.data
		if buf.cut {
			out = append(out, "\n(cut off)"...)
		}
		switch {
		case ctx.Err() != nil:
			return fmt.Sprintf("%s\n(stopped after %s)", out, commandTimeout)
		case err != nil:
			return fmt.Sprintf("%s\n(%v)", out, err)
		}
		return fmt.Sprintf("%s\n(exit status 0)", out)
	}
}

func agentToolCmd(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("agent-tool", flag.ExitOnError)
	province := fs.String("province", "province", "the province program")
	copyName := fs.String("copy", "", "the copy the agent may work on")
	_ = fs.Parse(args)
	if *copyName == "" {
		return errors.New("agent-tool needs --copy")
	}
	return serveTool(ctx, os.Stdin, os.Stdout, provinceRunner(*province, *copyName))
}
