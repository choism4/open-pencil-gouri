//go:build darwin

package main

import (
	"fmt"
	"unsafe"

	"github.com/choism4/gouri/pkg/runtime/darwin/objc"
	pureobjc "github.com/ebitengine/purego/objc"
)

func macOSClipboardFilePaths() []string {
	if err := objc.LoadFrameworks(); err != nil {
		return []string{}
	}
	var out []string
	objc.DispatchMainSync(func() {
		pbCls := objc.Class("NSPasteboard")
		urlCls := objc.Class("NSURL")
		if pbCls == 0 || urlCls == 0 {
			return
		}
		pb := pureobjc.ID(pbCls).Send(objc.Sel("generalPasteboard"))
		if pb == 0 {
			return
		}
		classes := objc.NSArray(pureobjc.ID(urlCls))
		objs := pb.Send(objc.Sel("readObjectsForClasses:options:"), classes, pureobjc.ID(0))
		if objs == 0 {
			return
		}
		count := uint64(objc.SendUintptr(objs, objc.Sel("count")))
		for i := uint64(0); i < count; i++ {
			u := objs.Send(objc.Sel("objectAtIndex:"), uintptr(i))
			if u == 0 {
				continue
			}
			isFile := uint8(objc.SendUintptr(u, objc.Sel("isFileURL"))) != 0
			if !isFile {
				continue
			}
			pathID := u.Send(objc.Sel("path"))
			if p := objc.GoString(pathID); p != "" {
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
	if err := objc.LoadFrameworks(); err != nil {
		return []byte{}, nil
	}
	var (
		result  []byte
		readErr error
	)
	objc.DispatchMainSync(func() {
		pbCls := objc.Class("NSPasteboard")
		if pbCls == 0 {
			return
		}
		pb := pureobjc.ID(pbCls).Send(objc.Sel("generalPasteboard"))
		if pb == 0 {
			return
		}
		dataObj := pb.Send(objc.Sel("dataForType:"), objc.NSString(uti))
		if dataObj == 0 {
			return
		}
		length := int(objc.SendUintptr(dataObj, objc.Sel("length")))
		if length <= 0 {
			return
		}
		if length > limit {
			readErr = fmt.Errorf("The layers copied in Sketch are larger than %d bytes.", limit)
			return
		}
		ptr := pureobjc.Send[unsafe.Pointer](dataObj, objc.Sel("bytes"))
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
