//go:build !darwin

package main

func platformFamilyFontPaths(_ string) []string {
	return nil
}
