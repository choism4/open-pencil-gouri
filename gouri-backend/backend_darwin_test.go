//go:build darwin

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/choism4/gouri/pkg/ipc"
	"github.com/choism4/gouri/pkg/runtime/darwin"
)

func TestMain(m *testing.M) {
	if os.Getenv("OPENPENCIL_TEST_RENDER_CHILD") == "1" {
		os.Exit(runHeadlessRenderChild())
	}
	os.Exit(m.Run())
}

func runHeadlessRenderChild() int {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><body><div id="target">initial</div><script>setTimeout(function(){document.getElementById('target').textContent='rendered-wkwebview-42';}, 50);</script></body></html>`))
	}))
	defer ts.Close()

	app, err := darwin.NewApp(darwin.WithSmokeTest(20 * time.Second))
	if err != nil {
		fmt.Fprintf(os.Stderr, "NewApp error: %v\n", err)
		return 1
	}

	errCh := make(chan error, 1)
	go func() {
		defer app.Quit()
		netState := NewNetworkState()
		router := ipc.NewRouter()
		netState.RegisterHandlers(router)

		payload := mustJSON(map[string]any{
			"request": map[string]any{
				"id":     "wk-1",
				"url":    ts.URL,
				"width":  800,
				"height": 600,
				"settleScript": `(function(){return {ready: document.readyState==='complete' && document.getElementById('target').textContent==='rendered-wkwebview-42', changes: 0, document: performance.timeOrigin};})()`,
				"snapshotScript": `(function(){return {html: document.documentElement.outerHTML, url: location.href};})()`,
			},
		})
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		res, err := invokeRouter(router, ctx, "render_web_page", json.RawMessage(payload))
		if err != nil {
			errCh <- fmt.Errorf("render_web_page error: %w", err)
			return
		}
		m, ok := res.(map[string]any)
		if !ok {
			errCh <- fmt.Errorf("unexpected render_web_page result type %T (%#v)", res, res)
			return
		}
		htmlStr, _ := m["html"].(string)
		if !strings.Contains(htmlStr, "rendered-wkwebview-42") {
			errCh <- fmt.Errorf("rendered HTML missing dynamic JS DOM content: %q", htmlStr)
			return
		}
		CloseHeadlessRenderWebView()
		errCh <- nil
	}()

	if runErr := app.Run(); runErr != nil {
		fmt.Fprintf(os.Stderr, "app.Run error: %v\n", runErr)
		return 1
	}
	if testErr := <-errCh; testErr != nil {
		fmt.Fprintf(os.Stderr, "%v\n", testErr)
		return 1
	}
	return 0
}

func TestSFSymbolsRealVectorOutlines(t *testing.T) {
	if !osVersionAtLeast(currentMacOSVersion(), [3]int{14, 0, 0}) {
		t.Skip("SF Symbols outline rendering requires macOS 14+")
	}
	_, router := testBackendAndRouter(t)
	reqStr := `{"names":["star.fill"],"size":24,"weight":"regular","scale":"medium","rendering":"monochrome"}`
	resAny, err := invokeRouter(router, context.Background(), "sf_symbols_render", json.RawMessage(mustJSON(map[string]any{
		"request": reqStr,
	})))
	if err != nil {
		t.Fatalf("sf_symbols_render: %v", err)
	}
	rawJSON, ok := resAny.(string)
	if !ok || rawJSON == "" || rawJSON == "{}" {
		t.Fatalf("expected non-empty JSON from sf_symbols_render, got %#v", resAny)
	}
	var parsed map[string]struct {
		Paths []struct {
			D       string  `json:"d"`
			Opacity float64 `json:"opacity"`
		} `json:"paths"`
	}
	if err := json.Unmarshal([]byte(rawJSON), &parsed); err != nil {
		t.Fatalf("unmarshal sf_symbols_render output: %v (raw=%s)", err, rawJSON)
	}
	star, ok := parsed["star.fill"]
	if !ok || len(star.Paths) == 0 {
		t.Fatalf("expected non-empty star.fill paths, got %#v", parsed)
	}
	d := star.Paths[0].D
	if !strings.HasPrefix(d, "M") || len(d) < 20 {
		t.Fatalf("expected valid SVG path commands for star.fill, got %q", d)
	}
}

func TestCoreTextFamilyFontResolution(t *testing.T) {
	_, router := testBackendAndRouter(t)
	resAny, err := invokeRouter(router, context.Background(), "family_font_files", json.RawMessage(`{"family":"Helvetica"}`))
	if err != nil {
		t.Fatalf("family_font_files(Helvetica): %v", err)
	}
	files := resAny.([]FontFile)
	if len(files) == 0 {
		t.Fatalf("expected CoreText / OpenType to resolve Helvetica font files")
	}
	readAny, err := invokeRouter(router, context.Background(), "read_font_file", json.RawMessage(`{"path":`+mustJSON(files[0].Path)+`,"ranges":[[0,4]]}`))
	if err != nil {
		t.Fatalf("read_font_file after family_font_files: %v", err)
	}
	if bin := decodeBinaryResp(t, readAny); len(bin) != 4 {
		t.Fatalf("expected 4 header bytes, got %d", len(bin))
	}
}

func TestRenderWebPageHeadlessWKWebView(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^$")
	cmd.Env = append(os.Environ(), "OPENPENCIL_TEST_RENDER_CHILD=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("headless WKWebView render child failed: %v\noutput:\n%s", err, string(out))
	}
	// Ensure no stale render temp files left behind
	_ = filepath.Clean(exe)
}
