package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/choism4/gouri/pkg/core"
	"github.com/choism4/gouri/pkg/ipc"
	"github.com/klauspost/compress/zstd"
)

// All 57 macOS production #[tauri::command] handlers from desktop/src/lib.rs.
var expectedMacOSCommands = []string{
	"agent_lookup",
	"agent_workspace",
	"allow_save_partial",
	"cancel_http_request",
	"cancel_web_page_render",
	"chatgpt_oauth_cancel",
	"chatgpt_oauth_listen",
	"chatgpt_oauth_wait",
	"check_for_update",
	"clipboard_image_files",
	"compress_fig_canvas",
	"credential_access_paused",
	"credential_read",
	"credential_remove",
	"credential_retry_access",
	"credential_status",
	"credential_store_availability",
	"credential_write",
	"family_font_files",
	"font_files",
	"host_kill",
	"host_start",
	"host_write",
	"mcp_lookup",
	"mcp_tokens",
	"memory_pressure",
	"missing_recent_files",
	"native_menu_checked",
	"open_external_url",
	"open_updater_window",
	"path_matches_suffix",
	"permission_answer",
	"permission_questions",
	"project_skill_folders",
	"proxy_http_request",
	"read_clipboard_image_file",
	"read_document_asset",
	"read_font_file",
	"render_web_page",
	"set_compact_window_frame",
	"set_native_menu_bar_shown",
	"set_native_menu_checked",
	"set_native_menu_disabled",
	"set_native_menu_features",
	"set_recent_files",
	"sf_symbols_catalogue",
	"sf_symbols_render",
	"sharing_disabled_by_env",
	"sketch_clipboard_layers",
	"skill_folder_file",
	"skill_folders",
	"system_accent_color",
	"take_last_panic",
	"take_pending_cloud_links",
	"take_pending_open",
	"take_pending_rooms",
	"webview_version",
}

func invokeRouter(router *ipc.Router, ctx context.Context, cmd string, payload json.RawMessage) (any, error) {
	resp := router.Handle(ctx, core.InvokeRequest{
		ID:   "test",
		Cmd:  cmd,
		Args: payload,
	})
	if resp.Error != "" {
		return nil, errors.New(resp.Error)
	}
	return resp.Data, nil
}

func decodeBinaryResp(t *testing.T, v any) []byte {
	t.Helper()
	m, ok := v.(map[string]string)
	if !ok {
		t.Fatalf("expected binary response map[string]string, got %T (%#v)", v, v)
	}
	b64, ok := m["__gouri_binary_b64__"]
	if !ok {
		t.Fatalf("missing __gouri_binary_b64__ key in %#v", m)
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatalf("decode binary response base64: %v", err)
	}
	return raw
}

func encodeRawBody(b []byte) json.RawMessage {
	raw, _ := json.Marshal(map[string]string{
		"__gouri_raw_b64__": base64.StdEncoding.EncodeToString(b),
	})
	return raw
}

func testBackendAndRouter(t *testing.T) (*AppBackend, *ipc.Router) {
	t.Helper()
	var cfg core.Config
	if err := json.Unmarshal(configBytes, &cfg); err != nil {
		t.Fatalf("unmarshal gouri.conf.json: %v", err)
	}
	dir := t.TempDir()
	backend, err := NewAppBackend(cfg, dir)
	if err != nil {
		t.Fatalf("NewAppBackend: %v", err)
	}
	router := ipc.NewRouter()
	if err := backend.RegisterAll(router, nil, cfg); err != nil {
		t.Fatalf("RegisterAll: %v", err)
	}
	return backend, router
}

func TestCommandParityAndZeroStubsZeroCgo(t *testing.T) {
	_, router := testBackendAndRouter(t)

	if len(expectedMacOSCommands) != 57 {
		t.Fatalf("expected 57 macOS commands, got %d", len(expectedMacOSCommands))
	}
	for _, cmd := range expectedMacOSCommands {
		if !router.Has(cmd) {
			t.Errorf("missing registered IPC command: %s", cmd)
		}
	}

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	forbidden := []string{
		`import "C"`,
		"not_yet_ported",
		"TODO(gouri-migrate)",
		"not implemented",
	}
	for _, ent := range entries {
		name := ent.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		src := string(raw)
		for _, bad := range forbidden {
			if strings.Contains(src, bad) {
				t.Errorf("%s contains forbidden marker %q", name, bad)
			}
		}
	}
}

func TestCapabilities(t *testing.T) {
	t.Setenv("OPENPENCIL_HOST_PROCESSES", "false")
	t.Setenv("OPENPENCIL_SELF_UPDATE", "0")
	caps := CapabilitiesFromEnv()
	if caps.HostProcesses {
		t.Fatalf("expected HostProcesses=false")
	}
	if caps.SelfUpdate {
		t.Fatalf("expected SelfUpdate=false")
	}
	script := caps.InitScript()
	if !strings.Contains(script, "__OPENPENCIL_DESKTOP_CAPABILITIES__") {
		t.Fatalf("unexpected init script: %s", script)
	}
}

func TestSystemCommands(t *testing.T) {
	backend, router := testBackendAndRouter(t)

	t.Setenv("OPENPENCIL_TELEMETRY", "0")
	res, err := invokeRouter(router, context.Background(), "sharing_disabled_by_env", nil)
	if err != nil || res != true {
		t.Fatalf("sharing_disabled_by_env = %v, %v; want true", res, err)
	}

	writePanicRecord(backend.appDataDir, PanicRecord{
		Message: "boom",
		Version: "0.8.0",
	})
	recAny, err := invokeRouter(router, context.Background(), "take_last_panic", nil)
	if err != nil {
		t.Fatalf("take_last_panic: %v", err)
	}
	rec, ok := recAny.(*PanicRecord)
	if !ok || rec == nil || rec.Message != "boom" {
		t.Fatalf("unexpected panic record: %#v", recAny)
	}
	recAny2, err := invokeRouter(router, context.Background(), "take_last_panic", nil)
	if err != nil || recAny2 != nil {
		t.Fatalf("expected second take_last_panic to be nil, got %#v, %v", recAny2, err)
	}

	if _, err := validateExternalURL("https://openpencil.dev/docs"); err != nil {
		t.Fatalf("valid https URL rejected: %v", err)
	}
	if _, err := validateExternalURL("javascript:alert(1)"); err == nil {
		t.Fatalf("javascript URL should be rejected")
	}

	if err := rememberCompactFrame(backend.appDataDir, false); err != nil {
		t.Fatalf("rememberCompactFrame(false): %v", err)
	}
	if _, err := os.Stat(filepath.Join(backend.appDataDir, systemFrameFile)); err != nil {
		t.Fatalf("expected system-window-frame marker file: %v", err)
	}
	if err := rememberCompactFrame(backend.appDataDir, true); err != nil {
		t.Fatalf("rememberCompactFrame(true): %v", err)
	}
	if _, err := os.Stat(filepath.Join(backend.appDataDir, systemFrameFile)); !os.IsNotExist(err) {
		t.Fatalf("expected system-window-frame marker removed on compact=true")
	}

	if runtime.GOOS == "darwin" {
		ver, err := invokeRouter(router, context.Background(), "webview_version", nil)
		if err != nil || ver == nil || ver == "" {
			t.Fatalf("webview_version on darwin = %v, %v", ver, err)
		}
	}
}

func TestLaunchAndDeepLinks(t *testing.T) {
	backend, router := testBackendAndRouter(t)

	// Path suffix matching
	okAny, err := invokeRouter(router, context.Background(), "path_matches_suffix", json.RawMessage(`{"candidate":"/tmp/work/design.fig","suffix":"work/design.fig"}`))
	if err != nil || okAny != true {
		t.Fatalf("path_matches_suffix = %v, %v", okAny, err)
	}

	// Open file queue
	f := filepath.Join(t.TempDir(), "sample.fig")
	if err := os.WriteFile(f, []byte("fig"), 0o644); err != nil {
		t.Fatal(err)
	}
	backend.launch.QueueOpenPaths([]string{f})
	pending, err := invokeRouter(router, context.Background(), "take_pending_open", nil)
	if err != nil {
		t.Fatalf("take_pending_open: %v", err)
	}
	files := pending.([]PendingOpenFile)
	if len(files) != 1 || files[0].Path != f {
		t.Fatalf("unexpected pending open files: %#v", files)
	}
	if !backend.grants.IsAllowed(f) {
		t.Fatalf("expected queued open file to be granted")
	}

	// Deep links: open file + cloud + oauth
	uOpen, _ := url.Parse("open-pencil://open?file=designs/hero.fig&node=1:2")
	relFile, node, err := parseOpenDeepLink(uOpen)
	if err != nil || relFile != "designs/hero.fig" || node == nil || *node != "1:2" {
		t.Fatalf("parseOpenDeepLink = %q, %v, %v", relFile, node, err)
	}

	uCloud, _ := url.Parse("open-pencil://cloud?url=https%3A%2F%2Fcloud.openpencil.dev%2Fshare%2F12345678-1234-1234-1234-1234567890ab#0123456789abcdef0123456789abcdef")
	cl, ok := parseCloudDeepLink(uCloud)
	if !ok || cl.Kind != "share" || cl.ID != "12345678-1234-1234-1234-1234567890ab" {
		t.Fatalf("parseCloudDeepLink = %#v, %v", cl, ok)
	}

	uOAuth, _ := url.Parse("open-pencil://oauth/github?code=abc&state=xyz")
	oa, ok := parseOAuthDeepLink(uOAuth)
	if !ok || oa.Provider != "github" || oa.Query != "?code=abc&state=xyz" {
		t.Fatalf("parseOAuthDeepLink = %#v, %v", oa, ok)
	}
}

func TestFilesGrantsAndFigZstdCompression(t *testing.T) {
	backend, router := testBackendAndRouter(t)
	ctx := ipc.WithWindowLabel(context.Background(), "main")

	workDir := t.TempDir()
	docPath := filepath.Join(workDir, "deck.fig")
	assetPath := filepath.Join(workDir, "images", "logo.png")
	if err := os.MkdirAll(filepath.Dir(assetPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(docPath, []byte("doc"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(assetPath, []byte("PNGDATA"), 0o644); err != nil {
		t.Fatal(err)
	}
	backend.grants.Allow(docPath)

	// allow_save_partial
	partialAny, err := invokeRouter(router, ctx, "allow_save_partial", json.RawMessage(`{"path":`+mustJSON(docPath)+`}`))
	if err != nil {
		t.Fatalf("allow_save_partial: %v", err)
	}
	if !strings.HasSuffix(partialAny.(string), ".saving") {
		t.Fatalf("unexpected partial path: %v", partialAny)
	}

	// read_document_asset (valid & traversal rejected)
	assetAny, err := invokeRouter(router, ctx, "read_document_asset", json.RawMessage(`{"document":`+mustJSON(docPath)+`,"relative":"images/logo.png"}`))
	if err != nil {
		t.Fatalf("read_document_asset: %v", err)
	}
	binData := decodeBinaryResp(t, assetAny)
	if string(binData) != "PNGDATA" {
		t.Fatalf("unexpected asset response: %q", binData)
	}
	travAny, err := invokeRouter(router, ctx, "read_document_asset", json.RawMessage(`{"document":`+mustJSON(docPath)+`,"relative":"../../etc/passwd"}`))
	if err != nil {
		t.Fatalf("read_document_asset traversal returned unexpected error: %v", err)
	}
	if travBytes := decodeBinaryResp(t, travAny); len(travBytes) != 0 {
		t.Fatalf("expected empty response on path traversal, got %d bytes", len(travBytes))
	}

	// missing_recent_files
	missingAny, err := invokeRouter(router, ctx, "missing_recent_files", json.RawMessage(`{"paths":[`+mustJSON(docPath)+`,"/nonexistent/openpencil-test-missing.fig"]}`))
	if err != nil {
		t.Fatalf("missing_recent_files: %v", err)
	}
	missing := missingAny.([]string)
	if len(missing) != 1 || missing[0] != "/nonexistent/openpencil-test-missing.fig" {
		t.Fatalf("unexpected missing recent files: %#v", missing)
	}

	// compress_fig_canvas round-trip (raw binary body + headers + zstd decompression)
	schema := []byte("schema-deflated-bytes")
	kiwi := []byte("kiwi-payload-bytes-repeated-kiwi-payload-bytes-repeated")
	rawBody := append(append([]byte{}, schema...), kiwi...)
	compCtx := ipc.WithHeaders(ctx, map[string]string{
		"x-fig-schema-length": "21",
		"x-fig-version":       "101",
		"x-fig-level":         "3",
		"x-fig-kind":          "design",
	})
	compAny, err := invokeRouter(router, compCtx, "compress_fig_canvas", encodeRawBody(rawBody))
	if err != nil {
		t.Fatalf("compress_fig_canvas: %v", err)
	}
	out := decodeBinaryResp(t, compAny)
	if !bytes.HasPrefix(out, []byte("fig-kiwi")) {
		t.Fatalf("expected fig-kiwi header, got %q", out[:8])
	}
	ver := binary.LittleEndian.Uint32(out[8:12])
	if ver != 101 {
		t.Fatalf("version = %d, want 101", ver)
	}
	schemaLen := binary.LittleEndian.Uint32(out[12:16])
	if int(schemaLen) != len(schema) {
		t.Fatalf("schemaLen = %d, want %d", schemaLen, len(schema))
	}
	zstdLen := binary.LittleEndian.Uint32(out[16+schemaLen : 20+schemaLen])
	compressed := out[20+schemaLen : 20+schemaLen+zstdLen]
	dec, err := zstd.NewReader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()
	decompressed, err := dec.DecodeAll(compressed, nil)
	if err != nil {
		t.Fatalf("zstd decode: %v", err)
	}
	if !bytes.Equal(decompressed, kiwi) {
		t.Fatalf("decompressed kiwi mismatch: got %q, want %q", decompressed, kiwi)
	}
}

func TestFonts(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("darwin system fonts test")
	}
	_, router := testBackendAndRouter(t)

	allAny, err := invokeRouter(router, context.Background(), "font_files", nil)
	if err != nil {
		t.Fatalf("font_files: %v", err)
	}
	fonts := allAny.([]FontFile)
	if len(fonts) == 0 {
		t.Fatalf("expected macOS system fonts > 0")
	}

	// Read header slice of first listed font
	first := fonts[0]
	readAny, err := invokeRouter(router, context.Background(), "read_font_file", json.RawMessage(`{"path":`+mustJSON(first.Path)+`,"ranges":[[0,16]]}`))
	if err != nil {
		t.Fatalf("read_font_file(%s): %v", first.Path, err)
	}
	bin := decodeBinaryResp(t, readAny)
	if len(bin) != 16 {
		t.Fatalf("expected 16 bytes from font slice, got %d", len(bin))
	}

	// Unlisted file must be rejected
	if _, err := invokeRouter(router, context.Background(), "read_font_file", json.RawMessage(`{"path":"/etc/hosts"}`)); err == nil {
		t.Fatalf("expected unlisted font path to be rejected")
	}
}

func TestNativeMenuState(t *testing.T) {
	_, router := testBackendAndRouter(t)

	if _, err := invokeRouter(router, context.Background(), "set_native_menu_features", json.RawMessage(`{"features":["rulers","minimap"]}`)); err != nil {
		t.Fatalf("set_native_menu_features: %v", err)
	}
	if _, err := invokeRouter(router, context.Background(), "set_native_menu_disabled", json.RawMessage(`{"ids":["edit-undo"]}`)); err != nil {
		t.Fatalf("set_native_menu_disabled: %v", err)
	}
	if _, err := invokeRouter(router, context.Background(), "set_native_menu_checked", json.RawMessage(`{"id":"view-rulers","checked":true}`)); err != nil {
		t.Fatalf("set_native_menu_checked: %v", err)
	}
	checked, err := invokeRouter(router, context.Background(), "native_menu_checked", json.RawMessage(`{"id":"view-rulers"}`))
	if err != nil || checked != true {
		t.Fatalf("native_menu_checked = %v, %v; want true", checked, err)
	}
}

type memoryCredBackend struct {
	data    map[string]string
	errCode string
}

func (m *memoryCredBackend) Exists(account string) (bool, string) {
	if m.errCode != "" {
		return false, m.errCode
	}
	_, ok := m.data[account]
	return ok, ""
}

func (m *memoryCredBackend) Read(account string) (*string, string) {
	if m.errCode != "" {
		return nil, m.errCode
	}
	v, ok := m.data[account]
	if !ok {
		return nil, ""
	}
	return &v, ""
}

func (m *memoryCredBackend) Write(account, value string) string {
	if m.errCode != "" {
		return m.errCode
	}
	m.data[account] = value
	return ""
}

func (m *memoryCredBackend) Remove(account string) string {
	if m.errCode != "" {
		return m.errCode
	}
	delete(m.data, account)
	return ""
}

func TestCredentialsAndPausedCircuitBreaker(t *testing.T) {
	mem := &memoryCredBackend{data: map[string]string{}}
	creds := NewCredentialsState(mem)
	r := ipc.NewRouter()
	creds.RegisterHandlers(r)

	// Uppercase ref must be rejected
	if _, err := invokeRouter(r, context.Background(), "credential_write", json.RawMessage(`{"reference":{"integrationId":"openai","profileId":"default","field":"apiKey"},"value":"sk-test-123"}`)); err == nil {
		t.Fatalf("expected uppercase segment rejection")
	}

	refJSON := `{"reference":{"integrationId":"openai","profileId":"default","field":"api-key"}}`
	if _, err := invokeRouter(r, context.Background(), "credential_write", json.RawMessage(`{"reference":{"integrationId":"openai","profileId":"default","field":"api-key"},"value":"sk-test-123"}`)); err != nil {
		t.Fatalf("credential_write: %v", err)
	}
	st, err := invokeRouter(r, context.Background(), "credential_status", json.RawMessage(refJSON))
	if err != nil || st != "configured" {
		t.Fatalf("credential_status = %v, %v", st, err)
	}
	val, err := invokeRouter(r, context.Background(), "credential_read", json.RawMessage(refJSON))
	if err != nil || val != "sk-test-123" {
		t.Fatalf("credential_read = %v, %v", val, err)
	}
	if _, err := invokeRouter(r, context.Background(), "credential_remove", json.RawMessage(refJSON)); err != nil {
		t.Fatalf("credential_remove: %v", err)
	}
	st2, err := invokeRouter(r, context.Background(), "credential_status", json.RawMessage(refJSON))
	if err != nil || st2 != "missing" {
		t.Fatalf("credential_status after remove = %v, %v", st2, err)
	}

	// Circuit breaker on locked keychain access
	mem.errCode = "locked"
	if _, err := invokeRouter(r, context.Background(), "credential_read", json.RawMessage(refJSON)); err == nil {
		t.Fatalf("expected locked error")
	}
	paused, err := invokeRouter(r, context.Background(), "credential_access_paused", nil)
	if err != nil || paused != true {
		t.Fatalf("expected paused=true, got %v, %v", paused, err)
	}
	mem.errCode = ""
	if _, err := invokeRouter(r, context.Background(), "credential_retry_access", nil); err != nil {
		t.Fatalf("credential_retry_access: %v", err)
	}
	paused2, _ := invokeRouter(r, context.Background(), "credential_access_paused", nil)
	if paused2 != false {
		t.Fatalf("expected paused=false after retry")
	}
}

func TestUpdatesSemverAndEmbeddedPubKey(t *testing.T) {
	if !strings.HasPrefix(strings.TrimSpace(updaterPubKey), "dW50cnVzdGVk") {
		t.Fatalf("embedded updater.key.pub does not look like a Minisign public key")
	}
	if got := updateChannelOf("0.8.0-nightly.1"); got != "nightly" {
		t.Fatalf("updateChannelOf nightly = %q", got)
	}
	if got := updateChannelOf("0.8.0"); got != "stable" {
		t.Fatalf("updateChannelOf stable = %q", got)
	}
	if !offersUpdate("stable", "0.8.0", "0.8.1") {
		t.Fatalf("expected 0.8.1 to be offered over 0.8.0")
	}
	if offersUpdate("stable", "0.8.1", "0.8.0") {
		t.Fatalf("expected downgrade 0.8.0 not to be offered over 0.8.1")
	}
}

func TestNetworkValidationAndProxy(t *testing.T) {
	if isPublicIP(net.ParseIP("127.0.0.1")) {
		t.Fatalf("loopback should not be public")
	}
	if isPublicIP(net.ParseIP("10.0.0.1")) {
		t.Fatalf("RFC1918 should not be public")
	}
	if !isPublicIP(net.ParseIP("1.1.1.1")) {
		t.Fatalf("1.1.1.1 should be public")
	}
	if _, err := validateWebPageURL("https://example.com"); err != nil {
		t.Fatalf("validateWebPageURL valid: %v", err)
	}
	if _, err := validateWebPageURL("file:///etc/passwd"); err == nil {
		t.Fatalf("file:// should be rejected")
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Test-Header", "ok")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("hello-proxy"))
	}))
	defer ts.Close()

	_, router := testBackendAndRouter(t)
	ctx := ipc.WithWindowLabel(context.Background(), "main")
	reqPayload := map[string]any{
		"request": map[string]any{
			"id":     "req-1",
			"url":    ts.URL,
			"method": "GET",
		},
		"onEvent": "__CHANNEL__:42",
	}
	headAny, err := invokeRouter(router, ctx, "proxy_http_request", json.RawMessage(mustJSON(reqPayload)))
	if err != nil {
		t.Fatalf("proxy_http_request: %v", err)
	}
	head := headAny.(ProxyHttpHead)
	if head.Status != 200 {
		t.Fatalf("proxy status = %d, want 200", head.Status)
	}
}

func TestAgentsSkillsAndHostMCPTokenVector(t *testing.T) {
	// Exact upstream Rust test vector for derive_mcp_client_token
	const want = "d7267ed82c48e0704fb08de43858fdfe4940fd726da056ad3c54ec716f33ad5f"
	if got := deriveMCPClientToken("server-token"); got != want {
		t.Fatalf("deriveMCPClientToken = %q, want %q", got, want)
	}

	// Skill folder scanning & traversal protection (must live under .agents/skills or .claude/skills)
	root := filepath.Join(t.TempDir(), ".agents", "skills")
	skillDir := filepath.Join(root, "figma-lint")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("# Figma Lint\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	folders := readSkillFolders(root)
	if len(folders) != 1 || folders[0].Name != "figma-lint" {
		t.Fatalf("readSkillFolders = %#v", folders)
	}
	content, err := readSkillFolderFile(skillDir, "SKILL.md")
	if err != nil || !strings.Contains(content, "Figma Lint") {
		t.Fatalf("readSkillFolderFile = %q, %v", content, err)
	}
	if _, err := readSkillFolderFile(skillDir, "../outside.txt"); err == nil {
		t.Fatalf("expected skill traversal error")
	}

	// Permission queue: main window must be rejected; permission window succeeds
	_, router := testBackendAndRouter(t)
	mainCtx := ipc.WithWindowLabel(context.Background(), "main")
	if _, err := invokeRouter(router, mainCtx, "permission_questions", nil); err == nil {
		t.Fatalf("expected permission_questions to reject main window")
	}
	permCtx := ipc.WithWindowLabel(context.Background(), permissionWindowLabel)
	qs, err := invokeRouter(router, permCtx, "permission_questions", nil)
	if err != nil {
		t.Fatalf("permission_questions: %v", err)
	}
	if list, ok := qs.([]PermissionQuestion); !ok || len(list) != 0 {
		t.Fatalf("expected empty permission questions, got %#v", qs)
	}
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}
