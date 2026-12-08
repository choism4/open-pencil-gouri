//go:build !darwin

package main

func renderSFSymbolsNative(_ string) (string, error) {
	return "", nil
}
