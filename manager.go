package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
)

const (
	defaultMaxOutput = 16 * 1024
	internalMaxOut   = 256 * 1024 // for glob/grep output processed Go-side
	defaultTimeout   = 120 * time.Second
	timeoutGrace     = 15 * time.Second // ctx budget beyond in-container `timeout`
	workDir          = "/workspace"
	bgDir            = "/tmp/.sbx"
	largeCodeBytes   = 3 * 1024 // python code above this is saved to a file instead of -c
)

type Sandbox struct {
	ContainerID string    `json:"container_id"`
	Image       string    `json:"image"`
	Created     time.Time `json:"created"`
	LastAccess  time.Time `json:"last_access"`
	BgCount     int       `json:"bg_count,omitempty"`
}

type State struct {
	NextID    int                          `json:"next_id"`
	Sandboxes map[string]*Sandbox          `json:"sandboxes"`
	Links     map[string]map[string]string `json:"links"` // id -> filename -> container path
}

type Manager struct {
	mu        sync.Mutex
	cfg       *Config
	cli       *client.Client
	state     State
	statePath string
}

func NewManager(cfg *Config) (*Manager, error) {
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		return nil, fmt.Errorf("docker client: %w", err)
	}
	if _, err := cli.Ping(context.Background()); err != nil {
		return nil, fmt.Errorf("docker daemon unreachable: %w", err)
	}
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		return nil, err
	}
	m := &Manager{
		cfg:       cfg,
		cli:       cli,
		statePath: filepath.Join(cfg.DataDir, "state.json"),
		state: State{
			Sandboxes: map[string]*Sandbox{},
			Links:     map[string]map[string]string{},
		},
	}
	if data, err := os.ReadFile(m.statePath); err == nil {
		if err := json.Unmarshal(data, &m.state); err != nil {
			return nil, fmt.Errorf("parse state: %w", err)
		}
		if m.state.Sandboxes == nil {
			m.state.Sandboxes = map[string]*Sandbox{}
		}
		if m.state.Links == nil {
			m.state.Links = map[string]map[string]string{}
		}
	}
	m.reconcile()
	return m, nil
}

// reconcile drops sandboxes whose containers no longer exist.
func (m *Manager) reconcile() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, sb := range m.state.Sandboxes {
		insp, err := m.cli.ContainerInspect(context.Background(), sb.ContainerID)
		if err != nil {
			log.Printf("sandbox %s: container gone, dropping", id)
			delete(m.state.Sandboxes, id)
			delete(m.state.Links, id)
			continue
		}
		if !insp.State.Running {
			if err := m.cli.ContainerStart(context.Background(), sb.ContainerID, container.StartOptions{}); err != nil {
				log.Printf("sandbox %s: restart failed (%v), dropping", id, err)
				delete(m.state.Sandboxes, id)
				delete(m.state.Links, id)
			}
		}
	}
	m.saveLocked()
}

func (m *Manager) saveLocked() {
	data, err := json.MarshalIndent(&m.state, "", "  ")
	if err != nil {
		log.Printf("marshal state: %v", err)
		return
	}
	if err := os.WriteFile(m.statePath, data, 0o644); err != nil {
		log.Printf("save state: %v", err)
	}
}

func (m *Manager) ensureImage(ctx context.Context, ref string) error {
	if _, _, err := m.cli.ImageInspectWithRaw(ctx, ref); err == nil {
		return nil
	}
	rc, err := m.cli.ImagePull(ctx, ref, image.PullOptions{})
	if err != nil {
		return fmt.Errorf("pull %s: %w", ref, err)
	}
	defer rc.Close()
	_, err = io.Copy(io.Discard, rc)
	return err
}

func (m *Manager) InitSandbox(ctx context.Context, img string) (string, error) {
	if img == "" {
		img = m.cfg.DefaultImage
	}
	if err := m.ensureImage(ctx, img); err != nil {
		return "", err
	}
	resp, err := m.cli.ContainerCreate(ctx, &container.Config{
		Image:      img,
		Cmd:        []string{"sleep", "infinity"},
		WorkingDir: workDir,
		Labels:     map[string]string{"sandbox-mcp": "1"},
	}, &container.HostConfig{}, nil, nil, "")
	if err != nil {
		return "", fmt.Errorf("create container: %w", err)
	}
	if err := m.cli.ContainerStart(ctx, resp.ID, container.StartOptions{}); err != nil {
		_ = m.cli.ContainerRemove(context.Background(), resp.ID, container.RemoveOptions{Force: true})
		return "", fmt.Errorf("start container: %w", err)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	id := strconv.Itoa(m.state.NextID)
	m.state.NextID++
	now := time.Now()
	m.state.Sandboxes[id] = &Sandbox{ContainerID: resp.ID, Image: img, Created: now, LastAccess: now}
	m.saveLocked()
	return id, nil
}

// containerFor resolves a sandbox id to its container id and refreshes last access.
func (m *Manager) containerFor(id string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sb, ok := m.state.Sandboxes[id]
	if !ok {
		return "", fmt.Errorf("sandbox %s not found; call sandbox_init first", id)
	}
	sb.LastAccess = time.Now()
	m.saveLocked()
	return sb.ContainerID, nil
}

// List returns one line per sandbox: id, image, idle time.
func (m *Manager) List() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.state.Sandboxes) == 0 {
		return "no sandboxes"
	}
	ids := make([]string, 0, len(m.state.Sandboxes))
	for id := range m.state.Sandboxes {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		a, _ := strconv.Atoi(ids[i])
		b, _ := strconv.Atoi(ids[j])
		return a < b
	})
	var b strings.Builder
	for _, id := range ids {
		sb := m.state.Sandboxes[id]
		fmt.Fprintf(&b, "%s  %s  idle %s\n", id, sb.Image,
			time.Since(sb.LastAccess).Round(time.Second))
	}
	return b.String()
}

// Remove deletes a sandbox's container, state and links.
func (m *Manager) Remove(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	sb, ok := m.state.Sandboxes[id]
	if !ok {
		return fmt.Errorf("sandbox %s not found", id)
	}
	m.removeSandbox(id, sb)
	m.saveLocked()
	return nil
}

// headTailBuffer keeps the first ~30% and last ~70% of the output budget,
// so tracebacks and errors at the end survive truncation.
type headTailBuffer struct {
	headMax, tailMax int
	head, tail       []byte
	total            int64
}

func newHeadTailBuffer(max int) *headTailBuffer {
	if max <= 0 {
		max = defaultMaxOutput
	}
	h := max * 3 / 10
	return &headTailBuffer{headMax: h, tailMax: max - h}
}

func (b *headTailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	b.total += int64(n)
	if room := b.headMax - len(b.head); room > 0 {
		k := min(room, len(p))
		b.head = append(b.head, p[:k]...)
		p = p[k:]
	}
	if len(p) > 0 {
		b.tail = append(b.tail, p...)
		if len(b.tail) > 2*b.tailMax {
			b.tail = b.tail[len(b.tail)-b.tailMax:]
		}
	}
	return n, nil
}

func (b *headTailBuffer) String() string {
	if b.total <= int64(b.headMax+b.tailMax) {
		return string(b.head) + string(b.tail)
	}
	tail := b.tail
	if len(tail) > b.tailMax {
		tail = tail[len(tail)-b.tailMax:]
	}
	omitted := b.total - int64(len(b.head)) - int64(len(tail))
	return fmt.Sprintf("%s\n...[truncated %d bytes]...\n%s", b.head, omitted, tail)
}

// maxOutOrDefault falls back to the configured output cap.
func (m *Manager) maxOutOrDefault(maxOut int) int {
	if maxOut <= 0 {
		return m.cfg.MaxOutputKB * 1024
	}
	return maxOut
}

// execRaw runs argv in a container; ctxTimeout bounds the API call only.
func (m *Manager) execRaw(ctx context.Context, containerID string, argv []string, workdir string, ctxTimeout time.Duration, maxOut int) (string, string, int, error) {
	maxOut = m.maxOutOrDefault(maxOut)
	if ctxTimeout <= 0 {
		ctxTimeout = defaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, ctxTimeout)
	defer cancel()

	execResp, err := m.cli.ContainerExecCreate(ctx, containerID, container.ExecOptions{
		Cmd:          argv,
		WorkingDir:   workdir,
		AttachStdout: true,
		AttachStderr: true,
	})
	if err != nil {
		return "", "", -1, fmt.Errorf("exec create: %w", err)
	}
	attach, err := m.cli.ContainerExecAttach(ctx, execResp.ID, container.ExecAttachOptions{})
	if err != nil {
		return "", "", -1, fmt.Errorf("exec attach: %w", err)
	}
	defer attach.Close()

	stdout := newHeadTailBuffer(maxOut)
	stderr := newHeadTailBuffer(maxOut)
	_, copyErr := stdcopy.StdCopy(stdout, stderr, attach.Reader)
	if copyErr != nil && ctx.Err() != nil {
		return stdout.String(), stderr.String(), -1,
			fmt.Errorf("timed out after %s (process may still be running)", ctxTimeout)
	}
	if copyErr != nil {
		return stdout.String(), stderr.String(), -1, copyErr
	}
	insp, err := m.cli.ContainerExecInspect(context.Background(), execResp.ID)
	if err != nil {
		return stdout.String(), stderr.String(), -1, err
	}
	return stdout.String(), stderr.String(), insp.ExitCode, nil
}

// execBinaryMissing reports whether the exec failed because argv[0] doesn't exist.
func execBinaryMissing(err error, stderr string, code int) bool {
	if err != nil && strings.Contains(err.Error(), "executable file not found") {
		return true
	}
	return (code == 126 || code == 127) && strings.Contains(stderr, "executable file not found")
}

// execCascade tries argv candidates in order, moving on when a binary is missing.
func (m *Manager) execCascade(ctx context.Context, cid string, candidates [][]string, workdir string, ctxTimeout time.Duration, maxOut int) (string, string, int, error) {
	var stdout, stderr string
	var code int
	var err error
	for _, argv := range candidates {
		stdout, stderr, code, err = m.execRaw(ctx, cid, argv, workdir, ctxTimeout, maxOut)
		if !execBinaryMissing(err, stderr, code) {
			break
		}
	}
	return stdout, stderr, code, err
}

// withTimeoutCmd builds candidates wrapping base with GNU timeout, falling back to bare base.
func withTimeoutCmd(timeout time.Duration, base ...[]string) [][]string {
	secs := strconv.Itoa(int(timeout.Seconds()))
	var out [][]string
	for _, b := range base {
		out = append(out, append([]string{"timeout", "-k", "5", secs}, b...))
	}
	return append(out, base...)
}

// ExecShell runs a shell command in a sandbox, preferring bash, killing it on timeout.
func (m *Manager) ExecShell(ctx context.Context, id, cmd, workdir string, timeout time.Duration, maxOut int) (string, string, int, error) {
	cid, err := m.containerFor(id)
	if err != nil {
		return "", "", -1, err
	}
	return m.execShellRaw(ctx, cid, cmd, workdir, timeout, maxOut)
}

func (m *Manager) execShellRaw(ctx context.Context, cid, cmd, workdir string, timeout time.Duration, maxOut int) (string, string, int, error) {
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	candidates := withTimeoutCmd(timeout, []string{"bash", "-lc", cmd}, []string{"sh", "-c", cmd})
	stdout, stderr, code, err := m.execCascade(ctx, cid, candidates, workdir, timeout+timeoutGrace, maxOut)
	if code == 124 {
		stderr += fmt.Sprintf("\n[killed: timed out after %s]", timeout)
	}
	return stdout, stderr, code, err
}

// ExecShellBackground starts a detached command logging to a file; returns a task id.
func (m *Manager) ExecShellBackground(ctx context.Context, id, cmd, workdir string) (string, error) {
	m.mu.Lock()
	sb, ok := m.state.Sandboxes[id]
	if !ok {
		m.mu.Unlock()
		return "", fmt.Errorf("sandbox %s not found; call sandbox_init first", id)
	}
	sb.BgCount++
	sb.LastAccess = time.Now()
	task := fmt.Sprintf("bg%d", sb.BgCount)
	cid := sb.ContainerID
	m.saveLocked()
	m.mu.Unlock()

	logf := bgDir + "/" + task + ".log"
	script := fmt.Sprintf(`mkdir -p %s; { %s ; } > %s 2>&1; echo "[exit $?]" >> %s`, bgDir, cmd, logf, logf)
	var lastErr error
	for _, sh := range [][]string{{"bash", "-lc", script}, {"sh", "-c", script}} {
		execResp, err := m.cli.ContainerExecCreate(ctx, cid, container.ExecOptions{Cmd: sh, WorkingDir: workdir})
		if err != nil {
			return "", fmt.Errorf("exec create: %w", err)
		}
		err = m.cli.ContainerExecStart(ctx, execResp.ID, container.ExecStartOptions{Detach: true})
		if err == nil {
			return task, nil
		}
		lastErr = err
		if !strings.Contains(err.Error(), "executable file not found") {
			break
		}
	}
	return "", fmt.Errorf("start background task: %w", lastErr)
}

// TailLog returns the last n lines of a background task's log.
func (m *Manager) TailLog(ctx context.Context, id, task string, n int) (string, error) {
	if n <= 0 {
		n = 100
	}
	data, err := m.readRaw(ctx, id, bgDir+"/"+task+".log")
	if err != nil {
		return "", fmt.Errorf("no log for task %s: %w", task, err)
	}
	text := strings.TrimRight(string(data), "\n")
	lines := strings.Split(text, "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
		return fmt.Sprintf("...[showing last %d lines]\n%s", n, strings.Join(lines, "\n")), nil
	}
	if text == "" {
		return "(no output yet)", nil
	}
	return text, nil
}

// ExecPython runs python code inside an existing sandbox. The code's imports are
// scanned and missing packages (plus any unsatisfied explicit ones) are pip-installed
// first, best-effort: the code runs even if the install fails, with the failure
// surfaced as a warning prepended to stderr.
// Code larger than largeCodeBytes is saved to /tmp/NNN.py and run from there so the
// caller can re-run or edit it; savedPath is "" otherwise.
func (m *Manager) ExecPython(ctx context.Context, id, code string, packages []string, timeout time.Duration, maxOut int) (string, string, int, string, error) {
	cid, err := m.containerFor(id)
	if err != nil {
		return "", "", -1, "", err
	}
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	pipWarn := ""
	if missing := m.packagesToInstall(ctx, cid, code, packages); len(missing) > 0 {
		pipArgv := append([]string{"python", "-m", "pip", "install", "-q", "--no-input",
			"--root-user-action=ignore", "--disable-pip-version-check"}, missing...)
		_, pipErr, pipCode, err := m.execRaw(ctx, cid, pipArgv, "", 10*time.Minute, maxOut)
		if err != nil {
			pipWarn = fmt.Sprintf("[pip install error, running code anyway: %v]\n", err)
		} else if pipCode != 0 {
			pipWarn = fmt.Sprintf("[pip install failed (exit %d), running code anyway: %s]\n",
				pipCode, strings.TrimSpace(pipErr))
		}
	}
	argv := []string{"python", "-c", code}
	savedPath := ""
	if len(code) > largeCodeBytes {
		savedPath = fmt.Sprintf("/tmp/%03d.py", rand.IntN(1000))
		if _, err := m.WriteFile(ctx, id, savedPath, code); err != nil {
			return "", "", -1, "", fmt.Errorf("save code to %s: %w", savedPath, err)
		}
		argv = []string{"python", savedPath}
	}
	candidates := withTimeoutCmd(timeout, argv)
	stdout, stderr, exit, err := m.execCascade(ctx, cid, candidates, "", timeout+timeoutGrace, maxOut)
	if exit == 124 {
		stderr += fmt.Sprintf("\n[killed: timed out after %s]", timeout)
	}
	return stdout, pipWarn + stderr, exit, savedPath, err
}

// pyDetectScript prints, one per line, the pip specs to install before running the
// code passed as argv[1]: explicit specs (argv[2:]) not yet satisfied, plus packages
// for the code's top-level imports that are neither stdlib nor already importable.
// Import names whose pip package differs are mapped via the alias table. Printed
// specs contain no whitespace, so shell word-splitting on the output is safe.
const pyDetectScript = `import ast, importlib.metadata, importlib.util, re, sys
need = []
for s in sys.argv[2:]:
    s = re.sub(r"\s+", "", s)
    if not s:
        continue
    if re.search(r"[\[<>=!~;@]", s):
        need.append(s)
        continue
    try:
        importlib.metadata.distribution(s)
    except Exception:
        need.append(s)
alias = {"PIL": "pillow", "cv2": "opencv-python-headless", "sklearn": "scikit-learn",
         "skimage": "scikit-image", "bs4": "beautifulsoup4", "yaml": "PyYAML",
         "Crypto": "pycryptodome", "dateutil": "python-dateutil", "dotenv": "python-dotenv",
         "fitz": "PyMuPDF", "docx": "python-docx", "pptx": "python-pptx",
         "serial": "pyserial", "OpenSSL": "pyOpenSSL", "jwt": "PyJWT",
         "github": "PyGithub", "websocket": "websocket-client", "zmq": "pyzmq",
         "psycopg2": "psycopg2-binary", "MySQLdb": "mysqlclient", "nacl": "PyNaCl",
         "attr": "attrs", "kafka": "kafka-python", "magic": "python-magic"}
mods = set()
try:
    for node in ast.walk(ast.parse(sys.argv[1])):
        if isinstance(node, ast.Import):
            mods.update(a.name.split(".")[0] for a in node.names)
        elif isinstance(node, ast.ImportFrom) and node.level == 0 and node.module:
            mods.add(node.module.split(".")[0])
except SyntaxError:
    pass
stdlib = set(getattr(sys, "stdlib_module_names", ())) | {"__future__", "__main__"}
for name in sorted(mods):
    if not name or name in stdlib:
        continue
    try:
        if importlib.util.find_spec(name) is not None:
            continue
    except Exception:
        continue
    need.append(alias.get(name, name))
if need:
    print("\n".join(dict.fromkeys(need)))`

// packagesToInstall runs pyDetectScript inside the container to work out what pip
// needs to install before the code can run. On any detection failure it returns
// the explicit specs unchanged and lets pip decide.
func (m *Manager) packagesToInstall(ctx context.Context, cid, code string, specs []string) []string {
	argv := append([]string{"python", "-c", pyDetectScript, code}, specs...)
	stdout, _, exit, err := m.execRaw(ctx, cid, argv, "", time.Minute, 64*1024)
	if err != nil || exit != 0 {
		return specs
	}
	var need []string
	for _, line := range strings.Split(stdout, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			need = append(need, line)
		}
	}
	return need
}

// RunEphemeralPython creates a throwaway container, runs code, and removes it.
// Like ExecPython it scans the code's imports and pip-installs missing packages
// first, best-effort: the code runs even if the install fails.
func (m *Manager) RunEphemeralPython(ctx context.Context, img, code string, packages []string, timeout time.Duration, maxOut int) (string, string, int, error) {
	if img == "" {
		img = m.cfg.DefaultImage
	}
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	if err := m.ensureImage(ctx, img); err != nil {
		return "", "", -1, err
	}
	// Detect missing packages (imports + explicit specs), install them best-effort,
	// then run the code regardless of the install outcome. If detection itself fails,
	// fall back to installing the explicit specs.
	detect := "python -c " + quote(pyDetectScript) + " " + quote(code)
	fallback := "true"
	if len(packages) > 0 {
		quoted := make([]string, len(packages))
		for i, p := range packages {
			quoted[i] = quote(p)
			detect += " " + quoted[i]
		}
		fallback = "printf '%s\\n' " + strings.Join(quoted, " ") + " > /tmp/.need"
	}
	// The code run keeps the caller's timeout via timeout(1) where available; the
	// outer context gets extra headroom so installs don't eat the code's budget.
	runCode := "python -c " + quote(code)
	run := fmt.Sprintf("if command -v timeout >/dev/null 2>&1; then timeout %d %s; else %s; fi",
		int(timeout/time.Second), runCode, runCode)
	cmd := []string{"sh", "-c",
		detect + " > /tmp/.need 2>/dev/null || " + fallback + "; " +
			"if [ -s /tmp/.need ]; then pip install -q --no-input --root-user-action=ignore" +
			" --disable-pip-version-check $(cat /tmp/.need) >/dev/null" +
			" || echo '[pip install failed, running code anyway]' >&2; fi; " + run}
	codeTimeout := timeout
	timeout += 10 * time.Minute // leave room for installs
	resp, err := m.cli.ContainerCreate(ctx, &container.Config{
		Image: img,
		Cmd:   cmd,
	}, &container.HostConfig{}, nil, nil, "")
	if err != nil {
		return "", "", -1, fmt.Errorf("create container: %w", err)
	}
	defer func() {
		_ = m.cli.ContainerRemove(context.Background(), resp.ID,
			container.RemoveOptions{Force: true, RemoveVolumes: true})
	}()

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := m.cli.ContainerStart(ctx, resp.ID, container.StartOptions{}); err != nil {
		return "", "", -1, fmt.Errorf("start container: %w", err)
	}

	exitCode := -1
	waitCh, errCh := m.cli.ContainerWait(ctx, resp.ID, container.WaitConditionNotRunning)
	select {
	case w := <-waitCh:
		exitCode = int(w.StatusCode)
	case err := <-errCh:
		if ctx.Err() != nil {
			return "", "", -1, fmt.Errorf("timed out after %s", timeout)
		}
		return "", "", -1, err
	}

	logs, err := m.cli.ContainerLogs(context.Background(), resp.ID,
		container.LogsOptions{ShowStdout: true, ShowStderr: true})
	if err != nil {
		return "", "", exitCode, err
	}
	defer logs.Close()
	stdout := newHeadTailBuffer(m.maxOutOrDefault(maxOut))
	stderr := newHeadTailBuffer(m.maxOutOrDefault(maxOut))
	_, _ = stdcopy.StdCopy(stdout, stderr, logs)
	errText := stderr.String()
	if exitCode == 124 {
		errText += fmt.Sprintf("\n[killed: timed out after %s]", codeTimeout)
	}
	return stdout.String(), errText, exitCode, nil
}

func (m *Manager) removeSandbox(id string, sb *Sandbox) {
	_ = m.cli.ContainerRemove(context.Background(), sb.ContainerID,
		container.RemoveOptions{Force: true, RemoveVolumes: true})
	delete(m.state.Sandboxes, id)
	delete(m.state.Links, id)
}

// reap removes sandboxes idle longer than the configured timeout.
func (m *Manager) reap() {
	m.mu.Lock()
	defer m.mu.Unlock()
	cutoff := time.Now().Add(-m.cfg.IdleTimeout())
	changed := false
	for id, sb := range m.state.Sandboxes {
		if sb.LastAccess.Before(cutoff) {
			log.Printf("reaping idle sandbox %s (last access %s)", id, sb.LastAccess.Format(time.RFC3339))
			m.removeSandbox(id, sb)
			changed = true
		}
	}
	if changed {
		m.saveLocked()
	}
}

func (m *Manager) reapLoop(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.reap()
		}
	}
}
