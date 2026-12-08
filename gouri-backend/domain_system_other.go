//go:build !darwin

package main

func readWebKitBundleVersion() string {
	return ""
}

func readSystemMemoryPressure() string {
	return "normal"
}

func readSystemAccentColor() string {
	return ""
}
