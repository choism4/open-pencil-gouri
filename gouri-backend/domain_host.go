package main

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/choism4/gouri/pkg/ipc"
)

const (
	mcpClientTokenContext = "openpencil-mcp-client-token-v1"
	permissionWindowLabel = "permission"
	permissionChangedEvt  = "permission:changed"
	publicNpmRegistry     = "--registry=https://registry.npmjs.org"
)

type EditorTokens struct {
	AppToken    string `json:"appToken"`
	ClientToken string `json:"clientToken"`
	Port        uint16 `json:"port"`
}

type mcpTokens struct {
	server string
	client string
	app    string
}

func generateMCPTokens() (*mcpTokens, error) {
	randHex := func() (string, error) {
		var b [32]byte
		if _, err := rand.Read(b[:]); err != nil {
			return "", err
		}
		return hex.EncodeToString(b[:]), nil
	}
	srv, err := randHex()
	if err != nil {
		return nil, err
	}
	appTok, err := randHex()
	if err != nil {
		return nil, err
	}
	return &mcpTokens{
		server: srv,
		client: deriveMCPClientToken(srv),
		app:    appTok,
	}, nil
}

func deriveMCPClientToken(serverToken string) string {
	mac := hmac.New(sha256.New, []byte(serverToken))
	_, _ = mac.Write([]byte(mcpClientTokenContext))
	return hex.EncodeToString(mac.Sum(nil))
}

type PermissionQuestion struct {
	ID     uint64 `json:"id"`
	Kind   string `json:"kind"`
	Agent  string `json:"agent,omitempty"`
	Params any    `json:"params,omitempty"`
	Mode   string `json:"mode,omitempty"`
	Client string `json:"client,omitempty"`
	Tool   string `json:"tool,omitempty"`
	Write  bool   `json:"write,omitempty"`
	Path   string `json:"path,omitempty"`
}

type pendingPermission struct {
	shown   PermissionQuestion
	process uint32
	reply   chan *string
}

type runningProcess struct {
	id      uint32
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	chanID  uint64
	winLbl  string
	isMCP   bool
	mu      sync.Mutex
}

type mcpRunState struct {
	id     uint32
	tokens *mcpTokens
	port   uint16
}

type HostState struct {
	mu           sync.Mutex
	capabilities DesktopCapabilities
	agents       *AgentsState
	app          AppHost

	nextProcID atomic.Uint32
	procs      map[uint32]*runningProcess
	mcpRun     *mcpRunState

	permMu     sync.Mutex
	nextPermID atomic.Uint64
	perms      []*pendingPermission
}

func NewHostState(caps DesktopCapabilities, agents *AgentsState) *HostState {
	return &HostState{
		capabilities: caps,
		agents:       agents,
		procs:        make(map[uint32]*runningProcess),
	}
}

func (h *HostState) SetApp(app AppHost) {
	h.mu.Lock()
	h.app = app
	h.mu.Unlock()
}

func (h *HostState) RegisterHandlers(r *ipc.Router) {
	r.Bind("host_start", h.handleHostStart)
	r.Bind("host_write", h.handleHostWrite)
	r.Bind("host_kill", h.handleHostKill)
	r.Bind("mcp_tokens", h.handleMCPTokens)
	r.Bind("permission_questions", h.handlePermissionQuestions)
	r.Bind("permission_answer", h.handlePermissionAnswer)
}

func (h *HostState) StopAll(keepMCP bool) {
	h.mu.Lock()
	var toStop []*runningProcess
	for id, p := range h.procs {
		if keepMCP && p.isMCP {
			continue
		}
		toStop = append(toStop, p)
		delete(h.procs, id)
	}
	if !keepMCP {
		h.mcpRun = nil
	}
	h.mu.Unlock()

	for _, p := range toStop {
		if p.stdin != nil {
			_ = p.stdin.Close()
		}
		if p.cmd != nil && p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
		}
	}
}

func (h *HostState) checkHostEditor(ctx context.Context) error {
	if !h.capabilities.HostProcesses {
		return errors.New("This package of OpenPencil does not start other programs.")
	}
	if ipc.WindowLabelFromContext(ctx) != "main" {
		return errors.New("Only the editor starts programs.")
	}
	return nil
}

type resolvedProgram struct {
	exe   string
	args  []string
	env   map[string]string
	cwd   string
	isMCP bool
	port  uint16
}

func resolveProgramSpec(raw json.RawMessage, workspace string) (*resolvedProgram, error) {
	var base struct {
		Kind            string `json:"kind"`
		Agent           string `json:"agent"`
		Manager         string `json:"manager"`
		Package         *struct {
			Kind    string `json:"kind"`
			Agent   string `json:"agent"`
			Version string `json:"version"`
		} `json:"package"`
		Port            uint16   `json:"port"`
		TokenlessClient bool     `json:"tokenlessClients"`
		Root            string   `json:"root"`
		DisabledTools   []string `json:"disabledTools"`
		Scope           string   `json:"scope"`
		APIKey          *string  `json:"apiKey"`
		AgentDir        *string  `json:"agentDir"`
	}
	if err := json.Unmarshal(raw, &base); err != nil {
		return nil, err
	}
	switch base.Kind {
	case "agent":
		switch base.Agent {
		case "claude-code":
			return &resolvedProgram{exe: "claude-agent-acp", cwd: workspace}, nil
		case "codex":
			return &resolvedProgram{exe: "codex-acp", cwd: workspace}, nil
		case "gemini-cli":
			return &resolvedProgram{exe: "gemini", args: []string{"--acp"}, cwd: workspace}, nil
		case "antigravity":
			return &resolvedProgram{exe: "agy", args: []string{"acp", "--process-per-session"}, cwd: workspace}, nil
		case "cursor":
			return &resolvedProgram{exe: "cursor-agent", args: []string{"acp"}, cwd: workspace}, nil
		case "grok-build":
			return &resolvedProgram{exe: "grok", args: []string{"agent", "stdio"}, cwd: workspace}, nil
		default:
			return nil, fmt.Errorf("unknown agent: %s", base.Agent)
		}
	case "signIn":
		if base.Agent == "claude-code" {
			return &resolvedProgram{exe: "claude-agent-acp", args: []string{"--cli", "auth", "login", "--claudeai"}}, nil
		}
		return nil, fmt.Errorf("%s signs in through ACP.", base.Agent)
	case "install":
		if base.Package == nil {
			return nil, errors.New("missing package")
		}
		var pkgSpec string
		switch base.Package.Kind {
		case "adapter":
			switch base.Package.Agent {
			case "claude-code":
				pkgSpec = "@agentclientprotocol/claude-agent-acp"
			case "codex":
				pkgSpec = "@agentclientprotocol/codex-acp"
			default:
				return nil, fmt.Errorf("%s needs no adapter.", base.Package.Agent)
			}
		case "mcp":
			pkgSpec = "@open-pencil/mcp@" + base.Package.Version
		case "harness":
			pkgSpec = "@open-pencil/harness@" + base.Package.Version
		default:
			return nil, fmt.Errorf("unknown package kind: %s", base.Package.Kind)
		}
		switch base.Manager {
		case "npm":
			return &resolvedProgram{exe: "npm", args: []string{"install", "--global", pkgSpec, publicNpmRegistry}}, nil
		case "bun":
			if base.Package.Kind == "adapter" {
				return nil, errors.New("Agent adapters install with npm.")
			}
			return &resolvedProgram{exe: "bun", args: []string{"add", "--global", pkgSpec, publicNpmRegistry}}, nil
		default:
			return nil, fmt.Errorf("unknown package manager: %s", base.Manager)
		}
	case "mcpServer":
		port := base.Port
		if envPort := strings.TrimSpace(os.Getenv("OPENPENCIL_MCP_PORT")); envPort != "" {
			if p, err := strconv.Atoi(envPort); err == nil && p >= 1024 && p <= 65535 {
				port = uint16(p)
			}
		}
		if port < 1024 {
			return nil, fmt.Errorf("%d is not a port between 1024 and 65535.", port)
		}
		if !filepath.IsAbs(base.Root) {
			return nil, errors.New("The MCP folder must be a folder that exists.")
		}
		if fi, err := os.Stat(base.Root); err != nil || !fi.IsDir() {
			return nil, errors.New("The MCP folder must be a folder that exists.")
		}
		tokenless := "0"
		if base.TokenlessClient {
			tokenless = "1"
		}
		scope := base.Scope
		if scope != "selection" {
			scope = "document"
		}
		env := map[string]string{
			"PORT":                               strconv.Itoa(int(port)),
			"OPENPENCIL_MCP_CONSENT":             "stdio",
			"OPENPENCIL_MCP_CORS_ORIGIN":         "gouri://localhost",
			"OPENPENCIL_MCP_TCP":                 "1",
			"OPENPENCIL_MCP_ROOT":                base.Root,
			"OPENPENCIL_MCP_APP_TIMEOUT_MS":      "30000",
			"OPENPENCIL_MCP_EXIT_ON_STDIN_CLOSE": "1",
			"OPENPENCIL_MCP_DISABLED_TOOLS":      strings.Join(base.DisabledTools, ","),
			"OPENPENCIL_MCP_TOKENLESS_CLIENTS":   tokenless,
			"OPENPENCIL_MCP_SCOPE":               scope,
		}
		return &resolvedProgram{exe: "openpencil-mcp-http", env: env, isMCP: true, port: port}, nil
	case "harness":
		env := map[string]string{}
		if base.APIKey != nil && base.AgentDir != nil {
			return nil, errors.New("The harness signs in with an API key or an absolute Pi folder.")
		}
		if base.APIKey != nil {
			env["OPENPENCIL_HARNESS_API_KEY"] = *base.APIKey
		}
		if base.AgentDir != nil {
			if !filepath.IsAbs(*base.AgentDir) {
				return nil, errors.New("The harness signs in with an API key or an absolute Pi folder.")
			}
			env["OPENPENCIL_HARNESS_AGENT_DIR"] = *base.AgentDir
		}
		return &resolvedProgram{exe: "openpencil-harness", env: env}, nil
	default:
		return nil, fmt.Errorf("unknown program kind: %s", base.Kind)
	}
}

func (h *HostState) sendHostEvent(winLabel string, chanID uint64, evt map[string]any) {
	if chanID == 0 {
		return
	}
	h.mu.Lock()
	app := h.app
	h.mu.Unlock()
	if app == nil {
		return
	}
	if js, err := ipc.FormatChannelCallJS(chanID, evt); err == nil {
		_ = app.EvalWindow(winLabel, js)
	}
}

func (h *HostState) handleHostStart(ctx context.Context, payload json.RawMessage) (any, error) {
	if err := h.checkHostEditor(ctx); err != nil {
		return nil, err
	}
	var args struct {
		Program json.RawMessage `json:"program"`
		Events  string          `json:"events"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, err
	}
	chanID, _ := ipc.ParseChannelID(args.Events)
	winLabel := ipc.WindowLabelFromContext(ctx)

	workspace, err := h.agents.workspaceDir()
	if err != nil {
		return nil, err
	}
	spec, err := resolveProgramSpec(args.Program, workspace)
	if err != nil {
		return nil, err
	}
	searchPath := augmentSearchPath(os.Getenv("PATH"))
	exePath := lookPathIn(spec.exe, searchPath)
	if exePath == "" {
		return nil, fmt.Errorf("%s is not installed.", spec.exe)
	}

	var tokens *mcpTokens
	if spec.isMCP {
		tokens, err = generateMCPTokens()
		if err != nil {
			return nil, err
		}
	}

	cmd := exec.Command(exePath, spec.args...)
	if spec.cwd != "" {
		cmd.Dir = spec.cwd
	}
	envList := make([]string, 0, len(os.Environ())+len(spec.env)+4)
	for _, kv := range os.Environ() {
		if spec.isMCP && strings.HasPrefix(kv, "OPENPENCIL_MCP_") {
			continue
		}
		if strings.HasPrefix(kv, "PATH=") {
			continue
		}
		envList = append(envList, kv)
	}
	envList = append(envList, "PATH="+searchPath)
	for k, v := range spec.env {
		envList = append(envList, k+"="+v)
	}
	if tokens != nil {
		envList = append(envList,
			"OPENPENCIL_MCP_AUTH_TOKEN="+tokens.server,
			"OPENPENCIL_MCP_APP_TOKEN="+tokens.app,
		)
	}
	cmd.Env = envList

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}

	id := h.nextProcID.Add(1)
	proc := &runningProcess{
		id:     id,
		cmd:    cmd,
		stdin:  stdinPipe,
		chanID: chanID,
		winLbl: winLabel,
		isMCP:  spec.isMCP,
	}

	h.mu.Lock()
	h.procs[id] = proc
	if spec.isMCP && tokens != nil {
		h.mcpRun = &mcpRunState{id: id, tokens: tokens, port: spec.port}
	}
	h.mu.Unlock()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		sc := bufio.NewScanner(stdoutPipe)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for sc.Scan() {
			h.sendHostEvent(winLabel, chanID, map[string]any{"type": "stdout", "data": sc.Text() + "\n"})
		}
	}()
	go func() {
		defer wg.Done()
		sc := bufio.NewScanner(stderrPipe)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for sc.Scan() {
			h.sendHostEvent(winLabel, chanID, map[string]any{"type": "stderr", "data": sc.Text() + "\n"})
		}
	}()
	go func() {
		wg.Wait()
		waitErr := cmd.Wait()
		var codePtr *int
		if cmd.ProcessState != nil {
			c := cmd.ProcessState.ExitCode()
			codePtr = &c
		} else if waitErr == nil {
			z := 0
			codePtr = &z
		}
		h.mu.Lock()
		delete(h.procs, id)
		if h.mcpRun != nil && h.mcpRun.id == id {
			h.mcpRun = nil
		}
		h.mu.Unlock()
		h.sendHostEvent(winLabel, chanID, map[string]any{"type": "close", "code": codePtr, "signal": nil})
	}()

	return id, nil
}

func (h *HostState) handleHostWrite(ctx context.Context, payload json.RawMessage) (any, error) {
	if err := h.checkHostEditor(ctx); err != nil {
		return nil, err
	}
	var args struct {
		ID   uint32 `json:"id"`
		Data string `json:"data"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, err
	}
	h.mu.Lock()
	proc := h.procs[args.ID]
	h.mu.Unlock()
	if proc == nil {
		return nil, errors.New("The program has stopped.")
	}
	if proc.isMCP {
		return nil, errors.New("The MCP server takes no input from the editor.")
	}
	proc.mu.Lock()
	_, err := io.WriteString(proc.stdin, args.Data)
	proc.mu.Unlock()
	return nil, err
}

func (h *HostState) handleHostKill(ctx context.Context, payload json.RawMessage) (any, error) {
	if err := h.checkHostEditor(ctx); err != nil {
		return nil, err
	}
	var args struct {
		ID uint32 `json:"id"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, err
	}
	h.mu.Lock()
	proc := h.procs[args.ID]
	delete(h.procs, args.ID)
	if h.mcpRun != nil && h.mcpRun.id == args.ID {
		h.mcpRun = nil
	}
	h.mu.Unlock()
	if proc != nil {
		if proc.stdin != nil {
			_ = proc.stdin.Close()
		}
		if proc.cmd != nil && proc.cmd.Process != nil {
			_ = proc.cmd.Process.Kill()
		}
	}
	return nil, nil
}

func (h *HostState) handleMCPTokens(ctx context.Context, _ json.RawMessage) (any, error) {
	if err := h.checkHostEditor(ctx); err != nil {
		return nil, err
	}
	h.mu.Lock()
	run := h.mcpRun
	h.mu.Unlock()
	if run == nil || run.tokens == nil {
		return nil, nil
	}
	return EditorTokens{
		AppToken:    run.tokens.app,
		ClientToken: run.tokens.client,
		Port:        run.port,
	}, nil
}

func (h *HostState) handlePermissionQuestions(ctx context.Context, _ json.RawMessage) (any, error) {
	if ipc.WindowLabelFromContext(ctx) != permissionWindowLabel {
		return nil, errors.New("Only the permission window answers agents.")
	}
	h.permMu.Lock()
	defer h.permMu.Unlock()
	out := make([]PermissionQuestion, 0, len(h.perms))
	for _, p := range h.perms {
		out = append(out, p.shown)
	}
	return out, nil
}

func (h *HostState) handlePermissionAnswer(ctx context.Context, payload json.RawMessage) (any, error) {
	if ipc.WindowLabelFromContext(ctx) != permissionWindowLabel {
		return nil, errors.New("Only the permission window answers agents.")
	}
	var args struct {
		ID     uint64  `json:"id"`
		Option *string `json:"option"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, err
	}
	h.permMu.Lock()
	var matched *pendingPermission
	kept := make([]*pendingPermission, 0, len(h.perms))
	for _, p := range h.perms {
		if p.shown.ID == args.ID && matched == nil {
			matched = p
		} else {
			kept = append(kept, p)
		}
	}
	h.perms = kept
	empty := len(h.perms) == 0
	h.permMu.Unlock()

	if matched != nil && matched.reply != nil {
		select {
		case matched.reply <- args.Option:
		default:
		}
	}
	h.mu.Lock()
	app := h.app
	h.mu.Unlock()
	if app != nil {
		_ = app.EmitTo(permissionWindowLabel, permissionChangedEvt, nil)
		if empty {
			_ = app.HideWindow(permissionWindowLabel)
		}
	}
	return nil, nil
}
