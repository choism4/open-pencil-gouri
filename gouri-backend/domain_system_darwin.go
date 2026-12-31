//go:build darwin

package main

import (
	"fmt"
	"os/exec"
	"strings"
	"syscall"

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
	if err := loadObjCFrameworks(); err != nil {
		return ""
	}
	var hex string
	objcAutoreleasePool(func() {
		nsColorCls := objcClass("NSColor")
		nsColorSpaceCls := objcClass("NSColorSpace")
		if nsColorCls == 0 || nsColorSpaceCls == 0 {
			return
		}
		accent := pureobjc.ID(nsColorCls).Send(objcSel("controlAccentColor"))
		if accent == 0 {
			return
		}
		srgb := pureobjc.ID(nsColorSpaceCls).Send(objcSel("sRGBColorSpace"))
		if srgb == 0 {
			return
		}
		converted := accent.Send(objcSel("colorUsingColorSpace:"), srgb)
		if converted == 0 {
			return
		}
		r := objcSendFloat64(converted, objcSel("redComponent"))
		g := objcSendFloat64(converted, objcSel("greenComponent"))
		b := objcSendFloat64(converted, objcSel("blueComponent"))
		if r < 0 || r > 1 || g < 0 || g > 1 || b < 0 || b > 1 {
			return
		}
		hex = fmt.Sprintf("#%02X%02X%02X", uint8(r*255+0.5), uint8(g*255+0.5), uint8(b*255+0.5))
	})
	return hex
}
