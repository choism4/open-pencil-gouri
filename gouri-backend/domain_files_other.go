//go:build !darwin

package main

func macOSClipboardFilePaths() []string {
	return []string{}
}

func readMacOSPasteboardType(_ string, _ int) ([]byte, error) {
	return []byte{}, nil
}
