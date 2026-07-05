# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project Overview

**sandbox-mcp** is a Docker-based MCP (Model Context Protocol) server written in Go that exposes container sandboxes to remote LLM clients. It runs as a single HTTP server exposing an MCP endpoint and a file serving endpoint. Clients communicate via streamable HTTP to execute commands, manage files, and create download links within isolated Docker containers.

## Architecture

**Single-package design**: All code lives in `package main` with clear module separation:

- **main.go**: HTTP server initialization, MCP handler registration, signal handling, background reaper goroutine
- **config.go**: Configuration loading from JSON; defaults apply if config file missing/absent
- **manager.go**: Core sandbox lifecycle—container creation/deletion, state persistence, command execution with timeout handling, output buffering, background task tracking
- **fileops.go**: Docker tar-stream based file I/O (read, write, edit, glob, grep); relative paths resolve to `/workspace` inside containers
- **tools.go**: MCP tool definitions and schemas; 12 tools for sandbox control and file operations
- **links.go**: HTTP download handler for streaming files from containers; auto-tars directories

**Key invariants**:
- State is persisted to `{data_dir}/state.json` and auto-recovers on restart
- Sandbox IDs are non-negative integers assigned sequentially starting at 0
- File operations use Docker's tar API—binary-safe, no shell dependence
- Command output is truncated by default (keeps head 30% + tail 70%) to fit token budgets
- Idle sandboxes are background-reaped based on `idle_hours` config
- No authentication, no resource limits—intended for personal/internal use only

## Building & Running

```bash
# Build
go build .

# Run with defaults (reads ./config.json if present, uses defaults otherwise)
./sandbox-mcp

# Run with custom config
./sandbox-mcp -config /path/to/config.json
```

**Configuration** (`config.json`, all fields optional):
- `port`: HTTP listen port (default 3800)
- `mcp_path`: MCP endpoint path (default `/mcp`)
- `default_image`: Docker image for `sandbox_init` with no image arg (default `python:3.12-slim-bookworm`)
- `idle_hours`: Hours before idle sandboxes auto-delete (default 72)
- `data_dir`: Directory for state.json and file links (default `./data`)
- `base_url`: URL prefix for download links; empty = inferred from request Host header
- `max_output_kb`: Default command output truncation in KB (default 16); overridable per-call

**Endpoints**:
- MCP: `http://server:3800/mcp` (path configurable)
- File downloads: `http://server:3800/files/{id}/{filename}`

## Core Concepts

**Sandbox**: A Docker container with a unique integer ID, wrapping a specified image, with state tracking (last access time for reaping).

**Manager**: Owns all sandboxes, persists state, orchestrates container operations, and implements the 12 MCP tools.

**State**: Nested structure mapping sandbox IDs → containers, tracking next available ID and active download links. Saved after each mutation.

**Background tasks**: Commands can run with `background: true`; the server detaches and returns a task ID. Poll with `sandbox_logs` to retrieve output and exit status.

## Tools (MCP surface)

| Tool | Purpose |
|---|---|
| `sandbox_init(image?)` | Create container; return ID |
| `sandbox_list()` | List all sandboxes with ID, image, idle time |
| `sandbox_remove(id)` | Delete sandbox and cleanup |
| `sandbox_exec(id, cmd, workdir?, timeout_s?, background?, max_output_kb?)` | Run bash (fallback sh); no output on background |
| `sandbox_logs(id, task)` | Poll background task; includes exit code |
| `sandbox_read(id, path, line_numbers?, offset?, limit?)` | Read file; shows total lines; LF-safe |
| `sandbox_write(id, path, content)` | Write file; creates parent dirs |
| `sandbox_edit(id, path, old_string, new_string, replace_all?)` | Precise text replacement |
| `sandbox_glob(id, pattern)` | Find files by glob (supports `**`); newest first |
| `sandbox_grep(id, pattern, files_only?)` | Regex search; max 50 matches |
| `sandbox_link(id, path)` | Generate HTTP download link; auto-tars directories |
| `sandbox_python(id?, code, packages?, ...)` | Execute Python; imports are scanned and missing packages auto-installed (plus explicit `packages`; best-effort—code runs even if install fails); ephemeral if no ID; with ID, code >3KB is saved to `/tmp/NNN.py` (random 3-digit) and run from there so it can be re-run/edited |

## Key Implementation Details

**Command execution** (`manager.go: ExecShell`, `execRaw`):
- Spawns container process, reads stdout/stderr
- Timeout via `timeout(1)` in container (fallback: just close connection)
- Cascading exec strategy: try bash → sh for portability
- Output buffered to `max_output_kb`, keeping head 30% + tail 70% to preserve errors
- Exit code included in result

**File operations** (fileops.go):
- Read: Docker `CopyFromContainer` → tar stream parse; limits: 10 MB max, 2000 lines, 2000 chars/line
- Write: Docker `CopyToContainer` → tar stream encode; auto-creates parent directories
- Edit: Read → regex replace → write atomic
- Glob/grep: Run in-container, parse results, cap at 200/50 hits respectively
- Relative paths (`foo/bar`) resolve to `/workspace` in containers

**State recovery** (`manager.go: reconcile`):
- On startup, validates all persisted containers still exist (Docker daemon perspective)
- Drops stale entries; reuses valid ones

**Reaping** (`manager.go: reapLoop`):
- Periodically (every minute) checks `last_access` time on all sandboxes
- Deletes those idle > `idle_hours`; tidies state.json and download links

## Testing

No test suite currently exists. Manual testing via `curl` or client SDK:
```bash
# MCP call (JSON over POST to endpoint)
curl -X POST http://localhost:3800/mcp \
  -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","method":"tools/call","params":{"name":"sandbox_init"},"id":1}'
```

## Dependency Notes

- `github.com/modelcontextprotocol/go-sdk`: Official MCP protocol implementation
- `github.com/docker/docker`: Docker API client; requires local daemon
- `github.com/bmatcuk/doublestar/v4`: Glob pattern matching

## Common Development Tasks

**Debug a specific sandbox**: Use `sandbox_list()` to get ID, then inspect container directly:
```bash
docker exec -it <container_id> bash
```

**Inspect state**: Cat `./data/state.json` to see all active sandboxes and download links.

**Test timeout handling**: `sandbox_exec(id, "sleep 200", timeout_s=10)` should kill after ~10s.

**Test output truncation**: Execute a command that produces >16 KB output; verify head + tail appear, middle is elided.
