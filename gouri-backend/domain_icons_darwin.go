//go:build darwin

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

//go:embed assets/sf_symbols_outlines.swift
var sfSymbolsOutlinesSwift string

//go:embed assets/sf_symbols_render.swift
var sfSymbolsRenderSwift string

//go:embed assets/sf_symbols_main.swift
var sfSymbolsMainSwift string

var (
	sfRendererMu   sync.Mutex
	sfRendererPath string
)

func sfSymbolsSourceHash() string {
	h := sha256.New()
	_, _ = h.Write([]byte(sfSymbolsOutlinesSwift))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(sfSymbolsRenderSwift))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(sfSymbolsMainSwift))
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func ensureSFSymbolsBinary() (string, error) {
	sfRendererMu.Lock()
	defer sfRendererMu.Unlock()

	if sfRendererPath != "" {
		if fi, err := os.Stat(sfRendererPath); err == nil && !fi.IsDir() {
			return sfRendererPath, nil
		}
		sfRendererPath = ""
	}

	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		bundled := []string{
			filepath.Join(exeDir, "openpencil-sf-symbols"),
			filepath.Clean(filepath.Join(exeDir, "..", "Resources", "openpencil-sf-symbols")),
		}
		for _, cand := range bundled {
			if fi, err := os.Stat(cand); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
				sfRendererPath = cand
				return cand, nil
			}
		}
	}

	cacheBase, err := os.UserCacheDir()
	if err != nil || cacheBase == "" {
		cacheBase = os.TempDir()
	}
	cacheDir := filepath.Join(cacheBase, "net.dannote.open-pencil")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return "", err
	}
	target := filepath.Join(cacheDir, "sf-symbols-"+sfSymbolsSourceHash())
	if fi, err := os.Stat(target); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
		sfRendererPath = target
		return target, nil
	}

	swiftc, err := exec.LookPath("swiftc")
	if err != nil {
		return "", err
	}
	tmpDir, err := os.MkdirTemp("", "openpencil-sfsymbols-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmpDir)

	outlinesFile := filepath.Join(tmpDir, "Outlines.swift")
	renderFile := filepath.Join(tmpDir, "Render.swift")
	mainFile := filepath.Join(tmpDir, "main.swift")
	if err := os.WriteFile(outlinesFile, []byte(sfSymbolsOutlinesSwift), 0o600); err != nil {
		return "", err
	}
	if err := os.WriteFile(renderFile, []byte(sfSymbolsRenderSwift), 0o600); err != nil {
		return "", err
	}
	if err := os.WriteFile(mainFile, []byte(sfSymbolsMainSwift), 0o600); err != nil {
		return "", err
	}

	tmpOut := filepath.Join(cacheDir, fmt.Sprintf(".sf-symbols-%d.tmp", os.Getpid()))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, swiftc, "-O", "-parse-as-library", outlinesFile, renderFile, mainFile, "-o", tmpOut)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		_ = os.Remove(tmpOut)
		return "", fmt.Errorf("swiftc sf-symbols compile failed: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	if err := os.Chmod(tmpOut, 0o755); err != nil {
		_ = os.Remove(tmpOut)
		return "", err
	}
	if err := os.Rename(tmpOut, target); err != nil {
		_ = os.Remove(tmpOut)
		return "", err
	}
	sfRendererPath = target
	return target, nil
}

func renderSFSymbolsNative(requestJSON string) (string, error) {
	bin, err := ensureSFSymbolsBinary()
	if err != nil {
		return "", err
	}
	if bin == "" {
		return "", errors.New("sf-symbols renderer unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin)
	cmd.Stdin = strings.NewReader(requestJSON)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("sf-symbols render failed: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	out := strings.TrimSpace(stdout.String())
	if out == "" {
		return "{}", nil
	}
	return out, nil
}
