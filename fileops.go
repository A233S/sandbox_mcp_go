package main

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/docker/docker/api/types/container"
)

const (
	maxFileBytes = 10 * 1024 * 1024
	maxReadLines = 2000
	maxLineChars = 2000
	maxGlobHits  = 200
	maxGrepLines = 50
)

// absPath resolves relative paths against the sandbox workdir.
func absPath(p string) string {
	if strings.HasPrefix(p, "/") {
		return path.Clean(p)
	}
	return path.Join(workDir, p)
}

// readRaw fetches a file's bytes from a container via a tar stream.
func (m *Manager) readRaw(ctx context.Context, id, p string) ([]byte, error) {
	cid, err := m.containerFor(id)
	if err != nil {
		return nil, err
	}
	return m.readRawFromContainer(ctx, cid, p)
}

func (m *Manager) readRawFromContainer(ctx context.Context, cid, p string) ([]byte, error) {
	p = absPath(p)
	rc, stat, err := m.cli.CopyFromContainer(ctx, cid, p)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", p, err)
	}
	defer rc.Close()
	if stat.Mode.IsDir() {
		return nil, fmt.Errorf("%s is a directory", p)
	}
	if stat.Size > maxFileBytes {
		return nil, fmt.Errorf("%s too large (%d bytes, max %d)", p, stat.Size, maxFileBytes)
	}
	tr := tar.NewReader(rc)
	if _, err := tr.Next(); err != nil {
		return nil, fmt.Errorf("read %s: %w", p, err)
	}
	return io.ReadAll(io.LimitReader(tr, maxFileBytes))
}

func isBinary(data []byte) bool {
	n := len(data)
	if n > 8192 {
		n = 8192
	}
	return bytes.IndexByte(data[:n], 0) >= 0
}

// ReadFile returns file content; line numbers (cat -n style) only on request.
func (m *Manager) ReadFile(ctx context.Context, id, p string, offset, limit int, numbers bool) (string, error) {
	data, err := m.readRaw(ctx, id, p)
	if err != nil {
		return "", err
	}
	if isBinary(data) {
		return "", fmt.Errorf("%s is binary (%d bytes); use sandbox_link to download", absPath(p), len(data))
	}
	if offset < 1 {
		offset = 1
	}
	if limit <= 0 {
		limit = maxReadLines
	}
	lines := strings.Split(string(data), "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) == 0 {
		return "(empty file)", nil
	}
	if offset > len(lines) {
		return "", fmt.Errorf("offset %d beyond end of file (%d lines)", offset, len(lines))
	}
	end := offset - 1 + limit
	if end > len(lines) {
		end = len(lines)
	}
	var b strings.Builder
	if offset > 1 || end < len(lines) {
		fmt.Fprintf(&b, "(%d lines, showing %d-%d)\n", len(lines), offset, end)
	} else {
		fmt.Fprintf(&b, "(%d lines)\n", len(lines))
	}
	for i := offset - 1; i < end; i++ {
		line := lines[i]
		if len(line) > maxLineChars {
			line = line[:maxLineChars] + "... [line truncated]"
		}
		if numbers {
			fmt.Fprintf(&b, "%6d\t%s\n", i+1, line)
		} else {
			b.WriteString(line + "\n")
		}
	}
	return b.String(), nil
}

// WriteFile writes content via a tar stream, creating parent dirs.
func (m *Manager) WriteFile(ctx context.Context, id, p, content string) (string, error) {
	cid, err := m.containerFor(id)
	if err != nil {
		return "", err
	}
	p = absPath(p)

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	now := time.Now()
	// Directory entries let docker create missing parents without needing mkdir in the image.
	rel := strings.TrimPrefix(p, "/")
	parts := strings.Split(rel, "/")
	for i := 1; i < len(parts); i++ {
		if err := tw.WriteHeader(&tar.Header{
			Typeflag: tar.TypeDir,
			Name:     strings.Join(parts[:i], "/") + "/",
			Mode:     0o755,
			ModTime:  now,
		}); err != nil {
			return "", err
		}
	}
	if err := tw.WriteHeader(&tar.Header{
		Name:    rel,
		Mode:    0o644,
		Size:    int64(len(content)),
		ModTime: now,
	}); err != nil {
		return "", err
	}
	if _, err := tw.Write([]byte(content)); err != nil {
		return "", err
	}
	if err := tw.Close(); err != nil {
		return "", err
	}
	if err := m.cli.CopyToContainer(ctx, cid, "/", &buf, container.CopyToContainerOptions{}); err != nil {
		return "", fmt.Errorf("write %s: %w", p, err)
	}
	return p, nil
}

// EditFile replaces old with new in a file; old must match exactly once unless replaceAll.
func (m *Manager) EditFile(ctx context.Context, id, p, old, new string, replaceAll bool) (string, error) {
	data, err := m.readRaw(ctx, id, p)
	if err != nil {
		return "", err
	}
	if isBinary(data) {
		return "", fmt.Errorf("%s is binary", absPath(p))
	}
	text := string(data)
	n := strings.Count(text, old)
	switch {
	case n == 0:
		return "", fmt.Errorf("old_string not found in %s", absPath(p))
	case n > 1 && !replaceAll:
		return "", fmt.Errorf("old_string matches %d times; make it unique or set replace_all", n)
	}
	if replaceAll {
		text = strings.ReplaceAll(text, old, new)
	} else {
		text = strings.Replace(text, old, new, 1)
	}
	if _, err := m.WriteFile(ctx, id, p, text); err != nil {
		return "", err
	}
	return fmt.Sprintf("replaced %d occurrence(s) in %s", n, absPath(p)), nil
}

// Glob lists files under root matching a doublestar pattern, newest first.
func (m *Manager) Glob(ctx context.Context, id, pattern, root string) (string, error) {
	if root == "" {
		root = workDir
	}
	root = absPath(root)
	// GNU find gives mtimes; fall back to plain find for other images.
	stdout, _, code, err := m.ExecShell(ctx, id,
		fmt.Sprintf("find %s -type f -printf '%%T@\\t%%p\\n' 2>/dev/null || find %s -type f", quote(root), quote(root)),
		"", 0, internalMaxOut)
	if err != nil {
		return "", err
	}
	if code != 0 && stdout == "" {
		return "", fmt.Errorf("find failed (exit %d)", code)
	}
	type hit struct {
		path  string
		mtime float64
	}
	var hits []hit
	for _, line := range strings.Split(stdout, "\n") {
		if line == "" {
			continue
		}
		p, mtime := line, 0.0
		if ts, rest, ok := strings.Cut(line, "\t"); ok {
			if f, err := strconv.ParseFloat(ts, 64); err == nil {
				p, mtime = rest, f
			}
		}
		rel := strings.TrimPrefix(strings.TrimPrefix(p, root), "/")
		target := rel
		if strings.HasPrefix(pattern, "/") {
			target = p
		}
		if ok, _ := doublestar.Match(pattern, target); ok {
			hits = append(hits, hit{p, mtime})
		}
	}
	if len(hits) == 0 {
		return "no files match", nil
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].mtime > hits[j].mtime })
	truncated := false
	if len(hits) > maxGlobHits {
		hits = hits[:maxGlobHits]
		truncated = true
	}
	var b strings.Builder
	for _, h := range hits {
		b.WriteString(h.path + "\n")
	}
	if truncated {
		b.WriteString("... [truncated]")
	}
	return b.String(), nil
}

// Grep searches file contents with grep -rn, capped at maxGrepLines matches.
func (m *Manager) Grep(ctx context.Context, id, pattern, root, glob string, ignoreCase, filesOnly bool) (string, error) {
	if root == "" {
		root = workDir
	}
	root = absPath(root)
	cmd := "grep -rnI"
	if filesOnly {
		cmd = "grep -rlI"
	}
	if ignoreCase {
		cmd += " -i"
	}
	if glob != "" {
		cmd += " --include=" + quote(glob)
	}
	cmd += " -e " + quote(pattern) + " " + quote(root)
	stdout, stderr, code, err := m.ExecShell(ctx, id, cmd, "", 0, internalMaxOut)
	if err != nil {
		return "", err
	}
	switch code {
	case 0:
		lines := strings.Split(strings.TrimRight(stdout, "\n"), "\n")
		if len(lines) > maxGrepLines {
			return strings.Join(lines[:maxGrepLines], "\n") +
				fmt.Sprintf("\n... [%d more matches, narrow the pattern]", len(lines)-maxGrepLines), nil
		}
		return stdout, nil
	case 1:
		return "no matches", nil
	default:
		return "", fmt.Errorf("grep failed: %s", strings.TrimSpace(stderr))
	}
}

// quote wraps s in single quotes for safe shell interpolation.
func quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
