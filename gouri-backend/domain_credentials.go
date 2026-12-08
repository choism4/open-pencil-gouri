package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"sync"

	"github.com/choism4/gouri/pkg/core"
	"github.com/choism4/gouri/pkg/ipc"
)

const (
	credentialService     = "net.dannote.open-pencil.credentials"
	availabilityAccount   = "v1:system:default:availability"
	maxSegmentLength      = 64
	maxCredentialLength   = 16 * 1024
)

type CredentialRef struct {
	IntegrationID string `json:"integrationId"`
	ProfileID     string `json:"profileId"`
	Field         string `json:"field"`
}

type CredentialError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e CredentialError) Error() string {
	b, _ := json.Marshal(e)
	return string(b)
}

type CredentialBackend interface {
	Exists(account string) (bool, string)
	Read(account string) (*string, string)
	Write(account, value string) string
	Remove(account string) string
}

type macOSKeychainBackend struct{}

func (macOSKeychainBackend) Exists(account string) (bool, string) {
	cmd := exec.Command("security", "find-generic-password", "-s", credentialService, "-a", account)
	out, err := cmd.CombinedOutput()
	if err == nil {
		return true, ""
	}
	msg := string(out)
	if strings.Contains(msg, "could not be found") || strings.Contains(msg, "SecKeychainSearchCopyNext") {
		return false, ""
	}
	if strings.Contains(msg, "interaction is not allowed") || strings.Contains(msg, "User canceled") {
		return false, "locked"
	}
	return false, ""
}

func (macOSKeychainBackend) Read(account string) (*string, string) {
	cmd := exec.Command("security", "find-generic-password", "-s", credentialService, "-a", account, "-w")
	out, err := cmd.CombinedOutput()
	if err == nil {
		val := strings.TrimSuffix(string(out), "\n")
		return &val, ""
	}
	msg := string(out)
	if strings.Contains(msg, "could not be found") || strings.Contains(msg, "SecKeychainSearchCopyNext") {
		return nil, ""
	}
	if strings.Contains(msg, "interaction is not allowed") || strings.Contains(msg, "User canceled") {
		return nil, "locked"
	}
	return nil, "failed"
}

func (macOSKeychainBackend) Write(account, value string) string {
	cmd := exec.Command("security", "add-generic-password", "-U", "-s", credentialService, "-a", account, "-w", value)
	out, err := cmd.CombinedOutput()
	if err == nil {
		return ""
	}
	msg := string(out)
	if strings.Contains(msg, "interaction is not allowed") || strings.Contains(msg, "User canceled") {
		return "locked"
	}
	return "failed"
}

func (macOSKeychainBackend) Remove(account string) string {
	cmd := exec.Command("security", "delete-generic-password", "-s", credentialService, "-a", account)
	out, err := cmd.CombinedOutput()
	if err == nil {
		return ""
	}
	msg := string(out)
	if strings.Contains(msg, "could not be found") {
		return ""
	}
	if strings.Contains(msg, "interaction is not allowed") || strings.Contains(msg, "User canceled") {
		return "locked"
	}
	return "failed"
}

type CredentialsState struct {
	mu      sync.Mutex
	paused  string
	backend CredentialBackend
	app     core.App
}

func NewCredentialsState(backend CredentialBackend) *CredentialsState {
	if backend == nil {
		backend = macOSKeychainBackend{}
	}
	return &CredentialsState{backend: backend}
}

func (c *CredentialsState) SetApp(app core.App) {
	c.mu.Lock()
	c.app = app
	c.mu.Unlock()
}

func (c *CredentialsState) RegisterHandlers(r *ipc.Router) {
	r.Bind("credential_access_paused", c.handleAccessPaused)
	r.Bind("credential_retry_access", c.handleRetryAccess)
	r.Bind("credential_store_availability", c.handleStoreAvailability)
	r.Bind("credential_status", c.handleStatus)
	r.Bind("credential_read", c.handleRead)
	r.Bind("credential_write", c.handleWrite)
	r.Bind("credential_remove", c.handleRemove)
}

func validateSegment(v string) bool {
	if len(v) == 0 || len(v) > maxSegmentLength {
		return false
	}
	for i := 0; i < len(v); i++ {
		b := v[i]
		ok := (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '.' || b == '_' || b == '-'
		if !ok {
			return false
		}
	}
	return true
}

func accountForRef(ref CredentialRef) (string, error) {
	if !validateSegment(ref.IntegrationID) || !validateSegment(ref.ProfileID) || !validateSegment(ref.Field) {
		return "", CredentialError{Code: "invalid-reference", Message: "Credential reference is invalid"}
	}
	return fmt.Sprintf("v1:%s:%s:%s", ref.IntegrationID, ref.ProfileID, ref.Field), nil
}

func backendPublicError(code string) CredentialError {
	switch code {
	case "locked":
		return CredentialError{Code: "locked", Message: "The system credential store is locked"}
	case "unavailable":
		return CredentialError{Code: "unavailable", Message: "The system credential store is unavailable"}
	case "too-long":
		return CredentialError{Code: "invalid-value", Message: "The credential is too long for the system credential store"}
	default:
		return CredentialError{Code: "failed", Message: "The credential operation failed"}
	}
}

func (c *CredentialsState) handleAccessPaused(_ context.Context, _ json.RawMessage) (any, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.paused != "", nil
}

func (c *CredentialsState) handleRetryAccess(_ context.Context, _ json.RawMessage) (any, error) {
	c.mu.Lock()
	c.paused = ""
	c.mu.Unlock()
	return nil, nil
}

func (c *CredentialsState) handleStoreAvailability(_ context.Context, _ json.RawMessage) (any, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, errCode := c.backend.Exists(availabilityAccount)
	switch errCode {
	case "":
		return "available", nil
	case "locked":
		return "locked", nil
	case "unavailable":
		return "unavailable", nil
	default:
		return nil, backendPublicError(errCode)
	}
}

func (c *CredentialsState) handleStatus(_ context.Context, payload json.RawMessage) (any, error) {
	var args struct {
		Reference CredentialRef `json:"reference"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, err
	}
	account, err := accountForRef(args.Reference)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	exists, errCode := c.backend.Exists(account)
	c.mu.Unlock()
	switch errCode {
	case "":
		if exists {
			return "configured", nil
		}
		return "missing", nil
	case "locked":
		return "locked", nil
	case "unavailable":
		return "unavailable", nil
	default:
		return nil, backendPublicError(errCode)
	}
}

func (c *CredentialsState) runInteractive(fn func() (any, error)) (any, error) {
	c.mu.Lock()
	if c.paused != "" {
		code := c.paused
		app := c.app
		c.mu.Unlock()
		if app != nil {
			_ = app.Emit("credential-access-changed", nil)
		}
		return nil, CredentialError{Code: code, Message: "Credential access is paused; retry explicitly from Settings"}
	}
	res, err := fn()
	if err != nil {
		if ce, ok := err.(CredentialError); ok {
			if ce.Code == "locked" || ce.Code == "unavailable" || ce.Code == "failed" {
				c.paused = ce.Code
			}
		}
	}
	app := c.app
	c.mu.Unlock()
	if app != nil {
		_ = app.Emit("credential-access-changed", nil)
	}
	return res, err
}

func (c *CredentialsState) handleRead(_ context.Context, payload json.RawMessage) (any, error) {
	var args struct {
		Reference CredentialRef `json:"reference"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, err
	}
	return c.runInteractive(func() (any, error) {
		account, err := accountForRef(args.Reference)
		if err != nil {
			return nil, err
		}
		val, errCode := c.backend.Read(account)
		if errCode != "" {
			return nil, backendPublicError(errCode)
		}
		if val == nil {
			return nil, nil
		}
		return *val, nil
	})
}

func (c *CredentialsState) handleWrite(_ context.Context, payload json.RawMessage) (any, error) {
	var args struct {
		Reference CredentialRef `json:"reference"`
		Value     string        `json:"value"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, err
	}
	return c.runInteractive(func() (any, error) {
		if len(args.Value) == 0 || len(args.Value) > maxCredentialLength || strings.ContainsRune(args.Value, '\x00') {
			return nil, CredentialError{Code: "invalid-value", Message: "Credential value is invalid"}
		}
		account, err := accountForRef(args.Reference)
		if err != nil {
			return nil, err
		}
		if errCode := c.backend.Write(account, args.Value); errCode != "" {
			return nil, backendPublicError(errCode)
		}
		return nil, nil
	})
}

func (c *CredentialsState) handleRemove(_ context.Context, payload json.RawMessage) (any, error) {
	var args struct {
		Reference CredentialRef `json:"reference"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, err
	}
	return c.runInteractive(func() (any, error) {
		account, err := accountForRef(args.Reference)
		if err != nil {
			return nil, err
		}
		if errCode := c.backend.Remove(account); errCode != "" {
			return nil, backendPublicError(errCode)
		}
		return nil, nil
	})
}
