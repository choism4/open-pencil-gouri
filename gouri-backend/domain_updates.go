package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/choism4/gouri/pkg/ipc"
	"github.com/choism4/gouri/pkg/plugin/updater"
)

const (
	stableFeedURL  = "https://github.com/open-pencil/open-pencil/releases/latest/download/latest.json"
	nightlyFeedURL = "https://github.com/open-pencil/open-pencil/releases/download/nightly/latest.json"
)

type UpdateMetadata struct {
	RID            uint64         `json:"rid"`
	CurrentVersion string         `json:"currentVersion"`
	Version        string         `json:"version"`
	Date           *string        `json:"date"`
	Body           *string        `json:"body"`
	RawJSON        map[string]any `json:"rawJson"`
}

type UpdatesState struct {
	capabilities   DesktopCapabilities
	currentVersion string
	pubkey         string
	httpClient     *http.Client
	plugin         *updater.Plugin
	stableFeed     string
	nightlyFeed    string

	mu      sync.Mutex
	nextRID atomic.Uint64
	pending map[uint64]UpdateMetadata
}

func NewUpdatesState(caps DesktopCapabilities, currentVersion, pubkey string, up *updater.Plugin) *UpdatesState {
	return &UpdatesState{
		capabilities:   caps,
		currentVersion: currentVersion,
		pubkey:         strings.TrimSpace(pubkey),
		httpClient:     &http.Client{Timeout: 15 * time.Second},
		plugin:         up,
		stableFeed:     stableFeedURL,
		nightlyFeed:    nightlyFeedURL,
		pending:        make(map[uint64]UpdateMetadata),
	}
}

func (u *UpdatesState) RegisterHandlers(r *ipc.Router) {
	r.Bind("check_for_update", u.handleCheckForUpdate)
}

func updateChannelOf(version string) string {
	_, pre, hasPre := strings.Cut(strings.TrimPrefix(version, "v"), "-")
	if hasPre {
		first, _, _ := strings.Cut(pre, ".")
		if first == "nightly" {
			return "nightly"
		}
	}
	return "stable"
}

func offersUpdate(channel, current, remote string) bool {
	if updateChannelOf(current) == channel {
		return compareSemver(remote, current) > 0
	}
	return strings.TrimPrefix(remote, "v") != strings.TrimPrefix(current, "v")
}

func compareSemver(a, b string) int {
	pa := parseSemverParts(a)
	pb := parseSemverParts(b)
	for i := 0; i < 3; i++ {
		if pa.nums[i] != pb.nums[i] {
			if pa.nums[i] > pb.nums[i] {
				return 1
			}
			return -1
		}
	}
	if pa.pre == "" && pb.pre != "" {
		return 1
	}
	if pa.pre != "" && pb.pre == "" {
		return -1
	}
	if pa.pre == pb.pre {
		return 0
	}
	return strings.Compare(pa.pre, pb.pre)
}

type semverParts struct {
	nums [3]int
	pre  string
}

func parseSemverParts(v string) semverParts {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if idx := strings.IndexByte(v, '+'); idx >= 0 {
		v = v[:idx]
	}
	corePart, pre, _ := strings.Cut(v, "-")
	fields := strings.Split(corePart, ".")
	var out semverParts
	out.pre = pre
	for i := 0; i < 3 && i < len(fields); i++ {
		n, _ := strconv.Atoi(fields[i])
		out.nums[i] = n
	}
	return out
}

func resolveUpdateArtifact(m updater.Manifest) (dlURL, shaHex, sig string) {
	candidates := []string{
		updater.DefaultTarget(),
		runtime.GOOS + "-" + runtime.GOARCH,
		runtime.GOOS,
	}
	if runtime.GOOS == "darwin" {
		if runtime.GOARCH == "arm64" {
			candidates = append(candidates, "macos-aarch64", "macos-arm64")
		} else {
			candidates = append(candidates, "macos-x86_64", "macos-x64")
		}
	}
	for _, key := range candidates {
		if art, ok := m.Platforms[key]; ok && strings.TrimSpace(art.URL) != "" {
			s := strings.TrimSpace(art.Signature)
			if s == "" {
				s = strings.TrimSpace(m.Signature)
			}
			return strings.TrimSpace(art.URL), strings.TrimSpace(art.SHA256), s
		}
	}
	return strings.TrimSpace(m.URL), strings.TrimSpace(m.SHA256), strings.TrimSpace(m.Signature)
}

func (u *UpdatesState) handleCheckForUpdate(ctx context.Context, payload json.RawMessage) (any, error) {
	if !u.capabilities.SelfUpdate {
		return nil, errors.New("This build does not update itself")
	}
	var args struct {
		Channel string `json:"channel"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, err
	}
	channel := strings.ToLower(strings.TrimSpace(args.Channel))
	feedURL := u.stableFeed
	switch channel {
	case "stable":
		feedURL = u.stableFeed
	case "nightly":
		feedURL = u.nightlyFeed
	default:
		return nil, fmt.Errorf("unknown update channel: %q", args.Channel)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, feedURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "OpenPencil/"+u.currentVersion)
	resp, err := u.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("update feed returned HTTP %d", resp.StatusCode)
	}
	var rawBytes []byte
	rawBytes, err = readBoundedBody(resp.Body, 2*1024*1024)
	if err != nil {
		return nil, err
	}
	var raw map[string]any
	if err := json.Unmarshal(rawBytes, &raw); err != nil {
		return nil, err
	}
	var manifest updater.Manifest
	_ = json.Unmarshal(rawBytes, &manifest)

	versionStr, _ := raw["version"].(string)
	if versionStr == "" || !offersUpdate(channel, u.currentVersion, versionStr) {
		return nil, nil
	}
	var datePtr, bodyPtr *string
	if d, ok := raw["pub_date"].(string); ok && d != "" {
		datePtr = &d
	}
	if b, ok := raw["notes"].(string); ok && b != "" {
		bodyPtr = &b
	}

	dlURL, shaHex, sig := resolveUpdateArtifact(manifest)
	var rid uint64
	if u.plugin != nil {
		dateStr := ""
		if datePtr != nil {
			dateStr = *datePtr
		}
		bodyStr := ""
		if bodyPtr != nil {
			bodyStr = *bodyPtr
		}
		rid = u.plugin.AddPending(updater.UpdateInfo{
			Available:      true,
			CurrentVersion: u.currentVersion,
			Version:        versionStr,
			Date:           dateStr,
			Body:           bodyStr,
			DownloadURL:    dlURL,
			SHA256:         shaHex,
			Signature:      sig,
			RawJSON:        raw,
		})
	} else {
		rid = u.nextRID.Add(1)
	}

	meta := UpdateMetadata{
		RID:            rid,
		CurrentVersion: u.currentVersion,
		Version:        versionStr,
		Date:           datePtr,
		Body:           bodyPtr,
		RawJSON:        raw,
	}
	u.mu.Lock()
	u.pending[rid] = meta
	u.mu.Unlock()
	return meta, nil
}

func readBoundedBody(r io.Reader, limit int64) ([]byte, error) {
	return io.ReadAll(io.LimitReader(r, limit))
}
