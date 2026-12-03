// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package evdev

import "testing"

func TestKeyCode(t *testing.T) {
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
		if got := KeyCode(tc.sc, tc.ext); got != tc.want {
			t.Errorf("KeyCode(%#x, %v) = %d, want %d", tc.sc, tc.ext, got, tc.want)
		}
	}
}
