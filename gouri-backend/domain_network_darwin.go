//go:build darwin

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/choism4/gouri/pkg/runtime/darwin/objc"
	"github.com/ebitengine/purego"
	pureobjc "github.com/ebitengine/purego/objc"
)

const (
	renderLimit       = 30 * time.Second
	renderPollStep    = 200 * time.Millisecond
	renderQuietPeriod = 1000 * time.Millisecond
	renderScriptLimit = 10 * time.Second

	wkNavigationActionPolicyCancel   = uintptr(0)
	wkNavigationActionPolicyAllow    = uintptr(1)
	wkNavigationResponsePolicyCancel = uintptr(0)
	wkNavigationResponsePolicyAllow  = uintptr(1)
	nsURLErrorCancelled              = -999
)

type renderBlockLiteral struct {
	isa        uintptr
	flags      int32
	reserved   int32
	invoke     uintptr
	descriptor uintptr
}

type renderBlockDescriptor struct {
	reserved uintptr
	size     uintptr
}

type renderEvalResult struct {
	jsonBytes []byte
	err       error
}

var (
	renderDelOnce  sync.Once
	renderNavCls   pureobjc.Class
	renderUICls    pureobjc.Class
	renderDelErr   error

	renderBlockOnce sync.Once
	renderBlockErr  error
	concreteGlobal  uintptr
	evalBlockDesc   renderBlockDescriptor
	evalBlock       renderBlockLiteral
	noopBlock       renderBlockLiteral

	renderStateMu sync.Mutex
	activeRender  *headlessRenderSession
	activeEvalCh  chan renderEvalResult
	renderWin     *headlessRenderWindow
)

type headlessRenderSession struct {
	loadedCh chan struct{}
	loadOnce sync.Once
	failCh   chan error
	failOnce sync.Once
}

func (s *headlessRenderSession) markLoaded() {
	if s == nil {
		return
	}
	s.loadOnce.Do(func() { close(s.loadedCh) })
}

func (s *headlessRenderSession) markFailed(err error) {
	if s == nil {
		return
	}
	s.failOnce.Do(func() {
		s.failCh <- err
	})
}

type headlessRenderWindow struct {
	nsWindow    pureobjc.ID
	webView     pureobjc.ID
	navDelegate pureobjc.ID
	uiDelegate  pureobjc.ID
	dataStore   pureobjc.ID
}

func ptrFromAddr(addr uintptr) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&addr))
}

func invokeDecisionBlock(block pureobjc.ID, policy uintptr) {
	if block == 0 {
		return
	}
	blk := (*renderBlockLiteral)(ptrFromAddr(uintptr(block)))
	if blk == nil || blk.invoke == 0 {
		return
	}
	_, _, _ = purego.SyscallN(blk.invoke, uintptr(block), policy)
}

func isAllowedRenderURL(raw string) bool {
	if raw == "" {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "about":
		return true
	default:
		return false
	}
}

func isBlankRenderURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Scheme, "about")
}

func ensureRenderEvalBlock() error {
	renderBlockOnce.Do(func() {
		if err := objc.LoadFrameworks(); err != nil {
			renderBlockErr = err
			return
		}
		libSys, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_GLOBAL|purego.RTLD_LAZY)
		if err != nil {
			renderBlockErr = fmt.Errorf("dlopen libSystem: %w", err)
			return
		}
		sym, err := purego.Dlsym(libSys, "_NSConcreteGlobalBlock")
		if err != nil {
			renderBlockErr = fmt.Errorf("dlsym _NSConcreteGlobalBlock: %w", err)
			return
		}
		concreteGlobal = sym
		evalBlockDesc = renderBlockDescriptor{
			reserved: 0,
			size:     unsafe.Sizeof(evalBlock),
		}
		cb := purego.NewCallback(func(_block uintptr, resultID uintptr, errID uintptr) {
			res := decodeEvalCompletion(pureobjc.ID(resultID), pureobjc.ID(errID))
			renderStateMu.Lock()
			ch := activeEvalCh
			activeEvalCh = nil
			renderStateMu.Unlock()
			if ch != nil {
				select {
				case ch <- res:
				default:
				}
			}
		})
		evalBlock = renderBlockLiteral{
			isa:        concreteGlobal,
			flags:      1 << 28, // BLOCK_IS_GLOBAL
			reserved:   0,
			invoke:     cb,
			descriptor: uintptr(unsafe.Pointer(&evalBlockDesc)),
		}
		noopCB := purego.NewCallback(func(_block uintptr) {})
		noopBlock = renderBlockLiteral{
			isa:        concreteGlobal,
			flags:      1 << 28, // BLOCK_IS_GLOBAL
			reserved:   0,
			invoke:     noopCB,
			descriptor: uintptr(unsafe.Pointer(&evalBlockDesc)),
		}
	})
	return renderBlockErr
}

func decodeEvalCompletion(resultID, errID pureobjc.ID) renderEvalResult {
	if errID != 0 {
		msg := objc.NSErrorString(errID)
		if msg == "" {
			msg = "JavaScript evaluation failed"
		}
		return renderEvalResult{err: errors.New(msg)}
	}
	if resultID == 0 {
		return renderEvalResult{jsonBytes: []byte("null")}
	}
	nsJSON := pureobjc.ID(objc.Class("NSJSONSerialization"))
	if nsJSON != 0 && objc.SendBoolWithID(nsJSON, objc.Sel("isValidJSONObject:"), resultID) {
		var nsErr pureobjc.ID
		dataID := nsJSON.Send(objc.Sel("dataWithJSONObject:options:error:"), resultID, uintptr(0), &nsErr)
		if dataID != 0 {
			length := int(objc.SendUintptr(dataID, objc.Sel("length")))
			ptr := pureobjc.Send[unsafe.Pointer](dataID, objc.Sel("bytes"))
			if length > 0 && ptr != nil {
				cp := make([]byte, length)
				copy(cp, unsafe.Slice((*byte)(ptr), length))
				return renderEvalResult{jsonBytes: cp}
			}
		}
	}
	// Scalar values (NSString, NSNumber, NSNull)
	nsStrCls := objc.Class("NSString")
	if nsStrCls != 0 && objc.IsKindOfClass(resultID, nsStrCls) {
		b, _ := json.Marshal(objc.GoString(resultID))
		return renderEvalResult{jsonBytes: b}
	}
	nsNumCls := objc.Class("NSNumber")
	if nsNumCls != 0 && objc.IsKindOfClass(resultID, nsNumCls) {
		s := objc.GoString(resultID.Send(objc.Sel("stringValue")))
		return renderEvalResult{jsonBytes: []byte(s)}
	}
	return renderEvalResult{jsonBytes: []byte("null")}
}

func ensureRenderDelegates() (pureobjc.Class, pureobjc.Class, error) {
	renderDelOnce.Do(func() {
		if err := objc.LoadFrameworks(); err != nil {
			renderDelErr = err
			return
		}
		var navProtos []*pureobjc.Protocol
		if p := pureobjc.GetProtocol("WKNavigationDelegate"); p != nil {
			navProtos = append(navProtos, p)
		}
		navCls, err := pureobjc.RegisterClass(
			"GouriOpenPencilRenderNavDelegate",
			pureobjc.GetClass("NSObject"),
			navProtos,
			nil,
			[]pureobjc.MethodDef{
				{
					Cmd: objc.Sel("webView:decidePolicyForNavigationAction:decisionHandler:"),
					Fn: func(_self pureobjc.ID, _cmd pureobjc.SEL, _wv pureobjc.ID, navAction pureobjc.ID, decisionHandler pureobjc.ID) {
						policy := wkNavigationActionPolicyCancel
						objc.AutoreleasePool(func() {
							if navAction != 0 {
								targetFrame := navAction.Send(objc.Sel("targetFrame"))
								if targetFrame != 0 {
									req := navAction.Send(objc.Sel("request"))
									if req != 0 {
										if nsURL := req.Send(objc.Sel("URL")); nsURL != 0 {
											rawURL := objc.GoString(nsURL.Send(objc.Sel("absoluteString")))
											if isAllowedRenderURL(rawURL) {
												policy = wkNavigationActionPolicyAllow
											}
										}
									}
								}
							}
						})
						invokeDecisionBlock(decisionHandler, policy)
					},
				},
				{
					Cmd: objc.Sel("webView:decidePolicyForNavigationResponse:decisionHandler:"),
					Fn: func(_self pureobjc.ID, _cmd pureobjc.SEL, _wv pureobjc.ID, navResp pureobjc.ID, decisionHandler pureobjc.ID) {
						policy := wkNavigationResponsePolicyAllow
						objc.AutoreleasePool(func() {
							if navResp != 0 {
								if objc.RespondsToSelector(navResp, objc.Sel("canShowMIMEType")) && !objc.SendBool(navResp, objc.Sel("canShowMIMEType")) {
									policy = wkNavigationResponsePolicyCancel
								}
							}
						})
						invokeDecisionBlock(decisionHandler, policy)
					},
				},
				{
					Cmd: objc.Sel("webView:didFinishNavigation:"),
					Fn: func(_self pureobjc.ID, _cmd pureobjc.SEL, wv pureobjc.ID, _nav pureobjc.ID) {
						objc.AutoreleasePool(func() {
							var curURL string
							if wv != 0 {
								if u := wv.Send(objc.Sel("URL")); u != 0 {
									curURL = objc.GoString(u.Send(objc.Sel("absoluteString")))
								}
							}
							if curURL != "" && !isBlankRenderURL(curURL) {
								renderStateMu.Lock()
								sess := activeRender
								renderStateMu.Unlock()
								sess.markLoaded()
							}
						})
					},
				},
				{
					Cmd: objc.Sel("webView:didFailNavigation:withError:"),
					Fn: func(_self pureobjc.ID, _cmd pureobjc.SEL, _wv pureobjc.ID, _nav pureobjc.ID, errID pureobjc.ID) {
						objc.AutoreleasePool(func() {
							if errID != 0 {
								code := int(objc.SendUintptr(errID, objc.Sel("code")))
								if code == nsURLErrorCancelled {
									return
								}
								renderStateMu.Lock()
								sess := activeRender
								renderStateMu.Unlock()
								sess.markFailed(fmt.Errorf("Could not open the page: %s", objc.NSErrorString(errID)))
							}
						})
					},
				},
				{
					Cmd: objc.Sel("webView:didFailProvisionalNavigation:withError:"),
					Fn: func(_self pureobjc.ID, _cmd pureobjc.SEL, _wv pureobjc.ID, _nav pureobjc.ID, errID pureobjc.ID) {
						objc.AutoreleasePool(func() {
							if errID != 0 {
								code := int(objc.SendUintptr(errID, objc.Sel("code")))
								if code == nsURLErrorCancelled {
									return
								}
								renderStateMu.Lock()
								sess := activeRender
								renderStateMu.Unlock()
								sess.markFailed(fmt.Errorf("Could not open the page: %s", objc.NSErrorString(errID)))
							}
						})
					},
				},
			},
		)
		if err != nil {
			renderDelErr = fmt.Errorf("register render nav delegate: %w", err)
			return
		}
		renderNavCls = navCls

		var uiProtos []*pureobjc.Protocol
		if p := pureobjc.GetProtocol("WKUIDelegate"); p != nil {
			uiProtos = append(uiProtos, p)
		}
		uiCls, err := pureobjc.RegisterClass(
			"GouriOpenPencilRenderUIDelegate",
			pureobjc.GetClass("NSObject"),
			uiProtos,
			nil,
			[]pureobjc.MethodDef{
				{
					Cmd: objc.Sel("webView:createWebViewWithConfiguration:forNavigationAction:windowFeatures:"),
					Fn: func(_self pureobjc.ID, _cmd pureobjc.SEL, _wv, _cfg, _nav, _feat pureobjc.ID) pureobjc.ID {
						return 0
					},
				},
			},
		)
		if err != nil {
			renderDelErr = fmt.Errorf("register render ui delegate: %w", err)
			return
		}
		renderUICls = uiCls
	})
	return renderNavCls, renderUICls, renderDelErr
}

func getOrCreateRenderWindowOnMain(width, height float64) (*headlessRenderWindow, error) {
	if renderWin != nil && renderWin.webView != 0 {
		rect := objc.NSMakeRect(0, 0, width, height)
		renderWin.nsWindow.Send(objc.Sel("setContentSize:"), objc.NSMakeSize(width, height))
		renderWin.webView.Send(objc.Sel("setFrame:"), rect)
		return renderWin, nil
	}
	navCls, uiCls, err := ensureRenderDelegates()
	if err != nil {
		return nil, err
	}
	if err := ensureRenderEvalBlock(); err != nil {
		return nil, err
	}

	cfg := pureobjc.ID(objc.Class("WKWebViewConfiguration")).Send(objc.Sel("alloc")).Send(objc.Sel("init"))
	if cfg == 0 {
		return nil, errors.New("Could not open the page: WKWebViewConfiguration init failed")
	}
	defer objc.Release(cfg)

	storeCls := objc.Class("WKWebsiteDataStore")
	var dataStore pureobjc.ID
	if storeCls != 0 {
		dataStore = pureobjc.ID(storeCls).Send(objc.Sel("nonPersistentDataStore"))
		if dataStore != 0 {
			cfg.Send(objc.Sel("setWebsiteDataStore:"), dataStore)
		}
	}
	setMediaSel := objc.Sel("setMediaTypesRequiringUserActionForPlayback:")
	if objc.RespondsToSelector(cfg, setMediaSel) {
		cfg.Send(setMediaSel, uintptr(0))
	}

	rect := objc.NSMakeRect(0, 0, width, height)
	nsWin := pureobjc.ID(objc.Class("NSWindow")).Send(objc.Sel("alloc")).Send(
		objc.Sel("initWithContentRect:styleMask:backing:defer:"),
		rect,
		uintptr(0), // borderless hidden offscreen window
		uintptr(2), // NSBackingStoreBuffered
		false,
	)
	if nsWin == 0 {
		return nil, errors.New("Could not open the page: NSWindow init failed")
	}
	nsWin.Send(objc.Sel("setReleasedWhenClosed:"), false)

	wv := pureobjc.ID(objc.Class("WKWebView")).Send(objc.Sel("alloc")).Send(
		objc.Sel("initWithFrame:configuration:"),
		rect,
		cfg,
	)
	if wv == 0 {
		nsWin.Send(objc.Sel("close"))
		objc.Release(nsWin)
		return nil, errors.New("Could not open the page: WKWebView init failed")
	}

	navDel := pureobjc.ID(navCls).Send(objc.Sel("alloc")).Send(objc.Sel("init"))
	uiDel := pureobjc.ID(uiCls).Send(objc.Sel("alloc")).Send(objc.Sel("init"))
	wv.Send(objc.Sel("setNavigationDelegate:"), navDel)
	wv.Send(objc.Sel("setUIDelegate:"), uiDel)
	nsWin.Send(objc.Sel("setContentView:"), wv)

	renderWin = &headlessRenderWindow{
		nsWindow:    nsWin,
		webView:     wv,
		navDelegate: navDel,
		uiDelegate:  uiDel,
		dataStore:   objc.Retain(dataStore),
	}
	return renderWin, nil
}

func clearRenderDataOnMain(w *headlessRenderWindow) {
	if w == nil || w.dataStore == 0 {
		return
	}
	allTypes := pureobjc.ID(objc.Class("WKWebsiteDataStore")).Send(objc.Sel("allWebsiteDataTypes"))
	past := pureobjc.ID(objc.Class("NSDate")).Send(objc.Sel("distantPast"))
	if allTypes != 0 && past != 0 {
		w.dataStore.Send(objc.Sel("removeDataOfTypes:modifiedSince:completionHandler:"), allTypes, past, uintptr(unsafe.Pointer(&noopBlock)))
	}
}

func blankRenderWindowOnMain(w *headlessRenderWindow) {
	if w == nil || w.webView == 0 {
		return
	}
	w.webView.Send(objc.Sel("stopLoading"))
	nsURL := objc.NSURL("about:blank")
	if nsURL != 0 {
		req := pureobjc.ID(objc.Class("NSURLRequest")).Send(objc.Sel("requestWithURL:"), nsURL)
		w.webView.Send(objc.Sel("loadRequest:"), req)
	}
	clearRenderDataOnMain(w)
}

func destroyRenderWindowOnMain() {
	if renderWin == nil {
		return
	}
	w := renderWin
	renderWin = nil
	if w.webView != 0 {
		w.webView.Send(objc.Sel("stopLoading"))
		w.webView.Send(objc.Sel("setNavigationDelegate:"), pureobjc.ID(0))
		w.webView.Send(objc.Sel("setUIDelegate:"), pureobjc.ID(0))
		objc.Release(w.webView)
	}
	if w.nsWindow != 0 {
		w.nsWindow.Send(objc.Sel("setContentView:"), pureobjc.ID(0))
		w.nsWindow.Send(objc.Sel("close"))
		objc.Release(w.nsWindow)
	}
	if w.navDelegate != 0 {
		objc.Release(w.navDelegate)
	}
	if w.uiDelegate != 0 {
		objc.Release(w.uiDelegate)
	}
	if w.dataStore != 0 {
		objc.Release(w.dataStore)
	}
}

func CloseHeadlessRenderWebView() {
	if err := objc.LoadFrameworks(); err != nil {
		return
	}
	objc.DispatchMainSync(func() {
		destroyRenderWindowOnMain()
	})
}

func evalInRenderWindow(ctx context.Context, wv pureobjc.ID, script string, limit time.Duration) (json.RawMessage, error) {
	ch := make(chan renderEvalResult, 1)
	renderStateMu.Lock()
	activeEvalCh = ch
	renderStateMu.Unlock()

	objc.DispatchMainAsync(func() {
		if wv == 0 {
			renderStateMu.Lock()
			c := activeEvalCh
			activeEvalCh = nil
			renderStateMu.Unlock()
			if c != nil {
				c <- renderEvalResult{err: errors.New("The page closed")}
			}
			return
		}
		wv.Send(
			objc.Sel("evaluateJavaScript:completionHandler:"),
			objc.NSString(script),
			uintptr(unsafe.Pointer(&evalBlock)),
		)
	})

	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case res := <-ch:
		return res.jsonBytes, res.err
	case <-timer.C:
		renderStateMu.Lock()
		activeEvalCh = nil
		renderStateMu.Unlock()
		return nil, errors.New("The page stopped answering")
	case <-ctx.Done():
		renderStateMu.Lock()
		activeEvalCh = nil
		renderStateMu.Unlock()
		return nil, errors.New("The render was cancelled")
	}
}

func defaultSettleScript() string {
	return `({ready: document.readyState === 'complete' && (!document.fonts || document.fonts.status === 'loaded'), changes: 0, document: performance.timeOrigin})`
}

func defaultSnapshotScript() string {
	return `({html: (document.doctype ? '<!doctype html>' : '') + document.documentElement.outerHTML, url: location.href})`
}

func renderWebPageNative(ctx context.Context, targetURL string, req RenderWebPageRequest) (any, error) {
	if err := objc.LoadFrameworks(); err != nil {
		return nil, err
	}
	w := req.Width
	h := req.Height
	if w <= 0 {
		w = 1280
	}
	if h <= 0 {
		h = 800
	}
	settleScript := req.SettleScript
	if strings.TrimSpace(settleScript) == "" {
		settleScript = defaultSettleScript()
	}
	snapshotScript := req.SnapshotScript
	if strings.TrimSpace(snapshotScript) == "" {
		snapshotScript = defaultSnapshotScript()
	}

	sess := &headlessRenderSession{
		loadedCh: make(chan struct{}),
		failCh:   make(chan error, 1),
	}

	var (
		rw      *headlessRenderWindow
		initErr error
	)
	objc.DispatchMainSync(func() {
		rw, initErr = getOrCreateRenderWindowOnMain(w, h)
		if initErr != nil {
			return
		}
		clearRenderDataOnMain(rw)
		renderStateMu.Lock()
		activeRender = sess
		renderStateMu.Unlock()

		nsURL := objc.NSURL(targetURL)
		if nsURL == 0 {
			initErr = fmt.Errorf("Not a web address: %s", targetURL)
			return
		}
		nsReq := pureobjc.ID(objc.Class("NSURLRequest")).Send(objc.Sel("requestWithURL:"), nsURL)
		rw.webView.Send(objc.Sel("loadRequest:"), nsReq)
	})
	if initErr != nil {
		return nil, initErr
	}

	defer func() {
		renderStateMu.Lock()
		if activeRender == sess {
			activeRender = nil
		}
		activeEvalCh = nil
		renderStateMu.Unlock()
		objc.DispatchMainSync(func() {
			if ctx.Err() != nil {
				destroyRenderWindowOnMain()
			} else {
				blankRenderWindowOnMain(renderWin)
			}
		})
	}()

	deadline := time.Now().Add(renderLimit)
	loadTimer := time.NewTimer(renderLimit)
	select {
	case <-sess.loadedCh:
		loadTimer.Stop()
	case loadErr := <-sess.failCh:
		loadTimer.Stop()
		return nil, loadErr
	case <-loadTimer.C:
	case <-ctx.Done():
		loadTimer.Stop()
		return nil, errors.New("The render was cancelled")
	}

	// Settle loop matching desktop/src/network/page.rs
	type settlingState struct {
		Ready    bool    `json:"ready"`
		Changes  uint64  `json:"changes"`
		Document float64 `json:"document"`
	}
	var (
		hasLast  bool
		lastDoc  float64
		lastChg  uint64
		lastTime time.Time
	)
	for {
		if ctx.Err() != nil {
			return nil, errors.New("The render was cancelled")
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		stepLimit := renderScriptLimit
		if remaining < stepLimit {
			stepLimit = remaining
		}
		raw, err := evalInRenderWindow(ctx, rw.webView, settleScript, stepLimit)
		if err != nil {
			if ctx.Err() != nil {
				return nil, errors.New("The render was cancelled")
			}
			break
		}
		var st settlingState
		if json.Unmarshal(raw, &st) != nil {
			break
		}
		now := time.Now()
		if hasLast && lastDoc == st.Document && lastChg == st.Changes {
			if st.Ready && now.Sub(lastTime) >= renderQuietPeriod {
				break
			}
		} else {
			hasLast = true
			lastDoc = st.Document
			lastChg = st.Changes
			lastTime = now
		}
		sleepDur := renderPollStep
		if remaining < sleepDur {
			sleepDur = remaining
		}
		t := time.NewTimer(sleepDur)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return nil, errors.New("The render was cancelled")
		}
	}

	snapRaw, err := evalInRenderWindow(ctx, rw.webView, snapshotScript, renderScriptLimit)
	if err != nil {
		return nil, err
	}
	var out any
	if err := json.Unmarshal(snapRaw, &out); err != nil {
		return nil, fmt.Errorf("The page answered unreadably: %w", err)
	}
	return out, nil
}
