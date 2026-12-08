//go:build darwin

package main

import (
	"os/exec"
	"strings"
)

func defaultCredentialBackend() CredentialBackend {
	return macOSKeychainBackend{}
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
