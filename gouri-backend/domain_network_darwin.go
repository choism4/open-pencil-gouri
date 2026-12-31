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
		if err := loadObjCFrameworks(); err != nil {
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
	var res renderEvalResult
	objcAutoreleasePool(func() {
		if errID != 0 {
			msg := objcNSErrorString(errID)
			if msg == "" {
				msg = "JavaScript evaluation failed"
			}
			res = renderEvalResult{err: errors.New(msg)}
			return
		}
		if resultID == 0 {
			res = renderEvalResult{jsonBytes: []byte("null")}
			return
		}
		nsJSON := pureobjc.ID(objcClass("NSJSONSerialization"))
		if nsJSON != 0 && objcSendBoolWithID(nsJSON, objcSel("isValidJSONObject:"), resultID) {
			var nsErr pureobjc.ID
			dataID := nsJSON.Send(objcSel("dataWithJSONObject:options:error:"), resultID, uintptr(0), &nsErr)
			if dataID != 0 {
				length := int(objcSendUintptr(dataID, objcSel("length")))
				ptr := pureobjc.Send[unsafe.Pointer](dataID, objcSel("bytes"))
				if length > 0 && ptr != nil {
					cp := make([]byte, length)
					copy(cp, unsafe.Slice((*byte)(ptr), length))
					res = renderEvalResult{jsonBytes: cp}
					return
				}
			}
		}
		// Scalar values (NSString, NSNumber, NSNull)
		nsStrCls := objcClass("NSString")
		if nsStrCls != 0 && objcIsKindOfClass(resultID, nsStrCls) {
			b, _ := json.Marshal(objcGoString(resultID))
			res = renderEvalResult{jsonBytes: b}
			return
		}
		nsNumCls := objcClass("NSNumber")
		if nsNumCls != 0 && objcIsKindOfClass(resultID, nsNumCls) {
			s := objcGoString(resultID.Send(objcSel("stringValue")))
			res = renderEvalResult{jsonBytes: []byte(s)}
			return
		}
		res = renderEvalResult{jsonBytes: []byte("null")}
	})
	return res
}

func ensureRenderDelegates() (pureobjc.Class, pureobjc.Class, error) {
	renderDelOnce.Do(func() {
		if err := loadObjCFrameworks(); err != nil {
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
					Cmd: objcSel("webView:decidePolicyForNavigationAction:decisionHandler:"),
					Fn: func(_self pureobjc.ID, _cmd pureobjc.SEL, _wv pureobjc.ID, navAction pureobjc.ID, decisionHandler pureobjc.ID) {
						policy := wkNavigationActionPolicyCancel
						objcAutoreleasePool(func() {
							if navAction != 0 {
								targetFrame := navAction.Send(objcSel("targetFrame"))
								if targetFrame != 0 {
									req := navAction.Send(objcSel("request"))
									if req != 0 {
										if nsURL := req.Send(objcSel("URL")); nsURL != 0 {
											rawURL := objcGoString(nsURL.Send(objcSel("absoluteString")))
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
					Cmd: objcSel("webView:decidePolicyForNavigationResponse:decisionHandler:"),
					Fn: func(_self pureobjc.ID, _cmd pureobjc.SEL, _wv pureobjc.ID, navResp pureobjc.ID, decisionHandler pureobjc.ID) {
						policy := wkNavigationResponsePolicyAllow
						objcAutoreleasePool(func() {
							if navResp != 0 {
								if objcRespondsToSelector(navResp, objcSel("canShowMIMEType")) && !objcSendBool(navResp, objcSel("canShowMIMEType")) {
									policy = wkNavigationResponsePolicyCancel
								}
							}
						})
						invokeDecisionBlock(decisionHandler, policy)
					},
				},
				{
					Cmd: objcSel("webView:didFinishNavigation:"),
					Fn: func(_self pureobjc.ID, _cmd pureobjc.SEL, wv pureobjc.ID, _nav pureobjc.ID) {
						objcAutoreleasePool(func() {
							var curURL string
							if wv != 0 {
								if u := wv.Send(objcSel("URL")); u != 0 {
									curURL = objcGoString(u.Send(objcSel("absoluteString")))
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
					Cmd: objcSel("webView:didFailNavigation:withError:"),
					Fn: func(_self pureobjc.ID, _cmd pureobjc.SEL, _wv pureobjc.ID, _nav pureobjc.ID, errID pureobjc.ID) {
						objcAutoreleasePool(func() {
							if errID != 0 {
								code := int(objcSendUintptr(errID, objcSel("code")))
								if code == nsURLErrorCancelled {
									return
								}
								renderStateMu.Lock()
								sess := activeRender
								renderStateMu.Unlock()
								sess.markFailed(fmt.Errorf("Could not open the page: %s", objcNSErrorString(errID)))
							}
						})
					},
				},
				{
					Cmd: objcSel("webView:didFailProvisionalNavigation:withError:"),
					Fn: func(_self pureobjc.ID, _cmd pureobjc.SEL, _wv pureobjc.ID, _nav pureobjc.ID, errID pureobjc.ID) {
						objcAutoreleasePool(func() {
							if errID != 0 {
								code := int(objcSendUintptr(errID, objcSel("code")))
								if code == nsURLErrorCancelled {
									return
								}
								renderStateMu.Lock()
								sess := activeRender
								renderStateMu.Unlock()
								sess.markFailed(fmt.Errorf("Could not open the page: %s", objcNSErrorString(errID)))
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
					Cmd: objcSel("webView:createWebViewWithConfiguration:forNavigationAction:windowFeatures:"),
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
		rect := makeObjCRect(0, 0, width, height)
		renderWin.nsWindow.Send(objcSel("setContentSize:"), makeObjCSize(width, height))
		renderWin.webView.Send(objcSel("setFrame:"), rect)
		return renderWin, nil
	}
	navCls, uiCls, err := ensureRenderDelegates()
	if err != nil {
		return nil, err
	}
	if err := ensureRenderEvalBlock(); err != nil {
		return nil, err
	}

	cfg := pureobjc.ID(objcClass("WKWebViewConfiguration")).Send(objcSel("alloc")).Send(objcSel("init"))
	if cfg == 0 {
		return nil, errors.New("Could not open the page: WKWebViewConfiguration init failed")
	}
	defer objcRelease(cfg)

	storeCls := objcClass("WKWebsiteDataStore")
	var dataStore pureobjc.ID
	if storeCls != 0 {
		dataStore = pureobjc.ID(storeCls).Send(objcSel("nonPersistentDataStore"))
		if dataStore != 0 {
			cfg.Send(objcSel("setWebsiteDataStore:"), dataStore)
		}
	}
	setMediaSel := objcSel("setMediaTypesRequiringUserActionForPlayback:")
	if objcRespondsToSelector(cfg, setMediaSel) {
		cfg.Send(setMediaSel, uintptr(0))
	}

	rect := makeObjCRect(0, 0, width, height)
	nsWin := pureobjc.ID(objcClass("NSWindow")).Send(objcSel("alloc")).Send(
		objcSel("initWithContentRect:styleMask:backing:defer:"),
		rect,
		uintptr(0), // borderless hidden offscreen window
		uintptr(2), // NSBackingStoreBuffered
		false,
	)
	if nsWin == 0 {
		return nil, errors.New("Could not open the page: NSWindow init failed")
	}
	nsWin.Send(objcSel("setReleasedWhenClosed:"), false)

	wv := pureobjc.ID(objcClass("WKWebView")).Send(objcSel("alloc")).Send(
		objcSel("initWithFrame:configuration:"),
		rect,
		cfg,
	)
	if wv == 0 {
		nsWin.Send(objcSel("close"))
		objcRelease(nsWin)
		return nil, errors.New("Could not open the page: WKWebView init failed")
	}

	navDel := pureobjc.ID(navCls).Send(objcSel("alloc")).Send(objcSel("init"))
	uiDel := pureobjc.ID(uiCls).Send(objcSel("alloc")).Send(objcSel("init"))
	wv.Send(objcSel("setNavigationDelegate:"), navDel)
	wv.Send(objcSel("setUIDelegate:"), uiDel)
	nsWin.Send(objcSel("setContentView:"), wv)

	renderWin = &headlessRenderWindow{
		nsWindow:    nsWin,
		webView:     wv,
		navDelegate: navDel,
		uiDelegate:  uiDel,
		dataStore:   objcRetain(dataStore),
	}
	return renderWin, nil
}

func clearRenderDataOnMain(w *headlessRenderWindow) {
	if w == nil || w.dataStore == 0 {
		return
	}
	allTypes := pureobjc.ID(objcClass("WKWebsiteDataStore")).Send(objcSel("allWebsiteDataTypes"))
	past := pureobjc.ID(objcClass("NSDate")).Send(objcSel("distantPast"))
	if allTypes != 0 && past != 0 {
		w.dataStore.Send(objcSel("removeDataOfTypes:modifiedSince:completionHandler:"), allTypes, past, uintptr(unsafe.Pointer(&noopBlock)))
	}
}

func blankRenderWindowOnMain(w *headlessRenderWindow) {
	if w == nil || w.webView == 0 {
		return
	}
	w.webView.Send(objcSel("stopLoading"))
	nsURL := objcNSURL("about:blank")
	if nsURL != 0 {
		req := pureobjc.ID(objcClass("NSURLRequest")).Send(objcSel("requestWithURL:"), nsURL)
		w.webView.Send(objcSel("loadRequest:"), req)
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
		w.webView.Send(objcSel("stopLoading"))
		w.webView.Send(objcSel("setNavigationDelegate:"), pureobjc.ID(0))
		w.webView.Send(objcSel("setUIDelegate:"), pureobjc.ID(0))
		objcRelease(w.webView)
	}
	if w.nsWindow != 0 {
		w.nsWindow.Send(objcSel("setContentView:"), pureobjc.ID(0))
		w.nsWindow.Send(objcSel("close"))
		objcRelease(w.nsWindow)
	}
	if w.navDelegate != 0 {
		objcRelease(w.navDelegate)
	}
	if w.uiDelegate != 0 {
		objcRelease(w.uiDelegate)
	}
	if w.dataStore != 0 {
		objcRelease(w.dataStore)
	}
}

func CloseHeadlessRenderWebView() {
	if err := loadObjCFrameworks(); err != nil {
		return
	}
	objcDispatchMainSync(func() {
		destroyRenderWindowOnMain()
	})
}

func evalInRenderWindow(ctx context.Context, wv pureobjc.ID, script string, limit time.Duration) (json.RawMessage, error) {
	ch := make(chan renderEvalResult, 1)
	renderStateMu.Lock()
	activeEvalCh = ch
	renderStateMu.Unlock()

	objcDispatchMainAsync(func() {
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
			objcSel("evaluateJavaScript:completionHandler:"),
			objcNSString(script),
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
	if err := loadObjCFrameworks(); err != nil {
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
	objcDispatchMainSync(func() {
		rw, initErr = getOrCreateRenderWindowOnMain(w, h)
		if initErr != nil {
			return
		}
		clearRenderDataOnMain(rw)
		renderStateMu.Lock()
		activeRender = sess
		renderStateMu.Unlock()

		nsURL := objcNSURL(targetURL)
		if nsURL == 0 {
			initErr = fmt.Errorf("Not a web address: %s", targetURL)
			return
		}
		nsReq := pureobjc.ID(objcClass("NSURLRequest")).Send(objcSel("requestWithURL:"), nsURL)
		rw.webView.Send(objcSel("loadRequest:"), nsReq)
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
		objcDispatchMainSync(func() {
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
