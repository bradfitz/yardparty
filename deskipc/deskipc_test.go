// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package deskipc

import (
	"bytes"
	"net"
	"testing"
	"time"

	"github.com/bradfitz/yardparty/rdp"
	"github.com/bradfitz/yardparty/synth"
)

func TestRoundTrip(t *testing.T) {
	a, b := net.Pipe()
	desk := synth.New(200, 130)
	desk.Logf = t.Logf
	go Serve(a, desk)
	c := NewClient(b)
	defer c.Close()

	// First capture of a view transfers everything.
	f, err := c.CaptureInto(1, nil)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := desk.Capture()
	if f.Width != 200 || f.Height != 130 || !bytes.Equal(f.Pix, want.Pix) {
		t.Fatalf("first capture mismatch: %dx%d", f.Width, f.Height)
	}

	// Input changes the synthetic desktop; the next capture must apply
	// only the changed tiles and still match.
	if err := c.Mouse(rdp.MouseEvent{X: 30, Y: 30, Button: rdp.ButtonLeft, Down: true}); err != nil {
		t.Fatal(err)
	}
	if err := c.Key(rdp.KeyEvent{Down: true, Scancode: 0x1E}); err != nil {
		t.Fatal(err)
	}
	f, err = c.CaptureInto(1, f)
	if err != nil {
		t.Fatal(err)
	}
	want, _ = desk.Capture()
	if !bytes.Equal(f.Pix, want.Pix) {
		t.Fatal("incremental capture mismatch")
	}

	// Pointer shapes transfer once, then are reused by ID.
	st, err := c.Pointer(nil)
	if err != nil {
		t.Fatal(err)
	}
	if st.Shape == nil || st.Shape.Width != 16 || st.Shape.Xor == nil {
		t.Fatalf("pointer shape = %+v", st.Shape)
	}
	st2, err := c.Pointer(st.Shape)
	if err != nil {
		t.Fatal(err)
	}
	if st2.Shape != st.Shape {
		t.Error("unchanged pointer shape was transferred again")
	}

	// Clipboard.
	seq, err := c.SetClipboardText("héllo")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := c.ClipboardSequence(); got != seq {
		t.Errorf("sequence = %d, want %d", got, seq)
	}
	if text, ok, err := c.ClipboardText(); err != nil || !ok || text != "héllo" {
		t.Errorf("ClipboardText = %q, %v, %v", text, ok, err)
	}

	// A desktop size change resizes the mirror.
	desk.ToggleSize()
	f, err = c.CaptureInto(1, f)
	if err != nil {
		t.Fatal(err)
	}
	want, _ = desk.Capture()
	if f.Width != want.Width || !bytes.Equal(f.Pix, want.Pix) {
		t.Fatalf("after resize: %dx%d", f.Width, f.Height)
	}
}

func TestBrokenTransport(t *testing.T) {
	a, b := net.Pipe()
	c := NewClient(b)
	a.Close()
	if _, err := c.CaptureInto(1, nil); err == nil {
		t.Fatal("expected error")
	}
	if !c.Broken() {
		t.Error("client not marked broken")
	}
}

// TestHubSwitch checks that a hub desktop keeps working when the helper
// behind it goes away and is replaced by a new one.
func TestHubSwitch(t *testing.T) {
	hub := NewHub()
	start := func(w, h int) (*synth.Desktop, net.Conn) {
		a, b := net.Pipe()
		d := synth.New(w, h)
		d.Logf = t.Logf
		go Serve(a, d)
		hub.Set(NewClient(b))
		return d, a
	}
	d1, conn1 := start(200, 130)
	desk, _ := hub.NewDesktop()
	f, err := desk.Capture()
	if err != nil {
		t.Fatal(err)
	}
	want, _ := d1.Capture()
	if !bytes.Equal(f.Pix, want.Pix) {
		t.Fatal("capture via hub mismatch")
	}

	// The helper dies: captures return the last frame without error.
	conn1.Close()
	hub.Set(nil)
	f2, err := desk.Capture()
	if err != nil || f2 != f {
		t.Fatalf("capture without helper = %p, %v; want last frame", f2, err)
	}

	// A new helper with a different size takes over.
	d2, _ := start(160, 100)
	d2.ToggleSize() // 160 isn't 1280, so this switches to 1280x800
	f3, err := desk.Capture()
	if err != nil {
		t.Fatal(err)
	}
	want, _ = d2.Capture()
	if f3.Width != want.Width || !bytes.Equal(f3.Pix, want.Pix) {
		t.Fatalf("after switch: got %dx%d", f3.Width, f3.Height)
	}
	desk.Mouse(rdp.MouseEvent{X: 5, Y: 5})
	if _, err := desk.(rdp.PointerSource).Pointer(); err != nil {
		t.Fatal(err)
	}
}

func TestResize(t *testing.T) {
	a, b := net.Pipe()
	desk := synth.New(200, 130)
	desk.Logf = t.Logf
	go Serve(a, desk)
	c := NewClient(b)
	defer c.Close()
	if err := c.SetSize(640, 480); err != nil {
		t.Fatal(err)
	}
	if f, _ := c.CaptureInto(1, nil); f.Width != 640 || f.Height != 480 {
		t.Fatalf("after SetSize: %dx%d", f.Width, f.Height)
	}
	if err := c.RestoreSize(); err != nil {
		t.Fatal(err)
	}
	if f, _ := c.CaptureInto(1, nil); f.Width != 1280 {
		t.Fatalf("after RestoreSize: %dx%d", f.Width, f.Height)
	}
}

func TestMovesRoundTrip(t *testing.T) {
	a, b := net.Pipe()
	desk := synth.New(320, 240)
	desk.Logf = func(string, ...any) {}
	go Serve(a, desk)
	c := NewClient(b)
	defer c.Close()
	f, err := c.CaptureInto(1, nil)
	if err != nil {
		t.Fatal(err)
	}
	desk.Key(rdp.KeyEvent{Down: true, Scancode: 0x41}) // F7: start scrolling
	sawMoves := false
	for i := range 5 {
		if f, err = c.CaptureInto(1, f); err != nil {
			t.Fatal(err)
		}
		sawMoves = sawMoves || len(f.Moves) > 0
		want, _ := desk.Capture() // note: advances the scroll again
		_ = want
		_ = i
	}
	if !sawMoves {
		t.Fatal("no moves transferred")
	}
	// Compare a fresh capture through the pipe with the desktop's next
	// frame computed directly: stop scrolling first so they match.
	desk.Key(rdp.KeyEvent{Down: true, Scancode: 0x41}) // F7: stop
	if f, err = c.CaptureInto(1, f); err != nil {
		t.Fatal(err)
	}
	want, _ := desk.Capture()
	if !bytes.Equal(f.Pix, want.Pix) {
		t.Fatal("mirror differs from desktop after moves")
	}
}

func TestAudio(t *testing.T) {
	a, b := net.Pipe()
	desk := synth.New(64, 64)
	go Serve(a, desk)
	c := NewClient(b)
	defer c.Close()
	c.ReadAudio() // starts the synthetic clock
	time.Sleep(50 * time.Millisecond)
	pcm, err := c.ReadAudio()
	if err != nil {
		t.Fatal(err)
	}
	if len(pcm) < 48000*4*40/1000 || len(pcm)%4 != 0 {
		t.Fatalf("got %d bytes of audio after 50ms", len(pcm))
	}
}
