// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package pipewire

import "testing"

func TestPODRoundTrip(t *testing.T) {
	var w builder
	w.openStruct()
	w.int(-5)
	w.str("hello")
	w.long(1 << 40)
	w.openObject(0x40003, 3)
	w.prop(1, 0)
	w.id(2)
	w.prop(0x20003, 0)
	w.choice(choiceRange, podRectangle, rectBody(640, 480), rectBody(1, 1), rectBody(8192, 8192))
	w.close()
	w.str("")
	w.close()
	if len(w.b)%8 != 0 {
		t.Fatalf("encoding not 8-byte aligned: %d", len(w.b))
	}
	p, rest, err := parsePOD(w.b)
	if err != nil || len(rest) != 0 {
		t.Fatalf("parse: %v, %d bytes left", err, len(rest))
	}
	fs, err := p.fields()
	if err != nil || len(fs) != 5 {
		t.Fatalf("fields: %v, %d", err, len(fs))
	}
	if v, _ := fs[0].asInt(); v != -5 {
		t.Errorf("int = %d", v)
	}
	if s, _ := fs[1].asString(); s != "hello" {
		t.Errorf("string = %q", s)
	}
	if v, _ := fs[2].asLong(); v != 1<<40 {
		t.Errorf("long = %d", v)
	}
	ot, oid, props, err := fs[3].object()
	if err != nil || ot != 0x40003 || oid != 3 || len(props) != 2 {
		t.Fatalf("object: %v %#x %d %d", err, ot, oid, len(props))
	}
	kind, vals := props[1].value.choiceValues()
	if kind != choiceRange || len(vals) != 3 || vals[0].u32At(0) != 640 || vals[2].u32At(4) != 8192 {
		t.Errorf("choice: kind %d, %d values", kind, len(vals))
	}
	if s, _ := fs[4].asString(); s != "" {
		t.Errorf("empty string = %q", s)
	}
}
