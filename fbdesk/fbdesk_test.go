// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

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
