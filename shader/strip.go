// Copyright (c) 2025 Nekorg All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.
//
// SPDX-License-Identifier: bsd

package shader

import (
	"errors"
	"fmt"
)

// The strip is one row of rgb pixels a program draws at the top left of its
// panel. strip.slang finds it there and hands the bytes to effect shaders.
//
//	px0     magic A
//	px1     magic B
//	px2     version, width hi, width lo
//	px3     field px, 0, 0
//	px4     crc16 hi, crc16 lo, 0  (over px2, px3 and the fields)
//	px5...  fields, then data
const (
	Version = 1

	// HeaderPixels is how many pixels come before the fields.
	HeaderPixels = 5
	// MaxFieldBytes caps the crc covered part, the shader walks all of it
	// for every fragment.
	MaxFieldBytes = 96
	// MaxWidth is the widest strip the 16 bit width field can describe.
	MaxWidth = 0xffff
)

// two different colors, so a flat background can never pass for a strip
var (
	magicA = [3]byte{'K', 'N', 'P'}
	magicB = [3]byte{0x1f, 0xd5, 0x6a}
)

// Encoder lays the strip format over a pixel buffer the caller owns, usually
// the one a vaxis DataStrip hands out.
type Encoder struct {
	px       []byte
	fieldPx  int
	fieldLen int
}

// NewEncoder wraps pixels, rgb and as many pixels wide as the panel's content
// area, and reserves fieldBytes of crc covered fields.
func NewEncoder(pixels []byte, fieldBytes int) (*Encoder, error) {
	if len(pixels)%3 != 0 {
		return nil, errors.New("shader: strip pixels are rgb, length must be a multiple of 3")
	}
	if fieldBytes < 0 || fieldBytes > MaxFieldBytes {
		return nil, fmt.Errorf("shader: fields take 0 to %d bytes, not %d", MaxFieldBytes, fieldBytes)
	}
	width := len(pixels) / 3
	fieldPx := (fieldBytes + 2) / 3
	if width > MaxWidth {
		return nil, fmt.Errorf("shader: a strip is at most %d px wide, not %d", MaxWidth, width)
	}
	if width < HeaderPixels+fieldPx {
		return nil, fmt.Errorf("shader: %d px is too narrow for the header and %d field bytes", width, fieldBytes)
	}
	return &Encoder{px: pixels, fieldPx: fieldPx, fieldLen: fieldBytes}, nil
}

// Width is the strip width in pixels.
func (e *Encoder) Width() int { return len(e.px) / 3 }

// Fields is the crc covered part. Readers in the shader use strip_u8 and
// strip_u16 with offsets into it.
func (e *Encoder) Fields() []byte {
	off := HeaderPixels * 3
	return e.px[off : off+e.fieldLen : off+e.fieldLen]
}

// Data is everything after the fields, read with strip_data_px. Not crc
// covered.
func (e *Encoder) Data() []byte {
	return e.px[(HeaderPixels+e.fieldPx)*3:]
}

// Seal writes the header for the current fields. Call it after changing
// them and before the frame is rendered.
func (e *Encoder) Seal() {
	p := e.px
	w := e.Width()
	copy(p[0:3], magicA[:])
	copy(p[3:6], magicB[:])
	p[6], p[7], p[8] = Version, byte(w>>8), byte(w)
	p[9], p[10], p[11] = byte(e.fieldPx), 0, 0
	// the shader reads whole pixels, so padding after the last field byte
	// is covered too and has to be stable
	off := HeaderPixels * 3
	clear(p[off+e.fieldLen : off+e.fieldPx*3])
	crc := crc16(0xffff, p[6:12])
	crc = crc16(crc, p[off:off+e.fieldPx*3])
	p[12], p[13], p[14] = byte(crc>>8), byte(crc), 0
}

// PutU16 writes v big endian, the order strip_u16 reads.
func PutU16(b []byte, v uint16) {
	b[0], b[1] = byte(v>>8), byte(v)
}

// crc-16/ccitt-false, nibble at a time like strip.slang does it
var crcNibble = [16]uint16{
	0x0000, 0x1021, 0x2042, 0x3063, 0x4084, 0x50a5, 0x60c6, 0x70e7,
	0x8108, 0x9129, 0xa14a, 0xb16b, 0xc18c, 0xd1ad, 0xe1ce, 0xf1ef,
}

func crc16(crc uint16, b []byte) uint16 {
	for _, c := range b {
		crc = crc<<4 ^ crcNibble[(crc>>12)^uint16(c>>4)]
		crc = crc<<4 ^ crcNibble[(crc>>12)^uint16(c&0xf)]
	}
	return crc
}
