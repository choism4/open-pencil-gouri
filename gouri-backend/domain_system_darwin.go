//go:build darwin

package main

import (
	"fmt"
	"os/exec"
	"strings"
	"syscall"

	"github.com/choism4/gouri/pkg/runtime/darwin/objc"
	pureobjc "github.com/ebitengine/purego/objc"
)

func readWebKitBundleVersion() string {
	plistPath := "/System/Library/Frameworks/WebKit.framework/Versions/A/Resources/Info.plist"
	out, err := exec.Command("plutil", "-extract", "CFBundleVersion", "raw", "-o", "-", plistPath).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func readSystemMemoryPressure() string {
	val, err := syscall.SysctlUint32("kern.memorystatus_vm_pressure_level")
	if err != nil {
		return "normal"
	}
	return fromDarwinPressureLevel(val)
}

func readSystemAccentColor() string {
	if err := objc.LoadFrameworks(); err != nil {
		return ""
	}
	nsColorCls := objc.Class("NSColor")
	nsColorSpaceCls := objc.Class("NSColorSpace")
	if nsColorCls == 0 || nsColorSpaceCls == 0 {
		return ""
	}
	accent := pureobjc.ID(nsColorCls).Send(objc.Sel("controlAccentColor"))
	if accent == 0 {
		return ""
	}
	srgb := pureobjc.ID(nsColorSpaceCls).Send(objc.Sel("sRGBColorSpace"))
	if srgb == 0 {
		return ""
	}
	converted := accent.Send(objc.Sel("colorUsingColorSpace:"), srgb)
	if converted == 0 {
		return ""
	}
	r := pureobjc.Send[float64](converted, objc.Sel("redComponent"))
	g := pureobjc.Send[float64](converted, objc.Sel("greenComponent"))
	b := pureobjc.Send[float64](converted, objc.Sel("blueComponent"))
	if r < 0 || r > 1 || g < 0 || g > 1 || b < 0 || b > 1 {
		return ""
	}
	return fmt.Sprintf("#%02X%02X%02X", uint8(r*255+0.5), uint8(g*255+0.5), uint8(b*255+0.5))
}
