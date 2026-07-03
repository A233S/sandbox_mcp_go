package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// lastHost remembers the Host header of the most recent MCP request so link
// URLs point at whatever address the client used to reach us.
var lastHost atomic.Value

func recordHost(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "" {
			lastHost.Store(r.Host)
		}
		next.ServeHTTP(w, r)
	})
}

func (m *Manager) baseURL() string {
	if m.cfg.BaseURL != "" {
		return strings.TrimRight(m.cfg.BaseURL, "/")
	}
	if h, ok := lastHost.Load().(string); ok && h != "" {
		return "http://" + h
	}
	return fmt.Sprintf("http://localhost:%d", m.cfg.Port)
}

// AddLink registers a download link for a container file or directory (served
// as .tar.gz) and returns its URL.
func (m *Manager) AddLink(ctx context.Context, id, p string) (string, error) {
	cid, err := m.containerFor(id)
	if err != nil {
		return "", err
	}
	p = absPath(p)
	stat, err := m.cli.ContainerStatPath(ctx, cid, p)
	if err != nil {
		return "", fmt.Errorf("stat %s: %w", p, err)
	}
	filename := path.Base(p)
	if stat.Mode.IsDir() {
		filename += ".tar.gz"
	}

	m.mu.Lock()
	if m.state.Links[id] == nil {
		m.state.Links[id] = map[string]string{}
	}
	m.state.Links[id][filename] = p
	m.saveLocked()
	m.mu.Unlock()

	return fmt.Sprintf("%s/files/%s/%s", m.baseURL(), id, url.PathEscape(filename)), nil
}

// serveFile streams a linked file straight from its container.
func (m *Manager) serveFile(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	filename := r.PathValue("filename")

	m.mu.Lock()
	p, ok := m.state.Links[id][filename]
	sb := m.state.Sandboxes[id]
	if sb != nil {
		sb.LastAccess = time.Now()
		m.saveLocked()
	}
	m.mu.Unlock()
	if !ok || sb == nil {
		http.NotFound(w, r)
		return
	}

	rc, stat, err := m.cli.CopyFromContainer(r.Context(), sb.ContainerID, p)
	if err != nil {
		http.Error(w, "file unavailable: "+err.Error(), http.StatusNotFound)
		return
	}
	defer rc.Close()
	w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)

	if stat.Mode.IsDir() {
		// The copy stream is already a tar of the directory; just gzip it.
		w.Header().Set("Content-Type", "application/gzip")
		gz := gzip.NewWriter(w)
		defer gz.Close()
		_, _ = io.Copy(gz, rc)
		return
	}
	tr := tar.NewReader(rc)
	if _, err := tr.Next(); err != nil {
		http.Error(w, "read error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(stat.Size, 10))
	_, _ = io.Copy(w, tr)
}
