//go:build windows

package tray

import (
	"testing"
	"unsafe"
)

func TestNotifyIconDataSize(t *testing.T) {
	if unsafe.Sizeof(uintptr(0)) == 8 {
		const expected = 976
		if got := unsafe.Sizeof(notifyIconData{}); got != expected {
			t.Fatalf("expected notifyIconData size %d on amd64, got %d", expected, got)
		}
	}
}
