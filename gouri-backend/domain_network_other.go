//go:build !darwin

package main

import (
	"context"
	"errors"
)

func CloseHeadlessRenderWebView() {}

func renderWebPageNative(_ context.Context, _ string, _ RenderWebPageRequest) (any, error) {
	return nil, errors.New("Could not open the page: headless WebView rendering requires macOS WKWebView runtime")
}
