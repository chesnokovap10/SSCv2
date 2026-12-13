// Package realtime scopes multimedia scheduling to time-sensitive worker threads.
package realtime

import (
	"golang.org/x/sys/windows"
	"runtime"
	"sscv2/internal/logx"
	"unsafe"
)

var (
	avrt     = windows.NewLazySystemDLL("avrt.dll")
	register = avrt.NewProc("AvSetMmThreadCharacteristicsW")
	revert   = avrt.NewProc("AvRevertMmThreadCharacteristics")
)

// Audio pins the calling goroutine until the returned cleanup runs.
// Keep normal scheduling on systems where MMCSS is unavailable.
func Audio(role string) func() {
	runtime.LockOSThread()
	id := windows.GetCurrentThreadId()
	if register.Find() != nil || revert.Find() != nil {
		logx.Printf("MMCSS unavailable: %s tid=%d", role, id)
		return runtime.UnlockOSThread
	}
	var task uint32
	name, _ := windows.UTF16PtrFromString("Audio")
	h, _, err := register.Call(uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(&task)))
	if h == 0 {
		logx.Printf("MMCSS Audio: %s tid=%d: %v", role, id, err)
		return runtime.UnlockOSThread
	}
	logx.Printf("MMCSS Audio: %s tid=%d active", role, id)
	return func() {
		if ok, _, err := revert.Call(h); ok == 0 {
			// Leave the goroutine pinned so Go retires the OS thread on exit.
			logx.Printf("MMCSS revert: %s tid=%d: %v", role, id, err)
			return
		}
		runtime.UnlockOSThread()
	}
}
