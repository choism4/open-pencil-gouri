//go:build !darwin

package main

import (
	"os/exec"
	"runtime"
	"strings"
)

func defaultCredentialBackend() CredentialBackend {
	if runtime.GOOS == "linux" {
		if _, err := exec.LookPath("secret-tool"); err == nil {
			return secretToolBackend{}
		}
	}
	return unavailableCredBackend{}
}

type secretToolBackend struct{}

func (secretToolBackend) Exists(account string) (bool, string) {
	cmd := exec.Command("secret-tool", "lookup", "service", credentialService, "account", account)
	out, err := cmd.CombinedOutput()
	if err == nil {
		return true, ""
	}
	msg := strings.ToLower(string(out))
	if strings.Contains(msg, "unlock") || strings.Contains(msg, "locked") {
		return false, "locked"
	}
	if strings.Contains(msg, "cannot autolaunch d-bus") || strings.Contains(msg, "no such interface") {
		return false, "unavailable"
	}
	return false, ""
}

func (secretToolBackend) Read(account string) (*string, string) {
	cmd := exec.Command("secret-tool", "lookup", "service", credentialService, "account", account)
	out, err := cmd.CombinedOutput()
	if err == nil {
		val := strings.TrimSuffix(string(out), "\n")
		return &val, ""
	}
	msg := strings.ToLower(string(out))
	if strings.Contains(msg, "unlock") || strings.Contains(msg, "locked") {
		return nil, "locked"
	}
	if len(strings.TrimSpace(msg)) == 0 {
		return nil, ""
	}
	return nil, "unavailable"
}

func (secretToolBackend) Write(account, value string) string {
	cmd := exec.Command("secret-tool", "store", "--label", "OpenPencil", "service", credentialService, "account", account)
	cmd.Stdin = strings.NewReader(value)
	if err := cmd.Run(); err != nil {
		return "unavailable"
	}
	return ""
}

func (secretToolBackend) Remove(account string) string {
	cmd := exec.Command("secret-tool", "clear", "service", credentialService, "account", account)
	_ = cmd.Run()
	return ""
}

type unavailableCredBackend struct{}

func (unavailableCredBackend) Exists(string) (bool, string)   { return false, "unavailable" }
func (unavailableCredBackend) Read(string) (*string, string)  { return nil, "unavailable" }
func (unavailableCredBackend) Write(string, string) string    { return "unavailable" }
func (unavailableCredBackend) Remove(string) string           { return "" }
