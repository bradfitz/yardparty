// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux

package wlclient

import (
	"bytes"
	"testing"
)

func TestWireStrings(t *testing.T) {
	for _, s := range []string{"", "a", "abc", "abcd", "wl_output"} {
		m := (&Msg{}).String(s).Uint(7)
		if len(m.b)%4 != 0 {
			t.Errorf("%q: encoding not 32-bit aligned: %d bytes", s, len(m.b))
		}
		a := &Args{b: m.b}
		if got := a.String(); got != s {
			t.Errorf("round trip %q = %q", s, got)
		}
		if v := a.Uint(); v != 7 || a.err {
			t.Errorf("%q: following uint = %d (err %v)", s, v, a.err)
		}
	}
	// Wayland strings include their NUL in the length.
	if got := (&Msg{}).String("ab").b; !bytes.Equal(got, []byte{3, 0, 0, 0, 'a', 'b', 0, 0}) {
		t.Errorf("encoding of \"ab\" = %v", got)
	}
	if got := (&Msg{}).Fixed(1.5).b; !bytes.Equal(got, []byte{0x80, 1, 0, 0}) {
		t.Errorf("fixed(1.5) = %v", got)
	}
}
