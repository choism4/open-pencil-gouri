package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/choism4/gouri/pkg/ipc"
)

const (
	maxProxyRedirects = 5
	oauthAddress      = "127.0.0.1:1455"
	oauthCallbackPath = "/auth/callback"
	oauthWaitLimit    = 10 * time.Minute
	oauthRebindLimit  = 500 * time.Millisecond
)

type ProxyHttpHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type PageResource struct {
	PageURL *string `json:"page_url"`
}

type ProxyHttpRequest struct {
	ID               string            `json:"id"`
	URL              string            `json:"url"`
	Method           *string           `json:"method"`
	Headers          []ProxyHttpHeader `json:"headers"`
	Body             []byte            `json:"body"`
	MaxResponseBytes *int              `json:"max_response_bytes"`
	FollowRedirects  *bool             `json:"follow_redirects"`
	TimeoutMs        *uint64           `json:"timeout_ms"`
	PageResource     *PageResource     `json:"page_resource"`
}

type ProxyHttpHead struct {
	Status  int               `json:"status"`
	Headers []ProxyHttpHeader `json:"headers"`
	URL     string            `json:"url"`
}

type ProxyHttpError struct {
	Network bool   `json:"network"`
	Message string `json:"message"`
}

func (e ProxyHttpError) Error() string {
	b, _ := json.Marshal(e)
	return string(b)
}

type CallbackPages struct {
	SignedIn  string `json:"signedIn"`
	Cancelled string `json:"cancelled"`
	Stale     string `json:"stale"`
}

type pendingOAuth struct {
	listener  net.Listener
	state     string
	pages     CallbackPages
	cancelled atomic.Bool
}

type NetworkState struct {
	mu           sync.Mutex
	app          AppHost
	httpCancels  map[string]context.CancelFunc
	httpCanceled map[string]bool

	oauthMu      sync.Mutex
	oauthPending *pendingOAuth
	oauthCurID   string
	oauthCurFlag *atomic.Bool

	renderMu      sync.Mutex
	renderCancels map[string]context.CancelFunc
	renderTurnSem chan struct{}
	nextRenderSeq atomic.Uint64
}

func NewNetworkState() *NetworkState {
	return &NetworkState{
		httpCancels:   make(map[string]context.CancelFunc),
		httpCanceled:  make(map[string]bool),
		renderCancels: make(map[string]context.CancelFunc),
		renderTurnSem: make(chan struct{}, 1),
	}
}

func (n *NetworkState) SetApp(app AppHost) {
	n.mu.Lock()
	n.app = app
	n.mu.Unlock()
}

func (n *NetworkState) RegisterHandlers(r *ipc.Router) {
	r.Bind("proxy_http_request", n.handleProxyHTTPRequest)
	r.Bind("cancel_http_request", n.handleCancelHTTPRequest)
	r.Bind("chatgpt_oauth_listen", n.handleOAuthListen)
	r.Bind("chatgpt_oauth_wait", n.handleOAuthWait)
	r.Bind("chatgpt_oauth_cancel", n.handleOAuthCancel)
	r.Bind("render_web_page", n.handleRenderWebPage)
	r.Bind("cancel_web_page_render", n.handleCancelWebPageRender)
}

func isPublicIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	addr = addr.Unmap()
	if addr.Is4() {
		a := addr.As4()
		if addr.IsUnspecified() || addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() {
			return false
		}
		if a[0] == 0 || a[0] >= 240 || (a[0] == 100 && a[1] >= 64 && a[1] < 128) || (a[0] == 192 && a[1] == 0 && a[2] == 0) || (a[0] == 198 && (a[1] == 18 || a[1] == 19)) || (a[0] == 255 && a[1] == 255 && a[2] == 255 && a[3] == 255) {
			return false
		}
		if (a[0] == 192 && a[1] == 0 && a[2] == 2) || (a[0] == 198 && a[1] == 51 && a[2] == 100) || (a[0] == 203 && a[1] == 0 && a[2] == 113) {
			return false
		}
		return true
	}
	if addr.IsUnspecified() || addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() {
		return false
	}
	b := addr.As16()
	first := uint16(b[0])<<8 | uint16(b[1])
	if (first&0xffc0) == 0xfec0 || (first == 0x2001 && b[2] == 0x0d && b[3] == 0xb8) {
		return false
	}
	if first == 0x0064 && b[2] == 0xff && b[3] == 0x9b {
		if b[4] == 0 && b[5] == 1 {
			return false
		}
		return isPublicIP(net.IP(b[12:16]))
	}
	if first == 0x2002 {
		return isPublicIP(net.IP(b[2:6]))
	}
	return true
}

func isLocalHostname(host string) bool {
	trimmed := strings.TrimSuffix(strings.TrimSpace(host), ".")
	if trimmed == "" {
		return false
	}
	if strings.EqualFold(trimmed, "localhost") || strings.HasSuffix(strings.ToLower(trimmed), ".localhost") {
		return true
	}
	if ip := net.ParseIP(trimmed); ip != nil {
		return !isPublicIP(ip)
	}
	return false
}

func isLocalPageURL(u *url.URL) bool {
	if u == nil {
		return false
	}
	return isLocalHostname(u.Hostname())
}

func resolvePublicIPs(ctx context.Context, host string) ([]net.IPAddr, error) {
	if isLocalHostname(host) {
		return nil, fmt.Errorf("%s is on a private network, which a page on the internet cannot reach", host)
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("%s resolved to no addresses", host)
	}
	for _, ip := range ips {
		if !isPublicIP(ip.IP) {
			return nil, fmt.Errorf("%s is on a private network, which a page on the internet cannot reach", host)
		}
	}
	return ips, nil
}

func isPublicOnlyResource(res *PageResource) bool {
	if res == nil {
		return false
	}
	if res.PageURL == nil || *res.PageURL == "" {
		return true
	}
	u, err := url.Parse(*res.PageURL)
	if err != nil {
		return true
	}
	return !isLocalPageURL(u)
}

func (n *NetworkState) evalOnWindow(winLabel, js string) {
	n.mu.Lock()
	app := n.app
	n.mu.Unlock()
	if app == nil {
		return
	}
	_ = app.EvalWindow(winLabel, js)
}

func (n *NetworkState) handleProxyHTTPRequest(ctx context.Context, payload json.RawMessage) (any, error) {
	var args struct {
		Request ProxyHttpRequest `json:"request"`
		OnBody  string           `json:"onBody"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, ProxyHttpError{Network: false, Message: err.Error()}
	}
	req := args.Request
	chanID, _ := ipc.ParseChannelID(args.OnBody)
	winLabel := ipc.WindowLabelFromContext(ctx)

	parsed, err := url.Parse(req.URL)
	if err != nil {
		return nil, ProxyHttpError{Network: false, Message: err.Error()}
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, ProxyHttpError{Network: false, Message: "Only HTTP(S) requests are supported"}
	}
	publicOnly := isPublicOnlyResource(req.PageResource)
	if publicOnly {
		if isLocalPageURL(parsed) {
			return nil, ProxyHttpError{Network: false, Message: "A page on the internet cannot load files from a private network address"}
		}
	}

	reqCtx, cancel := context.WithCancel(context.Background())
	if req.TimeoutMs != nil {
		if *req.TimeoutMs == 0 {
			cancel()
			return nil, ProxyHttpError{Network: false, Message: "timeoutMs must be greater than 0"}
		}
		var tCancel context.CancelFunc
		reqCtx, tCancel = context.WithTimeout(reqCtx, time.Duration(*req.TimeoutMs)*time.Millisecond)
		origCancel := cancel
		cancel = func() { tCancel(); origCancel() }
	}

	n.mu.Lock()
	if n.httpCanceled[req.ID] {
		delete(n.httpCanceled, req.ID)
		n.mu.Unlock()
		cancel()
		return nil, ProxyHttpError{Network: false, Message: "The request was cancelled"}
	}
	if prev, ok := n.httpCancels[req.ID]; ok {
		prev()
	}
	n.httpCancels[req.ID] = cancel
	n.mu.Unlock()

	dialer := &net.Dialer{Timeout: 30 * time.Second}
	transport := &http.Transport{
		DialContext: func(dctx context.Context, network, addr string) (net.Conn, error) {
			if !publicOnly {
				return dialer.DialContext(dctx, network, addr)
			}
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := resolvePublicIPs(dctx, host)
			if err != nil {
				return nil, err
			}
			var lastErr error
			for _, ip := range ips {
				conn, derr := dialer.DialContext(dctx, network, net.JoinHostPort(ip.IP.String(), port))
				if derr == nil {
					return conn, nil
				}
				lastErr = derr
			}
			return nil, lastErr
		},
		ResponseHeaderTimeout: 30 * time.Second,
	}
	if !publicOnly {
		transport.Proxy = http.ProxyFromEnvironment
	}

	follow := req.FollowRedirects == nil || *req.FollowRedirects
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if !follow {
				return http.ErrUseLastResponse
			}
			if len(via) >= maxProxyRedirects {
				return errors.New("too many redirects")
			}
			if publicOnly {
				if _, err := resolvePublicIPs(r.Context(), r.URL.Hostname()); err != nil {
					return errors.New("the page redirected to a private network address")
				}
			}
			return nil
		},
	}

	method := http.MethodGet
	if req.Method != nil && *req.Method != "" {
		method = *req.Method
	}
	var bodyReader io.Reader
	if len(req.Body) > 0 {
		bodyReader = bytes.NewReader(req.Body)
	}
	httpReq, err := http.NewRequestWithContext(reqCtx, method, parsed.String(), bodyReader)
	if err != nil {
		n.finishHTTP(req.ID, cancel)
		return nil, ProxyHttpError{Network: false, Message: err.Error()}
	}
	for _, h := range req.Headers {
		httpReq.Header.Set(h.Name, h.Value)
	}

	resp, err := client.Do(httpReq)
	if err != nil {
		n.finishHTTP(req.ID, cancel)
		return nil, ProxyHttpError{Network: true, Message: err.Error()}
	}

	if req.MaxResponseBytes != nil && resp.ContentLength > int64(*req.MaxResponseBytes) {
		resp.Body.Close()
		n.finishHTTP(req.ID, cancel)
		return nil, ProxyHttpError{Network: false, Message: "HTTP response exceeds the configured size limit"}
	}

	headers := make([]ProxyHttpHeader, 0, len(resp.Header))
	for k, vals := range resp.Header {
		for _, v := range vals {
			headers = append(headers, ProxyHttpHeader{Name: strings.ToLower(k), Value: v})
		}
	}
	head := ProxyHttpHead{
		Status:  resp.StatusCode,
		Headers: headers,
		URL:     resp.Request.URL.String(),
	}

	go func() {
		defer resp.Body.Close()
		defer n.finishHTTP(req.ID, cancel)
		buf := make([]byte, 32*1024)
		total := 0
		for {
			nr, rerr := resp.Body.Read(buf)
			if nr > 0 {
				total += nr
				if req.MaxResponseBytes != nil && total > *req.MaxResponseBytes {
					if chanID > 0 {
						if js, err := ipc.FormatChannelCallJS(chanID, map[string]any{
							"error": ProxyHttpError{Network: false, Message: "HTTP response exceeds the configured size limit"},
						}); err == nil {
							n.evalOnWindow(winLabel, js)
						}
					}
					return
				}
				if chanID > 0 {
					chunk := make([]byte, nr)
					copy(chunk, buf[:nr])
					if js, err := ipc.FormatChannelBinaryCallJS(chanID, chunk); err == nil {
						n.evalOnWindow(winLabel, js)
					}
				}
			}
			if rerr == io.EOF {
				if chanID > 0 {
					if js, err := ipc.FormatChannelCallJS(chanID, map[string]any{"done": true}); err == nil {
						n.evalOnWindow(winLabel, js)
					}
				}
				return
			}
			if rerr != nil {
				if chanID > 0 {
					if js, err := ipc.FormatChannelCallJS(chanID, map[string]any{
						"error": ProxyHttpError{Network: true, Message: rerr.Error()},
					}); err == nil {
						n.evalOnWindow(winLabel, js)
					}
				}
				return
			}
		}
	}()

	return head, nil
}

func (n *NetworkState) finishHTTP(id string, cancel context.CancelFunc) {
	cancel()
	n.mu.Lock()
	delete(n.httpCancels, id)
	n.mu.Unlock()
}

func (n *NetworkState) handleCancelHTTPRequest(_ context.Context, payload json.RawMessage) (any, error) {
	var args struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, err
	}
	n.mu.Lock()
	if cancel, ok := n.httpCancels[args.ID]; ok {
		delete(n.httpCancels, args.ID)
		n.mu.Unlock()
		cancel()
		return nil, nil
	}
	n.httpCanceled[args.ID] = true
	n.mu.Unlock()
	return nil, nil
}

func bindOAuthListener() (net.Listener, string) {
	deadline := time.Now().Add(oauthRebindLimit)
	for {
		ln, err := net.Listen("tcp", oauthAddress)
		if err == nil {
			return ln, ""
		}
		if time.Now().After(deadline) {
			if strings.Contains(err.Error(), "address already in use") {
				return nil, "port-in-use"
			}
			return nil, "failed"
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (n *NetworkState) handleOAuthListen(_ context.Context, payload json.RawMessage) (any, error) {
	var args struct {
		State string        `json:"state"`
		Pages CallbackPages `json:"pages"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, errors.New("failed")
	}
	flag := &atomic.Bool{}
	n.oauthMu.Lock()
	if n.oauthCurFlag != nil {
		n.oauthCurFlag.Store(true)
	}
	n.oauthCurID = args.State
	n.oauthCurFlag = flag
	if n.oauthPending != nil {
		_ = n.oauthPending.listener.Close()
		n.oauthPending = nil
	}
	n.oauthMu.Unlock()

	ln, errCode := bindOAuthListener()
	if errCode != "" {
		return nil, errors.New(errCode)
	}
	if flag.Load() {
		_ = ln.Close()
		return nil, errors.New("failed")
	}
	p := &pendingOAuth{
		listener: ln,
		state:    args.State,
		pages:    args.Pages,
	}
	n.oauthMu.Lock()
	n.oauthPending = p
	n.oauthMu.Unlock()
	return nil, nil
}

func writeOAuthHTML(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Connection", "close")
	w.WriteHeader(status)
	body := fmt.Sprintf(`<!doctype html><meta charset="utf-8"><title>OpenPencil</title><p style="font:16px system-ui;margin:48px auto;max-width:480px">%s</p>`, html.EscapeString(msg))
	_, _ = io.WriteString(w, body)
}

func (n *NetworkState) handleOAuthWait(_ context.Context, _ json.RawMessage) (any, error) {
	n.oauthMu.Lock()
	pending := n.oauthPending
	n.oauthPending = nil
	flag := n.oauthCurFlag
	n.oauthMu.Unlock()
	if pending == nil {
		return nil, errors.New("not-listening")
	}
	defer pending.listener.Close()

	outcomeCh := make(chan map[string]any, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != oauthCallbackPath {
			writeOAuthHTML(w, http.StatusNotFound, "")
			return
		}
		if r.URL.Query().Get("state") != pending.state {
			writeOAuthHTML(w, http.StatusBadRequest, pending.pages.Stale)
			return
		}
		code := r.URL.Query().Get("code")
		if code != "" {
			writeOAuthHTML(w, http.StatusOK, pending.pages.SignedIn)
			select {
			case outcomeCh <- map[string]any{"kind": "code", "code": code}:
			default:
			}
			return
		}
		writeOAuthHTML(w, http.StatusOK, pending.pages.Cancelled)
		select {
		case outcomeCh <- map[string]any{"kind": "denied"}:
		default:
		}
	})

	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(pending.listener) }()
	defer srv.Close()

	deadline := time.NewTimer(oauthWaitLimit)
	defer deadline.Stop()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case res := <-outcomeCh:
			return res, nil
		case <-deadline.C:
			return map[string]any{"kind": "expired"}, nil
		case <-ticker.C:
			if pending.cancelled.Load() || (flag != nil && flag.Load()) {
				return map[string]any{"kind": "cancelled"}, nil
			}
		}
	}
}

func (n *NetworkState) handleOAuthCancel(_ context.Context, payload json.RawMessage) (any, error) {
	var args struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, err
	}
	n.oauthMu.Lock()
	if n.oauthCurID == args.State && n.oauthCurFlag != nil {
		n.oauthCurFlag.Store(true)
		n.oauthCurID = ""
		n.oauthCurFlag = nil
	}
	if n.oauthPending != nil && n.oauthPending.state == args.State {
		n.oauthPending.cancelled.Store(true)
		_ = n.oauthPending.listener.Close()
		n.oauthPending = nil
	}
	n.oauthMu.Unlock()
	return nil, nil
}

type RenderWebPageRequest struct {
	ID             string  `json:"id"`
	URL            string  `json:"url"`
	Width          float64 `json:"width"`
	Height         float64 `json:"height"`
	SettleScript   string  `json:"settleScript"`
	SnapshotScript string  `json:"snapshotScript"`
}

func validateWebPageURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		return nil, fmt.Errorf("Not a web address: %s", raw)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, errors.New("Only web pages can be rendered")
	}
	return u, nil
}

func (n *NetworkState) handleRenderWebPage(ctx context.Context, payload json.RawMessage) (any, error) {
	var args struct {
		Request RenderWebPageRequest `json:"request"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, err
	}
	u, err := validateWebPageURL(args.Request.URL)
	if err != nil {
		return nil, err
	}
	rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	n.renderMu.Lock()
	n.renderCancels[args.Request.ID] = cancel
	n.renderMu.Unlock()
	defer func() {
		n.renderMu.Lock()
		delete(n.renderCancels, args.Request.ID)
		n.renderMu.Unlock()
	}()

	select {
	case n.renderTurnSem <- struct{}{}:
		defer func() { <-n.renderTurnSem }()
	case <-rctx.Done():
		return nil, errors.New("The render was cancelled")
	}
	return renderWebPageNative(rctx, u.String(), args.Request)
}

func (n *NetworkState) handleCancelWebPageRender(_ context.Context, payload json.RawMessage) (any, error) {
	var args struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, err
	}
	n.renderMu.Lock()
	cancel, ok := n.renderCancels[args.ID]
	delete(n.renderCancels, args.ID)
	n.renderMu.Unlock()
	if ok && cancel != nil {
		cancel()
	}
	return nil, nil
}
