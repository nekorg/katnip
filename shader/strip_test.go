// Copyright (c) 2025 Nekorg All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.
//
// SPDX-License-Identifier: bsd

package shader

import (
	"bytes"
	"testing"
)

func TestCRC16CheckValue(t *testing.T) {
	// the published check value of crc-16/ccitt-false
	if got := crc16(0xffff, []byte("123456789")); got != 0x29b1 {
		t.Fatalf("crc16 = %#04x, want 0x29b1", got)
	}
}

func TestSealLayout(t *testing.T) {
	px := make([]byte, 300*3)
	e, err := NewEncoder(px, 4)
	if err != nil {
		t.Fatal(err)
	}
	copy(e.Fields(), []byte{1, 2, 3, 4})
	e.Data()[0] = 0xaa
	e.Seal()

	want := []byte{
		'K', 'N', 'P', 0x1f, 0xd5, 0x6a,
		Version, 300 >> 8, 300 & 0xff,
		2, 0, 0, // 4 field bytes round up to 2 px
	}
	if !bytes.Equal(px[:12], want) {
		t.Fatalf("header = % x, want % x", px[:12], want)
	}
	crc := crc16(crc16(0xffff, px[6:12]), []byte{1, 2, 3, 4, 0, 0})
	if px[12] != byte(crc>>8) || px[13] != byte(crc) || px[14] != 0 {
		t.Fatalf("crc bytes = % x, want %04x", px[12:15], crc)
	}
	if px[(HeaderPixels+2)*3] != 0xaa {
		t.Fatal("data does not start right after the field pixels")
	}
}

func TestSealClearsFieldPadding(t *testing.T) {
	px := make([]byte, 50*3)
	e, err := NewEncoder(px, 1)
	if err != nil {
		t.Fatal(err)
	}
	// padding bytes are inside the crc, garbage there must not survive
	px[HeaderPixels*3+1], px[HeaderPixels*3+2] = 9, 9
	e.Seal()
	if px[HeaderPixels*3+1] != 0 || px[HeaderPixels*3+2] != 0 {
		t.Fatal("field padding left dirty")
	}
	if len(e.Fields()) != 1 || cap(e.Fields()) != 1 {
		t.Fatal("Fields leaks the padding")
	}
}

func TestSealIsStable(t *testing.T) {
	// same fields, same bytes: nothing for a partial edit to send
	px := make([]byte, 40*3)
	e, _ := NewEncoder(px, 3)
	copy(e.Fields(), []byte{7, 8, 9})
	e.Seal()
	first := bytes.Clone(px)
	e.Seal()
	if !bytes.Equal(first, px) {
		t.Fatal("sealing unchanged fields changed the strip")
	}
}

func TestNewEncoderRejects(t *testing.T) {
	cases := []struct {
		name   string
		px     int
		fields int
	}{
		{"not rgb", 10, 0},
		{"too many fields", 300, MaxFieldBytes + 1},
		{"negative fields", 300, -1},
		{"too narrow", 6 * 3, 6},
		{"too wide", (MaxWidth + 1) * 3, 0},
	}
	for _, c := range cases {
		if _, err := NewEncoder(make([]byte, c.px), c.fields); err == nil {
			t.Errorf("%s: no error", c.name)
		}
	}
}

func TestPutU16(t *testing.T) {
	b := make([]byte, 2)
	PutU16(b, 0x1234)
	if b[0] != 0x12 || b[1] != 0x34 {
		t.Fatalf("PutU16 = % x", b)
	}
}
