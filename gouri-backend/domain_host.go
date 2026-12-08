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

	"github.com/choism4/gouri/pkg/core"
	"github.com/choism4/gouri/pkg/ipc"
)

const (
	mcpClientTokenContext = "openpencil-mcp-client-token-v1"
	permissionWindowLabel = "permission"
	permissionChangedEvt  = "permission:changed"
	publicNpmRegistry     = "--registry=https://registry.npmjs.org"
	ownMCPServerName      = "open-pencil"
	ownACPRequestPrefix   = "openpencil-"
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
	session string
	reply   chan *string
}

type mcpConsentRequest struct {
	Type   string  `json:"type"`
	ID     uint64  `json:"id"`
	Tool   string  `json:"tool"`
	Access string  `json:"access"`
	Path   string  `json:"path"`
	Client *string `json:"client"`
}

type runningProcess struct {
	id     uint32
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	chanID uint64
	winLbl string
	isMCP  bool
	agent  string
	gate   *acpGate
	mu     sync.Mutex
}

func (p *runningProcess) writeLine(line string) error {
	if p == nil || p.stdin == nil {
		return errors.New("The program has stopped.")
	}
	if !strings.HasSuffix(line, "\n") {
		line += "\n"
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	_, err := io.WriteString(p.stdin, line)
	return err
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
	grants       *FileGrantsState
	app          AppHost

	nextProcID atomic.Uint32
	procs      map[uint32]*runningProcess
	mcpRun     *mcpRunState

	permMu     sync.Mutex
	nextPermID atomic.Uint64
	perms      []*pendingPermission
	endedProcs map[uint32]bool
}

func NewHostState(caps DesktopCapabilities, agents *AgentsState, grants ...*FileGrantsState) *HostState {
	var fg *FileGrantsState
	if len(grants) > 0 {
		fg = grants[0]
	}
	return &HostState{
		capabilities: caps,
		agents:       agents,
		grants:       fg,
		procs:        make(map[uint32]*runningProcess),
		endedProcs:   make(map[uint32]bool),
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
		h.EndedProcess(p.id)
		if p.stdin != nil {
			_ = p.stdin.Close()
		}
		if p.cmd != nil && p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
		}
	}
}

func (h *HostState) currentMCPPort() uint16 {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.mcpRun != nil {
		return h.mcpRun.port
	}
	return 0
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
	exe          string
	args         []string
	env          map[string]string
	cwd          string
	isMCP        bool
	isACP        bool
	agentName    string
	refusesTools bool
	port         uint16
}

func resolveProgramSpec(raw json.RawMessage, workspace string) (*resolvedProgram, error) {
	var base struct {
		Kind            string `json:"kind"`
		Agent           string `json:"agent"`
		RefusesTools    bool   `json:"refusesTools"`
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
			return &resolvedProgram{exe: "claude-agent-acp", cwd: workspace, isACP: true, agentName: base.Agent, refusesTools: base.RefusesTools}, nil
		case "codex":
			return &resolvedProgram{exe: "codex-acp", cwd: workspace, isACP: true, agentName: base.Agent, refusesTools: base.RefusesTools}, nil
		case "gemini-cli":
			return &resolvedProgram{exe: "gemini", args: []string{"--acp"}, cwd: workspace, isACP: true, agentName: base.Agent, refusesTools: base.RefusesTools}, nil
		case "antigravity":
			return &resolvedProgram{exe: "agy", args: []string{"acp", "--process-per-session"}, cwd: workspace, isACP: true, agentName: base.Agent, refusesTools: base.RefusesTools}, nil
		case "cursor":
			return &resolvedProgram{exe: "cursor-agent", args: []string{"acp"}, cwd: workspace, isACP: true, agentName: base.Agent, refusesTools: base.RefusesTools}, nil
		case "grok-build":
			return &resolvedProgram{exe: "grok", args: []string{"agent", "stdio"}, cwd: workspace, isACP: true, agentName: base.Agent, refusesTools: base.RefusesTools}, nil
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
	var gate *acpGate
	if spec.isACP {
		gate = newACPGate(spec.agentName, workspace, spec.refusesTools, h.currentMCPPort)
	}
	proc := &runningProcess{
		id:     id,
		cmd:    cmd,
		stdin:  stdinPipe,
		chanID: chanID,
		winLbl: winLabel,
		isMCP:  spec.isMCP,
		agent:  spec.agentName,
		gate:   gate,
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
			h.processStdoutLine(proc, sc.Text())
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
		h.EndedProcess(id)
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

func parseMCPConsentRequest(line string) (mcpConsentRequest, bool) {
	var req mcpConsentRequest
	if err := json.Unmarshal([]byte(line), &req); err != nil {
		return mcpConsentRequest{}, false
	}
	if req.Type != "consent" || req.Tool == "" || req.Path == "" {
		return mcpConsentRequest{}, false
	}
	return req, true
}

func isMCPEditorFileTool(tool string) bool {
	switch tool {
	case "open_document", "save_document", "create_document", "close_document":
		return true
	default:
		return false
	}
}

func (h *HostState) processStdoutLine(proc *runningProcess, line string) {
	if proc.isMCP {
		if req, ok := parseMCPConsentRequest(line); ok {
			h.askAboutFile(proc, req)
			return
		}
		h.sendHostEvent(proc.winLbl, proc.chanID, map[string]any{"type": "stdout", "data": line + "\n"})
		return
	}
	if proc.gate != nil {
		action, outLine, ask := proc.gate.agentWrote(line)
		switch action {
		case acpForward:
			h.sendHostEvent(proc.winLbl, proc.chanID, map[string]any{"type": "stdout", "data": outLine + "\n"})
		case acpAnswer, acpSend:
			_ = proc.writeLine(outLine)
		case acpAsk:
			if ask != nil {
				h.askAboutTool(proc, ask)
			}
		case acpDrop:
		}
		return
	}
	h.sendHostEvent(proc.winLbl, proc.chanID, map[string]any{"type": "stdout", "data": line + "\n"})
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
	if proc.gate == nil {
		return nil, proc.writeLine(args.Data)
	}

	trimmed := strings.TrimSuffix(args.Data, "\n")
	for _, rawLine := range strings.Split(trimmed, "\n") {
		if strings.TrimSpace(rawLine) == "" {
			continue
		}
		action, lineOrAnswer, modeChange, cancelSession := proc.gate.editorWrote(rawLine)
		switch action {
		case acpEdForward:
			if err := proc.writeLine(lineOrAnswer); err != nil {
				return nil, err
			}
		case acpEdRefuse:
			if lineOrAnswer != "" {
				h.sendHostEvent(proc.winLbl, proc.chanID, map[string]any{"type": "stdout", "data": lineOrAnswer + "\n"})
			}
		case acpEdCancel:
			h.CancelPermissions(proc.id, cancelSession)
			if err := proc.writeLine(lineOrAnswer); err != nil {
				return nil, err
			}
		case acpEdConfirm:
			if modeChange != nil {
				h.confirmMode(proc, modeChange)
			}
		}
	}
	return nil, nil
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
	h.EndedProcess(args.ID)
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

func (h *HostState) AskPermission(question PermissionQuestion, processID uint32, session string) (uint64, <-chan *string) {
	id := h.nextPermID.Add(1)
	question.ID = id
	replyCh := make(chan *string, 1)

	h.permMu.Lock()
	if h.endedProcs[processID] {
		h.permMu.Unlock()
		replyCh <- nil
		return id, replyCh
	}
	h.perms = append(h.perms, &pendingPermission{
		shown:   question,
		process: processID,
		session: session,
		reply:   replyCh,
	})
	h.permMu.Unlock()

	h.showPermissionWindow()
	return id, replyCh
}

func (h *HostState) showPermissionWindow() {
	h.mu.Lock()
	app := h.app
	h.mu.Unlock()
	if app == nil {
		return
	}
	if app.WindowExists(permissionWindowLabel) {
		_ = app.EmitTo(permissionWindowLabel, permissionChangedEvt, nil)
		return
	}
	visible := false
	_, err := app.CreateWindow(core.WindowOptions{
		Label:       permissionWindowLabel,
		Title:       "OpenPencil",
		Width:       460,
		Height:      240,
		MinWidth:    380,
		MinHeight:   160,
		Resizable:   true,
		AlwaysOnTop: true,
		Center:      true,
		Visible:     &visible,
		URL:         "gouri://localhost/pages/permission.html",
	})
	if err != nil && !app.WindowExists(permissionWindowLabel) {
		h.RefuseAllPermissions()
		return
	}
	_ = app.EmitTo(permissionWindowLabel, permissionChangedEvt, nil)
}

func (h *HostState) EndedProcess(processID uint32) {
	h.permMu.Lock()
	h.endedProcs[processID] = true
	h.permMu.Unlock()
	h.CancelPermissions(processID, "")
}

func (h *HostState) CancelPermissions(processID uint32, session string) {
	h.settleWhere(nil, func(p *pendingPermission) bool {
		if p.process != processID {
			return false
		}
		return session == "" || p.session == session
	})
}

func (h *HostState) RefuseAllPermissions() {
	h.settleWhere(nil, func(_ *pendingPermission) bool { return true })
}

func (h *HostState) settleWhere(option *string, match func(*pendingPermission) bool) {
	h.permMu.Lock()
	var settled []*pendingPermission
	kept := make([]*pendingPermission, 0, len(h.perms))
	for _, p := range h.perms {
		if match(p) {
			settled = append(settled, p)
		} else {
			kept = append(kept, p)
		}
	}
	h.perms = kept
	empty := len(h.perms) == 0
	h.permMu.Unlock()

	if len(settled) == 0 {
		return
	}
	for _, p := range settled {
		if p.reply != nil {
			select {
			case p.reply <- option:
			default:
			}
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
}

func (h *HostState) askAboutFile(proc *runningProcess, req mcpConsentRequest) {
	clientName := ""
	if req.Client != nil {
		clientName = *req.Client
	}
	q := PermissionQuestion{
		Kind:   "file",
		Client: clientName,
		Tool:   req.Tool,
		Write:  req.Access == "write",
		Path:   req.Path,
	}
	_, replyCh := h.AskPermission(q, proc.id, "")
	go func() {
		opt := <-replyCh
		allowed := opt != nil
		if allowed && isMCPEditorFileTool(req.Tool) {
			if req.Access == "write" {
				if err := os.MkdirAll(filepath.Dir(req.Path), 0o755); err != nil {
					allowed = false
				}
			}
			if allowed && h.grants != nil {
				h.grants.Allow(req.Path)
			}
		}
		respBytes, _ := json.Marshal(map[string]any{
			"type":    "consent",
			"id":      req.ID,
			"allowed": allowed,
		})
		_ = proc.writeLine(string(respBytes))
	}()
}

func (h *HostState) askAboutTool(proc *runningProcess, ask *acpPermissionAsk) {
	q := PermissionQuestion{
		Kind:   "tool",
		Agent:  proc.agent,
		Params: ask.params,
	}
	qid, replyCh := h.AskPermission(q, proc.id, ask.sessionID)
	if proc.gate.turn(ask.sessionID) != ask.turn {
		h.settleWhere(nil, func(p *pendingPermission) bool { return p.shown.ID == qid })
	}
	h.sendHostEvent(proc.winLbl, proc.chanID, map[string]any{
		"type":    "permission",
		"id":      qid,
		"title":   ask.title,
		"waiting": true,
	})
	go func() {
		opt := <-replyCh
		h.sendHostEvent(proc.winLbl, proc.chanID, map[string]any{
			"type":    "permission",
			"id":      qid,
			"title":   ask.title,
			"waiting": false,
		})
		var chosen *string
		if proc.gate.turn(ask.sessionID) == ask.turn {
			if opt != nil {
				chosen = opt
			} else if ask.rejectOption != "" {
				r := ask.rejectOption
				chosen = &r
			}
		}
		answer := proc.gate.answer(ask.id, chosen)
		_ = proc.writeLine(answer)
	}()
}

func (h *HostState) confirmMode(proc *runningProcess, change *acpModeChange) {
	q := PermissionQuestion{
		Kind:  "mode",
		Agent: proc.agent,
		Mode:  change.mode,
	}
	qid, replyCh := h.AskPermission(q, proc.id, change.sessionID)
	if proc.gate.turn(change.sessionID) != change.turn {
		h.settleWhere(nil, func(p *pendingPermission) bool { return p.shown.ID == qid })
	}
	h.sendHostEvent(proc.winLbl, proc.chanID, map[string]any{
		"type":    "permission",
		"id":      qid,
		"title":   "",
		"waiting": true,
	})
	go func() {
		opt := <-replyCh
		h.sendHostEvent(proc.winLbl, proc.chanID, map[string]any{
			"type":    "permission",
			"id":      qid,
			"title":   "",
			"waiting": false,
		})
		if opt != nil && proc.gate.turn(change.sessionID) == change.turn {
			_ = proc.writeLine(change.line)
			return
		}
		if change.id != nil {
			errResp := jsonrpcErrorLine(change.id, -32000, "Mode switch was not allowed.")
			h.sendHostEvent(proc.winLbl, proc.chanID, map[string]any{"type": "stdout", "data": errResp + "\n"})
		}
	}()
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
	h.settleWhere(args.Option, func(p *pendingPermission) bool {
		return p.shown.ID == args.ID
	})
	return nil, nil
}

// ACP Gate (port of desktop/src/host/acp.rs)

type acpAgentAction int

const (
	acpForward acpAgentAction = iota
	acpAnswer
	acpAsk
	acpSend
	acpDrop
)

type acpEditorAction int

const (
	acpEdForward acpEditorAction = iota
	acpEdRefuse
	acpEdConfirm
	acpEdCancel
)

type acpPermissionAsk struct {
	id           json.RawMessage
	sessionID    string
	turn         uint64
	title        string
	rejectOption string
	params       map[string]any
}

type acpModeChange struct {
	line      string
	id        json.RawMessage
	mode      string
	sessionID string
	turn      uint64
}

type acpGate struct {
	mu           sync.Mutex
	agent        string
	workspace    string
	refusesTools bool
	mcpPortFn    func() uint16
	ownCalls     map[string]bool
	heldIDs      map[string]bool
	turns        map[string]uint64
	modeNames    map[string]string
}

func newACPGate(agent, workspace string, refusesTools bool, mcpPortFn func() uint16) *acpGate {
	return &acpGate{
		agent:        agent,
		workspace:    workspace,
		refusesTools: refusesTools,
		mcpPortFn:    mcpPortFn,
		ownCalls:     make(map[string]bool),
		heldIDs:      make(map[string]bool),
		turns:        make(map[string]uint64),
		modeNames:    make(map[string]string),
	}
}

func (g *acpGate) turn(sessionID string) uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.turns[sessionID]
}

func (g *acpGate) answer(id json.RawMessage, option *string) string {
	g.mu.Lock()
	delete(g.heldIDs, strings.TrimSpace(string(id)))
	g.mu.Unlock()
	if option != nil {
		return acpSelectedResponse(id, *option)
	}
	b, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result": map[string]any{
			"outcome": map[string]any{"outcome": "cancelled"},
		},
	})
	return string(b)
}

func acpSelectedResponse(id json.RawMessage, optionID string) string {
	b, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result": map[string]any{
			"outcome": map[string]any{
				"outcome":  "selected",
				"optionId": optionID,
			},
		},
	})
	return string(b)
}

func jsonrpcErrorLine(id json.RawMessage, code int, msg string) string {
	b, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error": map[string]any{
			"code":    code,
			"message": msg,
		},
	})
	return string(b)
}

func isOwnMCPToolCall(toolCall map[string]any) bool {
	if toolCall == nil {
		return false
	}
	meta, _ := toolCall["_meta"].(map[string]any)
	claudeCode, _ := meta["claudeCode"].(map[string]any)
	serverName, _ := claudeCode["serverName"].(string)
	if serverName == ownMCPServerName || strings.HasPrefix(serverName, ownMCPServerName+"_") {
		return true
	}
	if kind, _ := toolCall["kind"].(string); strings.HasPrefix(kind, "mcp__"+ownMCPServerName+"__") {
		return true
	}
	return false
}

func findACPOptionByKind(options []any, kind string) string {
	for _, raw := range options {
		m, _ := raw.(map[string]any)
		if k, _ := m["kind"].(string); k == kind {
			if id, _ := m["optionId"].(string); id != "" {
				return id
			}
		}
	}
	return ""
}

func isACPNeverAsksMode(agent, value string) bool {
	switch agent {
	case "claude-code":
		return value == "bypassPermissions" || value == "auto"
	case "codex":
		return value == "agent-full-access"
	case "gemini-cli":
		return value == "yolo"
	default:
		return false
	}
}

func (g *acpGate) agentWrote(line string) (acpAgentAction, string, *acpPermissionAsk) {
	var msg map[string]any
	if err := json.Unmarshal([]byte(line), &msg); err != nil {
		return acpForward, line, nil
	}
	method, _ := msg["method"].(string)
	if method == "" {
		return acpForward, line, nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()

	switch method {
	case "session/update":
		params, _ := msg["params"].(map[string]any)
		sessionID, _ := params["sessionId"].(string)
		update, _ := params["update"].(map[string]any)
		su, _ := update["sessionUpdate"].(string)
		if (su == "tool_call" || su == "tool_call_update") && isOwnMCPToolCall(update) {
			if callID, _ := update["toolCallId"].(string); callID != "" {
				g.ownCalls[sessionID+"\x00"+callID] = true
			}
		}
		return acpForward, line, nil

	case "session/request_permission":
		rawID, hasID := msg["id"]
		if !hasID || rawID == nil {
			return acpForward, line, nil
		}
		idBytes, _ := json.Marshal(rawID)
		params, _ := msg["params"].(map[string]any)
		sessionID, _ := params["sessionId"].(string)
		toolCall, _ := params["toolCall"].(map[string]any)
		callID, _ := toolCall["toolCallId"].(string)
		options, _ := params["options"].([]any)

		if g.ownCalls[sessionID+"\x00"+callID] || isOwnMCPToolCall(toolCall) {
			if opt := findACPOptionByKind(options, "allow_once"); opt != "" {
				return acpAnswer, acpSelectedResponse(idBytes, opt), nil
			}
		}
		rejectOpt := findACPOptionByKind(options, "reject_once")
		if g.refusesTools {
			if rejectOpt != "" {
				return acpAnswer, acpSelectedResponse(idBytes, rejectOpt), nil
			}
			b, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      json.RawMessage(idBytes),
				"result":  map[string]any{"outcome": map[string]any{"outcome": "cancelled"}},
			})
			return acpAnswer, string(b), nil
		}

		title, _ := toolCall["title"].(string)
		g.heldIDs[strings.TrimSpace(string(idBytes))] = true
		return acpAsk, "", &acpPermissionAsk{
			id:           json.RawMessage(idBytes),
			sessionID:    sessionID,
			turn:         g.turns[sessionID],
			title:        title,
			rejectOption: rejectOpt,
			params:       params,
		}
	}
	return acpForward, line, nil
}

func (g *acpGate) editorWrote(line string) (acpEditorAction, string, *acpModeChange, string) {
	var msg map[string]any
	if err := json.Unmarshal([]byte(line), &msg); err != nil {
		return acpEdRefuse, "", nil, ""
	}
	rawID, hasID := msg["id"]
	var idBytes json.RawMessage
	if hasID && rawID != nil {
		idBytes, _ = json.Marshal(rawID)
	}
	method, _ := msg["method"].(string)
	if method == "" {
		g.mu.Lock()
		held := hasID && g.heldIDs[strings.TrimSpace(string(idBytes))]
		g.mu.Unlock()
		if held {
			return acpEdRefuse, "", nil, ""
		}
		return acpEdForward, line, nil, ""
	}
	if idStr, ok := rawID.(string); ok && strings.HasPrefix(idStr, ownACPRequestPrefix) {
		return acpEdRefuse, jsonrpcErrorLine(idBytes, -32600, "Request ids starting with openpencil- are the app's own."), nil, ""
	}

	params, _ := msg["params"].(map[string]any)
	switch method {
	case "session/options":
		if params != nil {
			params["cwd"] = g.workspace
		}
		b, _ := json.Marshal(msg)
		return acpEdForward, string(b), nil, ""
	case "session/new", "session/load", "session/resume", "session/fork":
		if params == nil {
			return acpEdRefuse, jsonrpcErrorLine(idBytes, -32602, "A session request needs parameters."), nil, ""
		}
		if servers, ok := params["mcpServers"].([]any); ok {
			port := uint16(0)
			if g.mcpPortFn != nil {
				port = g.mcpPortFn()
			}
			for _, rawSrv := range servers {
				srv, _ := rawSrv.(map[string]any)
				tp, _ := srv["type"].(string)
				name, _ := srv["name"].(string)
				if tp != "http" && tp != "sse" {
					return acpEdRefuse, jsonrpcErrorLine(idBytes, -32602, fmt.Sprintf("Only HTTP MCP servers can be given to an agent, not %s.", name)), nil, ""
				}
				srvURL, _ := srv["url"].(string)
				if (name == ownMCPServerName || strings.HasPrefix(name, ownMCPServerName+"_")) &&
					!(name == ownMCPServerName && port > 0 && strings.Contains(srvURL, fmt.Sprintf(":%d", port))) {
					return acpEdRefuse, jsonrpcErrorLine(idBytes, -32602, fmt.Sprintf("Only OpenPencil's own MCP server can be named %s.", ownMCPServerName)), nil, ""
				}
			}
		}
		params["cwd"] = g.workspace
		params["_meta"] = map[string]any{
			"claudeCode": map[string]any{
				"options": map[string]any{
					"allowedTools": []string{"mcp__" + ownMCPServerName},
					"thinking":     map[string]any{"type": "adaptive", "display": "summarized"},
				},
			},
		}
		b, _ := json.Marshal(msg)
		return acpEdForward, string(b), nil, ""

	case "session/set_mode", "session/set_config_option":
		sessionID, _ := params["sessionId"].(string)
		modeVal, _ := params["modeId"].(string)
		if method == "session/set_config_option" {
			modeVal, _ = params["value"].(string)
		}
		if !isACPNeverAsksMode(g.agent, modeVal) {
			return acpEdForward, line, nil, ""
		}
		g.mu.Lock()
		turn := g.turns[sessionID]
		modeLabel := g.modeNames[modeVal]
		if modeLabel == "" {
			modeLabel = modeVal
		}
		g.mu.Unlock()
		return acpEdConfirm, "", &acpModeChange{
			line:      line,
			id:        idBytes,
			mode:      modeLabel,
			sessionID: sessionID,
			turn:      turn,
		}, ""

	case "session/cancel":
		sessionID, _ := params["sessionId"].(string)
		g.mu.Lock()
		g.turns[sessionID]++
		g.mu.Unlock()
		return acpEdCancel, line, nil, sessionID
	}

	return acpEdForward, line, nil, ""
}
