//go:build darwin

package main

import (
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

const (
	cfStringEncodingUTF8 = uint32(0x08000100)
	cfURLPOSIXPathStyle  = uintptr(0)
)

var (
	ctOnce sync.Once
	ctErr  error

	cfStringCreateWithCString         func(alloc uintptr, cStr string, encoding uint32) uintptr
	cfDictionaryCreate                func(alloc uintptr, keys *uintptr, values *uintptr, numValues uintptr, keyCB, valCB uintptr) uintptr
	cfArrayGetCount                   func(arr uintptr) uintptr
	cfArrayGetValueAtIndex            func(arr uintptr, idx uintptr) uintptr
	cfURLCopyFileSystemPath           func(url uintptr, style uintptr) uintptr
	cfStringGetLength                 func(str uintptr) uintptr
	cfStringGetMaximumSizeForEncoding func(length uintptr, encoding uint32) uintptr
	cfStringGetCString                func(str uintptr, buf *byte, bufSize uintptr, encoding uint32) bool
	cfRelease                         func(cf uintptr)

	ctFontDescriptorCreateWithAttributes          func(attrs uintptr) uintptr
	ctFontDescriptorCreateMatchingFontDescriptors func(desc uintptr, mandatory uintptr) uintptr
	ctFontDescriptorCopyAttribute                   func(desc uintptr, attr uintptr) uintptr

	kCFTypeDictionaryKeyCallBacks   uintptr
	kCFTypeDictionaryValueCallBacks uintptr
	kCTFontFamilyNameAttribute      uintptr
	kCTFontURLAttribute             uintptr
)

func derefSymbolPtr(addr uintptr) uintptr {
	if addr == 0 {
		return 0
	}
	return *(*uintptr)(*(*unsafe.Pointer)(unsafe.Pointer(&addr)))
}

func loadCoreTextFonts() error {
	ctOnce.Do(func() {
		cfLib, err := purego.Dlopen("/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation", purego.RTLD_GLOBAL|purego.RTLD_LAZY)
		if err != nil {
			ctErr = err
			return
		}
		ctLib, err := purego.Dlopen("/System/Library/Frameworks/CoreText.framework/CoreText", purego.RTLD_GLOBAL|purego.RTLD_LAZY)
		if err != nil {
			ctErr = err
			return
		}

		purego.RegisterLibFunc(&cfStringCreateWithCString, cfLib, "CFStringCreateWithCString")
		purego.RegisterLibFunc(&cfDictionaryCreate, cfLib, "CFDictionaryCreate")
		purego.RegisterLibFunc(&cfArrayGetCount, cfLib, "CFArrayGetCount")
		purego.RegisterLibFunc(&cfArrayGetValueAtIndex, cfLib, "CFArrayGetValueAtIndex")
		purego.RegisterLibFunc(&cfURLCopyFileSystemPath, cfLib, "CFURLCopyFileSystemPath")
		purego.RegisterLibFunc(&cfStringGetLength, cfLib, "CFStringGetLength")
		purego.RegisterLibFunc(&cfStringGetMaximumSizeForEncoding, cfLib, "CFStringGetMaximumSizeForEncoding")
		purego.RegisterLibFunc(&cfStringGetCString, cfLib, "CFStringGetCString")
		purego.RegisterLibFunc(&cfRelease, cfLib, "CFRelease")

		purego.RegisterLibFunc(&ctFontDescriptorCreateWithAttributes, ctLib, "CTFontDescriptorCreateWithAttributes")
		purego.RegisterLibFunc(&ctFontDescriptorCreateMatchingFontDescriptors, ctLib, "CTFontDescriptorCreateMatchingFontDescriptors")
		purego.RegisterLibFunc(&ctFontDescriptorCopyAttribute, ctLib, "CTFontDescriptorCopyAttribute")

		if kCFTypeDictionaryKeyCallBacks, err = purego.Dlsym(cfLib, "kCFTypeDictionaryKeyCallBacks"); err != nil {
			ctErr = err
			return
		}
		if kCFTypeDictionaryValueCallBacks, err = purego.Dlsym(cfLib, "kCFTypeDictionaryValueCallBacks"); err != nil {
			ctErr = err
			return
		}
		symFam, err := purego.Dlsym(ctLib, "kCTFontFamilyNameAttribute")
		if err != nil {
			ctErr = err
			return
		}
		kCTFontFamilyNameAttribute = derefSymbolPtr(symFam)
		symURL, err := purego.Dlsym(ctLib, "kCTFontURLAttribute")
		if err != nil {
			ctErr = err
			return
		}
		kCTFontURLAttribute = derefSymbolPtr(symURL)
	})
	return ctErr
}

func cfStringToGo(cfStr uintptr) string {
	if cfStr == 0 {
		return ""
	}
	length := cfStringGetLength(cfStr)
	maxSize := cfStringGetMaximumSizeForEncoding(length, cfStringEncodingUTF8) + 1
	if maxSize <= 1 {
		return ""
	}
	buf := make([]byte, maxSize)
	if !cfStringGetCString(cfStr, &buf[0], maxSize, cfStringEncodingUTF8) {
		return ""
	}
	for i, b := range buf {
		if b == 0 {
			return string(buf[:i])
		}
	}
	return string(buf)
}

// platformFamilyFontPaths queries macOS CoreText CTFontDescriptor for all font files
// belonging to family (matching desktop/src/fonts/macos.rs).
func platformFamilyFontPaths(family string) []string {
	if family == "" || loadCoreTextFonts() != nil {
		return nil
	}
	if kCTFontFamilyNameAttribute == 0 || kCTFontURLAttribute == 0 {
		return nil
	}
	cfFamily := cfStringCreateWithCString(0, family, cfStringEncodingUTF8)
	if cfFamily == 0 {
		return nil
	}
	defer cfRelease(cfFamily)

	keys := [1]uintptr{kCTFontFamilyNameAttribute}
	vals := [1]uintptr{cfFamily}
	attrs := cfDictionaryCreate(0, &keys[0], &vals[0], 1, kCFTypeDictionaryKeyCallBacks, kCFTypeDictionaryValueCallBacks)
	if attrs == 0 {
		return nil
	}
	defer cfRelease(attrs)

	desc := ctFontDescriptorCreateWithAttributes(attrs)
	if desc == 0 {
		return nil
	}
	defer cfRelease(desc)

	matches := ctFontDescriptorCreateMatchingFontDescriptors(desc, 0)
	if matches == 0 {
		return nil
	}
	defer cfRelease(matches)

	count := int(cfArrayGetCount(matches))
	seen := make(map[string]bool, count)
	out := make([]string, 0, count)
	for i := 0; i < count; i++ {
		item := cfArrayGetValueAtIndex(matches, uintptr(i))
		if item == 0 {
			continue
		}
		urlRef := ctFontDescriptorCopyAttribute(item, kCTFontURLAttribute)
		if urlRef == 0 {
			continue
		}
		pathRef := cfURLCopyFileSystemPath(urlRef, cfURLPOSIXPathStyle)
		cfRelease(urlRef)
		if pathRef == 0 {
			continue
		}
		p := cfStringToGo(pathRef)
		cfRelease(pathRef)
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}
