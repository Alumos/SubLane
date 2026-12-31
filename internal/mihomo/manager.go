package mihomo

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"
)

var (
	ErrBinaryNotFound = errors.New("mihomo_binary_not_found")
	ErrKernelFailed   = errors.New("mihomo_kernel_failed")
)

// Status describes the embedded meowx-core runtime state for management diagnostics.
type Status struct {
	Available   bool   `json:"available"`
	Running     bool   `json:"running"`
	BinaryPath  string `json:"binary_path,omitempty"`
	ActiveNodes int    `json:"active_nodes"`
	LastError   string `json:"last_error,omitempty"`
}

type ringBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func newRingBuffer(max int) *ringBuffer {
	return &ringBuffer{max: max}
}

func (r *ringBuffer) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := len(p)
	if n >= r.max {
		r.buf = append(r.buf[:0], p[n-r.max:]...)
		return n, nil
	}
	if len(r.buf)+n > r.max {
		drop := len(r.buf) + n - r.max
		copy(r.buf, r.buf[drop:])
		r.buf = r.buf[:len(r.buf)-drop]
	}
	r.buf = append(r.buf, p...)
	return n, nil
}

func (r *ringBuffer) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return string(r.buf)
}

type managedNode struct {
	id         string
	encoded    string
	proxyMap   map[string]any
	localPort  int
	proxyName  string
	listenName string
	socksUser  string
	socksPass  string
}

// Manager supervises a single local meowx-core (mihomo) child process that exposes one dedicated
// loopback SOCKS5 listener per imported node. It starts lazily only when a mihomo node is used,
// hot-reloads via the local secret controller API, and shuts down cleanly with its parent context.
type Manager struct {
	mu         sync.RWMutex
	binPath    string
	workDir    string
	configPath string
	ctrlPort   int
	secret     string
	nodes      map[string]*managedNode
	cmd        *exec.Cmd
	running    bool
	closed     bool
	lastError  string
	httpClient *http.Client
	parentCtx  context.Context
	cancelProc context.CancelFunc
	procExited chan struct{}
}

// FindBinary locates meowx-core / mihomo in priority order:
// SUBLANE_MIHOMO_BIN -> /usr/local/bin/meowx-core -> <dataDir>/bin/meowx-core -> PATH.
func FindBinary(dataDir string) string {
	if env := strings.TrimSpace(os.Getenv("SUBLANE_MIHOMO_BIN")); env != "" {
		if info, err := os.Stat(env); err == nil && !info.IsDir() {
			return env
		}
	}
	candidates := []string{"/usr/local/bin/meowx-core", "/usr/local/bin/mihomo"}
	if dataDir != "" {
		candidates = append(candidates,
			filepath.Join(dataDir, "bin", "meowx-core"),
			filepath.Join(dataDir, "bin", "mihomo"),
		)
	}
	for _, p := range candidates {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p
		}
	}
	for _, name := range []string{"meowx-core", "mihomo"} {
		if found, err := exec.LookPath(name); err == nil && found != "" {
			return found
		}
	}
	return ""
}

// NewManager creates a lazy meowx-core supervisor. If binaryPath is empty, FindBinary is used.
func NewManager(ctx context.Context, dataDir, binaryPath string) *Manager {
	if binaryPath == "" {
		binaryPath = FindBinary(dataDir)
	}
	return &Manager{
		binPath:    binaryPath,
		nodes:      make(map[string]*managedNode),
		httpClient: &http.Client{Timeout: 5 * time.Second},
		parentCtx:  ctx,
	}
}

// Status returns the current kernel availability and running state.
func (m *Manager) Status() Status {
	if m == nil {
		return Status{}
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return Status{
		Available:   m.binPath != "",
		Running:     m.running,
		BinaryPath:  m.binPath,
		ActiveNodes: len(m.nodes),
		LastError:   m.lastError,
	}
}

// Resolve turns any stored proxy address into an effective dialable proxy URL.
// Ordinary http/https/socks5/socks5h URLs pass through untouched; stored mihomo:// nodes are
// registered on the local meowx-core kernel and mapped to "socks5h://127.0.0.1:<port>".
func (m *Manager) Resolve(ctx context.Context, proxyID, rawAddress string) (string, error) {
	if !IsMihomoAddress(rawAddress) {
		return rawAddress, nil
	}
	if m == nil || m.binPath == "" {
		return "", ErrBinaryNotFound
	}
	return m.EnsureNode(ctx, proxyID, rawAddress)
}

// EnsureNode registers or updates a mihomo node and returns its dedicated loopback socks5h URL.
func (m *Manager) EnsureNode(ctx context.Context, proxyID, encodedURI string) (string, error) {
	key := proxyID
	if key == "" {
		// Reuse a single bounded slot for ad-hoc probes instead of leaking ports indefinitely.
		key = "adhoc_probe"
	}
	// Fast path: cache hit under shared read lock skips base64/JSON/URI decoding completely.
	m.mu.RLock()
	if !m.closed && m.running {
		if existing, ok := m.nodes[key]; ok && existing.encoded == encodedURI {
			url := existing.localURL()
			m.mu.RUnlock()
			return url, nil
		}
	}
	m.mu.RUnlock()

	node, err := Decode(encodedURI)
	if err != nil {
		return "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return "", ErrKernelFailed
	}
	if m.binPath == "" {
		return "", ErrBinaryNotFound
	}
	proxyID = key
	if existing, ok := m.nodes[proxyID]; ok && existing.encoded == encodedURI && m.running {
		return existing.localURL(), nil
	}
	prev, hadPrev := m.nodes[proxyID]
	port := 0
	socksUser, socksPass := "", ""
	if hadPrev {
		port = prev.localPort
		socksUser = prev.socksUser
		socksPass = prev.socksPass
	}
	if port == 0 {
		p, err := allocLoopbackPort()
		if err != nil {
			return "", err
		}
		port = p
	}
	if socksUser == "" || socksPass == "" {
		rawCred := make([]byte, 24)
		_, _ = rand.Read(rawCred)
		socksUser = "u" + hex.EncodeToString(rawCred[:8])
		socksPass = hex.EncodeToString(rawCred[8:])
	}
	safeName := sanitizeNodeID(proxyID)
	nextNode := &managedNode{
		id:         proxyID,
		encoded:    encodedURI,
		proxyMap:   node.Config,
		localPort:  port,
		proxyName:  "node_" + safeName,
		listenName: "in_" + safeName,
		socksUser:  socksUser,
		socksPass:  socksPass,
	}
	m.nodes[proxyID] = nextNode
	if err := m.syncLocked(ctx); err != nil {
		if hadPrev {
			m.nodes[proxyID] = prev
		} else {
			delete(m.nodes, proxyID)
		}
		m.lastError = err.Error()
		return "", err
	}
	m.lastError = ""
	return nextNode.localURL(), nil
}

func (n *managedNode) localURL() string {
	if n.socksUser != "" && n.socksPass != "" {
		return fmt.Sprintf("socks5h://%s:%s@127.0.0.1:%d", n.socksUser, n.socksPass, n.localPort)
	}
	return fmt.Sprintf("socks5h://127.0.0.1:%d", n.localPort)
}

// RemoveNode unregisters a deleted proxy node and hot-reloads the kernel if running.
func (m *Manager) RemoveNode(ctx context.Context, proxyID string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.nodes[proxyID]; !ok {
		return
	}
	delete(m.nodes, proxyID)
	if m.running {
		if err := m.syncLocked(ctx); err != nil {
			m.lastError = err.Error()
		}
	}
}

// Close stops the supervised meowx-core process and removes its temporary working directory.
func (m *Manager) Close() {
	if m == nil {
		return
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	cancel := m.cancelProc
	cmd := m.cmd
	exited := m.procExited
	workDir := m.workDir
	m.running = false
	m.mu.Unlock()

	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Signal(syscall.SIGTERM)
	}
	if cancel != nil {
		cancel()
	}
	if exited != nil {
		select {
		case <-exited:
		case <-time.After(3 * time.Second):
			if cmd != nil && cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			<-exited
		}
	}
	if workDir != "" {
		_ = os.RemoveAll(workDir)
	}
}

func (m *Manager) syncLocked(ctx context.Context) error {
	if m.workDir == "" {
		dir, err := os.MkdirTemp("", "sublane-meowx-*")
		if err != nil {
			return err
		}
		_ = os.Chmod(dir, 0o700)
		m.workDir = dir
		m.configPath = filepath.Join(dir, "config.yaml")
	}
	if m.ctrlPort == 0 {
		p, err := allocLoopbackPort()
		if err != nil {
			return err
		}
		m.ctrlPort = p
	}
	if m.secret == "" {
		raw := make([]byte, 24)
		_, _ = rand.Read(raw)
		m.secret = hex.EncodeToString(raw)
	}
	yamlBytes, err := m.renderConfigYAML()
	if err != nil {
		return err
	}
	if err := os.WriteFile(m.configPath, yamlBytes, 0o600); err != nil {
		return err
	}
	if !m.running {
		return m.startLocked(ctx)
	}
	if err := m.reloadLocked(ctx); err != nil {
		// If the controller reload fails (e.g. process crashed), restart cleanly.
		slog.Warn("meowx-core hot reload failed, restarting kernel", "error", err)
		m.stopLocked()
		return m.startLocked(ctx)
	}
	return nil
}

func (m *Manager) renderConfigYAML() ([]byte, error) {
	ids := make([]string, 0, len(m.nodes))
	for id := range m.nodes {
		ids = append(ids, id)
	}
	slices.Sort(ids)

	proxies := make([]map[string]any, 0, len(ids))
	listeners := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		n := m.nodes[id]
		pm := sanitizeProxyConfig(n.proxyMap)
		pm["name"] = n.proxyName
		proxies = append(proxies, pm)
		listener := map[string]any{
			"name":   n.listenName,
			"type":   "socks",
			"port":   n.localPort,
			"listen": "127.0.0.1",
			"proxy":  n.proxyName,
			"udp":    true,
		}
		if n.socksUser != "" && n.socksPass != "" {
			listener["users"] = []map[string]string{{
				"username": n.socksUser,
				"password": n.socksPass,
			}}
		}
		listeners = append(listeners, listener)
	}
	doc := map[string]any{
		"mixed-port":          0,
		"allow-lan":           false,
		"bind-address":        "127.0.0.1",
		"mode":                "rule",
		"log-level":           "warning",
		"external-controller": fmt.Sprintf("127.0.0.1:%d", m.ctrlPort),
		"secret":              m.secret,
		"dns": map[string]any{
			"enable":        true,
			"enhanced-mode": "normal",
			"respect-rules": false,
			"nameserver":    []string{"https://1.1.1.1/dns-query", "https://8.8.8.8/dns-query"},
		},
		"proxies":   proxies,
		"listeners": listeners,
		// Each per-node SOCKS listener pins SpecialProxy (bypassing rules); fail closed for any
		// unexpected unmatched traffic so meowx-core never falls back to host DIRECT IPv4/IPv6.
		"rules": []string{"MATCH,REJECT"},
	}
	return yaml.Marshal(doc)
}

func (m *Manager) startLocked(ctx context.Context) error {
	baseCtx := m.parentCtx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	procCtx, cancel := context.WithCancel(baseCtx)
	cmd := exec.CommandContext(procCtx, m.binPath, "-d", m.workDir, "-f", m.configPath)
	stderr := newRingBuffer(16 << 10)
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		cancel()
		return fmt.Errorf("%w: %v", ErrKernelFailed, err)
	}
	exited := make(chan struct{})
	m.cmd = cmd
	m.cancelProc = cancel
	m.procExited = exited
	m.running = true

	go func() {
		_ = cmd.Wait()
		// Close exited BEFORE acquiring m.mu so stopLocked()/startLocked() waiting on <-exited
		// while holding m.mu can never deadlock (AB-BA inversion).
		close(exited)
		m.mu.Lock()
		if m.cmd == cmd {
			m.running = false
		}
		m.mu.Unlock()
	}()

	// Wait up to 5 seconds for external-controller readiness.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-exited:
			return fmt.Errorf("%w: exited early: %s", ErrKernelFailed, strings.TrimSpace(stderr.String()))
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if m.pingController(ctx) {
			return nil
		}
		time.Sleep(80 * time.Millisecond)
	}
	return fmt.Errorf("%w: controller readiness timeout", ErrKernelFailed)
}

func (m *Manager) stopLocked() {
	if m.cmd != nil && m.cmd.Process != nil {
		_ = m.cmd.Process.Signal(syscall.SIGTERM)
	}
	if m.cancelProc != nil {
		m.cancelProc()
	}
	if m.procExited != nil {
		select {
		case <-m.procExited:
		case <-time.After(2 * time.Second):
			if m.cmd != nil && m.cmd.Process != nil {
				_ = m.cmd.Process.Kill()
			}
			<-m.procExited
		}
	}
	m.running = false
	m.cmd = nil
	m.cancelProc = nil
	m.procExited = nil
}

func (m *Manager) pingController(ctx context.Context) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/version", m.ctrlPort), nil)
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+m.secret)
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func (m *Manager) reloadLocked(ctx context.Context) error {
	payload, _ := json.Marshal(map[string]string{"path": m.configPath})
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, fmt.Sprintf("http://127.0.0.1:%d/configs?force=true", m.ctrlPort), bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+m.secret)
	req.Header.Set("Content-Type", "application/json")
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("reload HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return nil
}

func allocLoopbackPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port, nil
}

func sanitizeNodeID(id string) string {
	var b strings.Builder
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "default"
	}
	return b.String()
}
