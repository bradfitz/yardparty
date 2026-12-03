//go:build linux

package fbdesk

import (
	"testing"
	"unsafe"
)

// The kernel copies these structs into our memory, so their sizes must
// match the C definitions exactly.
func TestStructSizes(t *testing.T) {
	if got := unsafe.Sizeof(fbVarScreenInfo{}); got != 160 {
		t.Errorf("fb_var_screeninfo is %d bytes, want 160", got)
	}
	want := uintptr(80)
	if unsafe.Sizeof(uintptr(0)) == 4 {
		want = 68
	}
	if got := unsafe.Sizeof(fbFixScreenInfo{}); got != want {
		t.Errorf("fb_fix_screeninfo is %d bytes, want %d", got, want)
	}
	if got := unsafe.Sizeof(uinputSetup{}); got != 92 {
		t.Errorf("uinput_setup is %d bytes, want 92", got)
	}
	if got := unsafe.Sizeof(uinputAbsSetup{}); got != 28 {
		t.Errorf("uinput_abs_setup is %d bytes, want 28", got)
	}
}

func TestLinuxKeyCode(t *testing.T) {
	for _, tc := range []struct {
		sc   uint8
		ext  bool
		want uint16
	}{
		{0x1E, false, 30}, // A
		{0x1C, false, 28}, // Enter
		{0x1C, true, 96},  // keypad Enter
		{0x48, true, 103}, // Up
		{0x5B, true, 125}, // left Windows/Meta
		{0x58, false, 88}, // F12
	} {
		if got := linuxKeyCode(tc.sc, tc.ext); got != tc.want {
			t.Errorf("linuxKeyCode(%#x, %v) = %d, want %d", tc.sc, tc.ext, got, tc.want)
		}
	}
}
