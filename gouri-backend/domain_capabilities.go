package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

const (
	selfUpdateEnv    = "OPENPENCIL_SELF_UPDATE"
	hostProcessesEnv = "OPENPENCIL_HOST_PROCESSES"
)

// DesktopCapabilities mirrors desktop/src/capabilities.rs.
type DesktopCapabilities struct {
	SelfUpdate    bool `json:"selfUpdate"`
	HostProcesses bool `json:"hostProcesses"`
}

func CapabilitiesFromEnv() DesktopCapabilities {
	return DesktopCapabilities{
		// Off unless asked for: the feeds are those of the original project and
		// would offer the original application. New versions of this port are on
		// its own release page.
		SelfUpdate:    os.Getenv(selfUpdateEnv) != "" && envFlag(selfUpdateEnv),
		HostProcesses: envFlag(hostProcessesEnv),
	}
}

func envFlag(name string) bool {
	val, ok := os.LookupEnv(name)
	if !ok {
		return true
	}
	return parseCapabilityFlag(val)
}

func parseCapabilityFlag(val string) bool {
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "", "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return false
	}
}

func (c DesktopCapabilities) InitScript() string {
	b, _ := json.Marshal(c)
	return fmt.Sprintf("window.__OPENPENCIL_DESKTOP_CAPABILITIES__ = Object.freeze(%s);", string(b))
}
