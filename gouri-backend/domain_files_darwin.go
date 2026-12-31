//go:build darwin

package main

import (
	"fmt"
	"unsafe"

	pureobjc "github.com/ebitengine/purego/objc"
)

func macOSClipboardFilePaths() []string {
	if err := loadObjCFrameworks(); err != nil {
		return []string{}
	}
	var out []string
	objcDispatchMainSync(func() {
		pbCls := objcClass("NSPasteboard")
		urlCls := objcClass("NSURL")
		if pbCls == 0 || urlCls == 0 {
			return
		}
		pb := pureobjc.ID(pbCls).Send(objcSel("generalPasteboard"))
		if pb == 0 {
			return
		}
		classes := objcNSArray(pureobjc.ID(urlCls))
		objs := pb.Send(objcSel("readObjectsForClasses:options:"), classes, pureobjc.ID(0))
		if objs == 0 {
			return
		}
		count := uint64(objcSendUintptr(objs, objcSel("count")))
		for i := uint64(0); i < count; i++ {
			u := objs.Send(objcSel("objectAtIndex:"), uintptr(i))
			if u == 0 {
				continue
			}
			if !objcSendBool(u, objcSel("isFileURL")) {
				continue
			}
			pathID := u.Send(objcSel("path"))
			if p := objcGoString(pathID); p != "" {
				out = append(out, p)
			}
		}
	})
	if out == nil {
		return []string{}
	}
	return out
}

func readMacOSPasteboardType(uti string, limit int) ([]byte, error) {
	if err := loadObjCFrameworks(); err != nil {
		return []byte{}, nil
	}
	var (
		result  []byte
		readErr error
	)
	objcDispatchMainSync(func() {
		pbCls := objcClass("NSPasteboard")
		if pbCls == 0 {
			return
		}
		pb := pureobjc.ID(pbCls).Send(objcSel("generalPasteboard"))
		if pb == 0 {
			return
		}
		dataObj := pb.Send(objcSel("dataForType:"), objcNSString(uti))
		if dataObj == 0 {
			return
		}
		length := int(objcSendUintptr(dataObj, objcSel("length")))
		if length <= 0 {
			return
		}
		if length > limit {
			readErr = fmt.Errorf("The layers copied in Sketch are larger than %d bytes.", limit)
			return
		}
		ptr := pureobjc.Send[unsafe.Pointer](dataObj, objcSel("bytes"))
		if ptr == nil {
			return
		}
		src := unsafe.Slice((*byte)(ptr), length)
		result = make([]byte, length)
		copy(result, src)
	})
	if readErr != nil {
		return nil, readErr
	}
	if result == nil {
		return []byte{}, nil
	}
	return result, nil
}
