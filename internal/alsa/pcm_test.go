package alsa

import (
	"testing"
	"unsafe"
)

// The sizes are part of the ioctl request numbers.
func TestStructSizes(t *testing.T) {
	if n := unsafe.Sizeof(hwParams{}); n != 608 || ioctlHWParams>>16&0x3fff != 608 {
		t.Errorf("hwParams is %d bytes", n)
	}
	if n := unsafe.Sizeof(swParams{}); n != 136 || ioctlSWParams>>16&0x3fff != 136 {
		t.Errorf("swParams is %d bytes", n)
	}
	if n := unsafe.Sizeof(xferi{}); n != 24 || ioctlReadi>>16&0x3fff != 24 {
		t.Errorf("xferi is %d bytes", n)
	}
	var hw hwParams
	if off := unsafe.Offsetof(hw.intervals); off != 260 {
		t.Errorf("intervals at %d", off)
	}
	if off := unsafe.Offsetof(hw.fifoSize); off != 536 {
		t.Errorf("fifoSize at %d", off)
	}
}
