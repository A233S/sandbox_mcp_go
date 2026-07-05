package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func text(s string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}}
}

// execText formats command output compactly for the LLM.
func execText(stdout, stderr string, code int) string {
	var b strings.Builder
	b.WriteString(stdout)
	if stderr != "" {
		if b.Len() > 0 && !strings.HasSuffix(stdout, "\n") {
			b.WriteString("\n")
		}
		b.WriteString("--- stderr ---\n" + stderr)
	}
	if code != 0 {
		fmt.Fprintf(&b, "\n(exit %d)", code)
	}
	if b.Len() == 0 {
		return "(no output)"
	}
	return b.String()
}

func secs(s int) time.Duration { return time.Duration(s) * time.Second }
func kb(n int) int             { return n * 1024 }

type initArgs struct {
	Image string `json:"image,omitempty" jsonschema:"default python:3.12-slim-bookworm"`
}

type execArgs struct {
	ID          int    `json:"id"`
	Cmd         string `json:"cmd"`
	Workdir     string `json:"workdir,omitempty" jsonschema:"default /workspace"`
	TimeoutS    int    `json:"timeout_s,omitempty" jsonschema:"default 120"`
	Background  bool   `json:"background,omitempty" jsonschema:"detach; poll with sandbox_logs"`
	MaxOutputKB int    `json:"max_output_kb,omitempty" jsonschema:"output cap"`
}

type logsArgs struct {
	ID   int    `json:"id"`
	Task string `json:"task"`
	Tail int    `json:"tail,omitempty" jsonschema:"last N lines, default 100"`
}

type readArgs struct {
	ID          int    `json:"id"`
	Path        string `json:"path"`
	Offset      int    `json:"offset,omitempty" jsonschema:"start line, 1-based"`
	Limit       int    `json:"limit,omitempty" jsonschema:"max lines, default 2000"`
	LineNumbers bool   `json:"line_numbers,omitempty"`
}

type writeArgs struct {
	ID      int    `json:"id"`
	Path    string `json:"path"`
	Content string `json:"content"`
}

type editArgs struct {
	ID         int    `json:"id"`
	Path       string `json:"path"`
	Old        string `json:"old_string" jsonschema:"exact text, must be unique"`
	New        string `json:"new_string"`
	ReplaceAll bool   `json:"replace_all,omitempty"`
}

type globArgs struct {
	ID      int    `json:"id"`
	Pattern string `json:"pattern" jsonschema:"e.g. **/*.py"`
	Path    string `json:"path,omitempty" jsonschema:"default /workspace"`
}

type grepArgs struct {
	ID         int    `json:"id"`
	Pattern    string `json:"pattern" jsonschema:"regex"`
	Path       string `json:"path,omitempty" jsonschema:"default /workspace"`
	Glob       string `json:"glob,omitempty" jsonschema:"e.g. *.py"`
	IgnoreCase bool   `json:"ignore_case,omitempty"`
	FilesOnly  bool   `json:"files_only,omitempty"`
}

type linkArgs struct {
	ID   int    `json:"id"`
	Path string `json:"path"`
}

type removeArgs struct {
	ID int `json:"id"`
}

type pythonArgs struct {
	Code        string   `json:"code"`
	ID          *int     `json:"id,omitempty" jsonschema:"omit for a one-off container"`
	Image       string   `json:"image,omitempty"`
	Packages    []string `json:"packages,omitempty" jsonschema:"extra pip specs; imports are auto-detected and installed anyway"`
	TimeoutS    int      `json:"timeout_s,omitempty" jsonschema:"default 120"`
	MaxOutputKB int      `json:"max_output_kb,omitempty" jsonschema:"output cap"`
}

func registerTools(s *mcp.Server, m *Manager) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "sandbox_init",
		Description: "Create a sandbox, returns id",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, a initArgs) (*mcp.CallToolResult, any, error) {
		id, err := m.InitSandbox(ctx, a.Image)
		if err != nil {
			return nil, nil, err
		}
		return text(fmt.Sprintf(`{"id": %s}`, id)), nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "sandbox_list",
		Description: "List sandboxes",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ any) (*mcp.CallToolResult, any, error) {
		return text(m.List()), nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "sandbox_remove",
		Description: "Remove a sandbox",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, a removeArgs) (*mcp.CallToolResult, any, error) {
		if err := m.Remove(strconv.Itoa(a.ID)); err != nil {
			return nil, nil, err
		}
		return text("removed"), nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "sandbox_exec",
		Description: "Run bash command",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, a execArgs) (*mcp.CallToolResult, any, error) {
		id := strconv.Itoa(a.ID)
		if a.Background {
			task, err := m.ExecShellBackground(ctx, id, a.Cmd, a.Workdir)
			if err != nil {
				return nil, nil, err
			}
			return text(fmt.Sprintf("started %s; poll with sandbox_logs", task)), nil, nil
		}
		stdout, stderr, code, err := m.ExecShell(ctx, id, a.Cmd, a.Workdir, secs(a.TimeoutS), kb(a.MaxOutputKB))
		if err != nil {
			return nil, nil, err
		}
		return text(execText(stdout, stderr, code)), nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "sandbox_logs",
		Description: "Tail background task log; ends with [exit N] when done",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, a logsArgs) (*mcp.CallToolResult, any, error) {
		out, err := m.TailLog(ctx, strconv.Itoa(a.ID), a.Task, a.Tail)
		if err != nil {
			return nil, nil, err
		}
		return text(out), nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "sandbox_read",
		Description: "Read a file",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, a readArgs) (*mcp.CallToolResult, any, error) {
		out, err := m.ReadFile(ctx, strconv.Itoa(a.ID), a.Path, a.Offset, a.Limit, a.LineNumbers)
		if err != nil {
			return nil, nil, err
		}
		return text(out), nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "sandbox_write",
		Description: "Write a file, creating parent dirs",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, a writeArgs) (*mcp.CallToolResult, any, error) {
		_, err := m.WriteFile(ctx, strconv.Itoa(a.ID), a.Path, a.Content)
		if err != nil {
			return nil, nil, err
		}
		return text("Successfully written"), nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "sandbox_edit",
		Description: "Replace exact text in a file",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, a editArgs) (*mcp.CallToolResult, any, error) {
		msg, err := m.EditFile(ctx, strconv.Itoa(a.ID), a.Path, a.Old, a.New, a.ReplaceAll)
		if err != nil {
			return nil, nil, err
		}
		return text(msg), nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "sandbox_glob",
		Description: "Find files by glob, newest first",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, a globArgs) (*mcp.CallToolResult, any, error) {
		out, err := m.Glob(ctx, strconv.Itoa(a.ID), a.Pattern, a.Path)
		if err != nil {
			return nil, nil, err
		}
		return text(out), nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "sandbox_grep",
		Description: "Regex search file contents",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, a grepArgs) (*mcp.CallToolResult, any, error) {
		out, err := m.Grep(ctx, strconv.Itoa(a.ID), a.Pattern, a.Path, a.Glob, a.IgnoreCase, a.FilesOnly)
		if err != nil {
			return nil, nil, err
		}
		return text(out), nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "sandbox_link",
		Description: "Get HTTP download link for a file",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, a linkArgs) (*mcp.CallToolResult, any, error) {
		u, err := m.AddLink(ctx, strconv.Itoa(a.ID), a.Path)
		if err != nil {
			return nil, nil, err
		}
		return text(u), nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "sandbox_python",
		Description: "Run python code; If no ID is provided, Python runs in an ephemeral container and files are not saved.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, a pythonArgs) (*mcp.CallToolResult, any, error) {
		var stdout, stderr, saved string
		var code int
		var err error
		if a.ID != nil {
			stdout, stderr, code, saved, err = m.ExecPython(ctx, strconv.Itoa(*a.ID), a.Code, a.Packages, secs(a.TimeoutS), kb(a.MaxOutputKB))
		} else {
			stdout, stderr, code, err = m.RunEphemeralPython(ctx, a.Image, a.Code, a.Packages, secs(a.TimeoutS), kb(a.MaxOutputKB))
		}
		if err != nil {
			return nil, nil, err
		}
		out := execText(stdout, stderr, code)
		if saved != "" {
			out += fmt.Sprintf("\n[code saved to %s; re-run with sandbox_exec or modify with sandbox_edit]", saved)
		}
		return text(out), nil, nil
	})
}
