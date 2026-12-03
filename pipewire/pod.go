// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package pipewire

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

// This file implements SPA PODs ("plain old data"), the self-describing
// binary format of PipeWire messages and parameters: each value is a
// 32-bit body size and 32-bit type, then the body, padded to 8 bytes.

// POD types.
const (
	podNone      = 1
	podBool      = 2
	podID        = 3
	podInt       = 4
	podLong      = 5
	podFloat     = 6
	podDouble    = 7
	podString    = 8
	podBytes     = 9
	podRectangle = 10
	podFraction  = 11
	podBitmap    = 12
	podArray     = 13
	podStruct    = 14
	podObject    = 15
	podSequence  = 16
	podPointer   = 17
	podFd        = 18
	podChoice    = 19
	podPod       = 20
)

// Choice types.
const (
	choiceNone  = 0
	choiceRange = 1
	choiceStep  = 2
	choiceEnum  = 3
	choiceFlags = 4
)

// builder encodes PODs.
type builder struct {
	b      []byte
	frames []int // offsets of open container headers
}

func (w *builder) u32(v uint32) { w.b = binary.LittleEndian.AppendUint32(w.b, v) }

func (w *builder) pad() {
	for len(w.b)%8 != 0 {
		w.b = append(w.b, 0)
	}
}

// header appends a POD header and returns its offset.
func (w *builder) header(size, typ uint32) int {
	at := len(w.b)
	w.u32(size)
	w.u32(typ)
	return at
}

func (w *builder) none() { w.header(0, podNone) }
func (w *builder) boolean(v bool) {
	w.header(4, podBool)
	if v {
		w.u32(1)
	} else {
		w.u32(0)
	}
	w.pad()
}
func (w *builder) id(v uint32) { w.header(4, podID); w.u32(v); w.pad() }
func (w *builder) int(v int32) { w.header(4, podInt); w.u32(uint32(v)); w.pad() }
func (w *builder) long(v int64) {
	w.header(8, podLong)
	w.b = binary.LittleEndian.AppendUint64(w.b, uint64(v))
}
func (w *builder) fd(index int64) {
	w.header(8, podFd)
	w.b = binary.LittleEndian.AppendUint64(w.b, uint64(index))
}
func (w *builder) str(s string) {
	w.header(uint32(len(s)+1), podString)
	w.b = append(w.b, s...)
	w.b = append(w.b, 0)
	w.pad()
}
func (w *builder) bytes(p []byte) {
	w.header(uint32(len(p)), podBytes)
	w.b = append(w.b, p...)
	w.pad()
}
func (w *builder) rect(width, height uint32) { w.header(8, podRectangle); w.u32(width); w.u32(height) }
func (w *builder) fraction(num, denom uint32) {
	w.header(8, podFraction)
	w.u32(num)
	w.u32(denom)
}

// open starts a container whose body size is filled in by close.
func (w *builder) open(typ uint32) {
	w.frames = append(w.frames, w.header(0, typ))
}

func (w *builder) close() {
	at := w.frames[len(w.frames)-1]
	w.frames = w.frames[:len(w.frames)-1]
	binary.LittleEndian.PutUint32(w.b[at:], uint32(len(w.b)-at-8))
	w.pad()
}

func (w *builder) openStruct() { w.open(podStruct) }

func (w *builder) openObject(objType, objID uint32) {
	w.open(podObject)
	w.u32(objType)
	w.u32(objID)
}

// prop starts an object property; the value follows.
func (w *builder) prop(key, flags uint32) { w.u32(key); w.u32(flags) }

// choice appends a Choice of values of one fixed-size type: each of
// vals is the encoded body of one child (all the same length).
func (w *builder) choice(kind uint32, childType uint32, vals ...[]byte) {
	w.open(podChoice)
	w.u32(kind)
	w.u32(0) // flags
	w.u32(uint32(len(vals[0])))
	w.u32(childType)
	for _, v := range vals {
		w.b = append(w.b, v...)
	}
	w.close()
}

func u32Body(v uint32) []byte { return binary.LittleEndian.AppendUint32(nil, v) }
func rectBody(width, height uint32) []byte {
	return binary.LittleEndian.AppendUint32(binary.LittleEndian.AppendUint32(nil, width), height)
}

// pod is a decoded POD: a type and its (unpadded) body.
type pod struct {
	typ  uint32
	body []byte
}

var errShortPOD = errors.New("pipewire: short POD")

// parsePOD decodes the POD at the start of b and returns it and the
// rest of b after its padding.
func parsePOD(b []byte) (pod, []byte, error) {
	if len(b) < 8 {
		return pod{}, nil, errShortPOD
	}
	size := binary.LittleEndian.Uint32(b)
	typ := binary.LittleEndian.Uint32(b[4:])
	if uint64(size) > uint64(len(b)-8) {
		return pod{}, nil, errShortPOD
	}
	p := pod{typ: typ, body: b[8 : 8+size]}
	next := (8 + int(size) + 7) &^ 7
	if next > len(b) {
		next = len(b)
	}
	return p, b[next:], nil
}

func (p pod) u32At(off int) uint32 {
	if off+4 > len(p.body) {
		return 0
	}
	return binary.LittleEndian.Uint32(p.body[off:])
}

func (p pod) asInt() (int32, error) {
	if (p.typ != podInt && p.typ != podID && p.typ != podBool) || len(p.body) < 4 {
		return 0, fmt.Errorf("pipewire: POD type %d is not an int", p.typ)
	}
	return int32(p.u32At(0)), nil
}

func (p pod) asLong() (int64, error) {
	if (p.typ != podLong && p.typ != podFd) || len(p.body) < 8 {
		return 0, fmt.Errorf("pipewire: POD type %d is not a long", p.typ)
	}
	return int64(binary.LittleEndian.Uint64(p.body)), nil
}

func (p pod) asString() (string, error) {
	switch p.typ {
	case podString:
		if len(p.body) == 0 {
			return "", nil
		}
		s := p.body
		if s[len(s)-1] == 0 {
			s = s[:len(s)-1]
		}
		return string(s), nil
	case podNone:
		return "", nil
	}
	return "", fmt.Errorf("pipewire: POD type %d is not a string", p.typ)
}

func (p pod) asDouble() float64 {
	if p.typ == podDouble && len(p.body) >= 8 {
		return math.Float64frombits(binary.LittleEndian.Uint64(p.body))
	}
	return 0
}

// fields returns the members of a Struct POD.
func (p pod) fields() ([]pod, error) {
	if p.typ != podStruct {
		return nil, fmt.Errorf("pipewire: POD type %d is not a struct", p.typ)
	}
	var out []pod
	b := p.body
	for len(b) > 0 {
		f, rest, err := parsePOD(b)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
		b = rest
	}
	return out, nil
}

// property is an Object POD property.
type property struct {
	key, flags uint32
	value      pod
}

// object returns an Object POD's type, ID and properties.
func (p pod) object() (objType, objID uint32, props []property, err error) {
	if p.typ != podObject || len(p.body) < 8 {
		return 0, 0, nil, fmt.Errorf("pipewire: POD type %d is not an object", p.typ)
	}
	objType, objID = p.u32At(0), p.u32At(4)
	b := p.body[8:]
	for len(b) >= 8 {
		key := binary.LittleEndian.Uint32(b)
		flags := binary.LittleEndian.Uint32(b[4:])
		v, rest, err := parsePOD(b[8:])
		if err != nil {
			return 0, 0, nil, err
		}
		props = append(props, property{key, flags, v})
		b = rest
	}
	return objType, objID, props, nil
}

// choiceValues returns the kind and child values of a Choice POD, or
// treats any other POD as a single value.
func (p pod) choiceValues() (kind uint32, vals []pod) {
	if p.typ != podChoice || len(p.body) < 16 {
		return choiceNone, []pod{p}
	}
	kind = p.u32At(0)
	size, typ := p.u32At(8), p.u32At(12)
	b := p.body[16:]
	for size > 0 && len(b) >= int(size) {
		vals = append(vals, pod{typ: typ, body: b[:size]})
		b = b[size:]
	}
	return kind, vals
}
