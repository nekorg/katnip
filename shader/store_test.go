// Copyright (c) 2025 Nekorg All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.
//
// SPDX-License-Identifier: bsd

package shader

import (
	"bytes"
	"errors"
	"testing"
	"time"
)

// a bar on a 1080p output: 1917 px of content, 21 tall
var bar = StoreLayout{Width: 1917, Height: 21, PageTexels: 1200, SlotTexels: 64}

type frame struct {
	fields, data []byte
}

func encode(t *testing.T, s *Store, now time.Time) frame {
	t.Helper()
	f := frame{make([]byte, s.FieldBytes()), make([]byte, s.PageBytes())}
	if err := s.Encode(now, f.fields, f.data); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f frame) page() int {
	if f.fields[8] == noPage {
		return -1
	}
	return int(f.fields[8])
}

// drain shows every queued page once, one hold apart, and returns the time
// after the last hold.
func drain(t *testing.T, s *Store, now time.Time) time.Time {
	t.Helper()
	for len(s.queue) > 0 || s.cur < 0 || s.ver[s.cur] != s.curVer {
		at, ok := s.Next(now)
		if !ok {
			break
		}
		now = at
		encode(t, s, now)
	}
	return now.Add(s.hold())
}

func TestStoreLayout(t *testing.T) {
	s, err := NewStore(bar)
	if err != nil {
		t.Fatal(err)
	}
	// 10 data rows, minus the marker and the slots, a page table entry each
	if want := (10*1917 - 1 - 64) / 1201; s.Pages() != want {
		t.Fatalf("pages = %d, want %d", s.Pages(), want)
	}
	if s.BulkBytes() != s.Pages()*1200*3 || s.PageBytes() != 3600 || s.FieldBytes() != storeFixedFields+s.Pages() {
		t.Fatalf("bulk %d page %d fields %d", s.BulkBytes(), s.PageBytes(), s.FieldBytes())
	}
	// small pages run into the field bytes before they run out of texels
	tiny, err := NewStore(StoreLayout{Width: 1917, Height: 21, PageTexels: 10})
	if err != nil {
		t.Fatal(err)
	}
	if tiny.Pages() != MaxStorePages || tiny.FieldBytes() != MaxFieldBytes {
		t.Fatalf("tiny pages = %d, fields %d", tiny.Pages(), tiny.FieldBytes())
	}
}

func TestStoreWithSlotsAlone(t *testing.T) {
	s, err := NewStore(StoreLayout{Width: 100, Height: 21, SlotTexels: 500})
	if err != nil {
		t.Fatal(err)
	}
	if s.Pages() != 0 || s.PageBytes() != 0 || s.BulkBytes() != 0 || s.FieldBytes() != storeFixedFields {
		t.Fatalf("pages %d page %d bulk %d fields %d", s.Pages(), s.PageBytes(), s.BulkBytes(), s.FieldBytes())
	}
	s.SetBackground(true)
	if _, ok := s.Next(time.Unix(100, 0)); ok {
		t.Fatal("a store without pages wants frames")
	}
	fields := make([]byte, s.FieldBytes())
	if err := s.Encode(time.Unix(100, 0), fields, nil); err != nil {
		t.Fatal(err)
	}
	if fields[7] != 0 || fields[8] != noPage || (int(fields[5])<<8|int(fields[6])) != 500 {
		t.Fatalf("fields % x", fields)
	}
	// tall panel (> 255 px) encodes height as u16
	tall, err := NewStore(StoreLayout{Width: 400, Height: 600, SlotTexels: 64})
	if err != nil {
		t.Fatal(err)
	}
	tf := make([]byte, tall.FieldBytes())
	if err := tall.Encode(time.Unix(100, 0), tf, nil); err != nil {
		t.Fatal(err)
	}
	if got := int(tf[1])<<8 | int(tf[2]); got != 600 {
		t.Fatalf("tall height = %d, want 600", got)
	}
}

func TestStoreLayoutRejects(t *testing.T) {
	for name, l := range map[string]StoreLayout{
		"no width":       {Height: 21, PageTexels: 10},
		"one row":        {Width: 100, Height: 1, PageTexels: 10},
		"too tall":       {Width: 100, Height: 65536, PageTexels: 10},
		"negative page":  {Width: 100, Height: 21, PageTexels: -1},
		"page too wide":  {Width: 100, Height: 21, PageTexels: 95},
		"slots too many": {Width: 100, Height: 21, PageTexels: 10, SlotTexels: 1000},
	} {
		if _, err := NewStore(l); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestStoreSendsEveryPageAtStart(t *testing.T) {
	// persist starts out as garbage, so a new store has everything to send
	s, _ := NewStore(bar)
	now := time.Unix(100, 0)
	var seen []int
	for range s.Pages() {
		at, ok := s.Next(now)
		if !ok {
			t.Fatal("idle with pages to send")
		}
		now = at
		seen = append(seen, encode(t, s, now).page())
	}
	for i, p := range seen {
		if p != i {
			t.Fatalf("pages went out as %v", seen)
		}
	}
	if _, ok := s.Next(now.Add(s.hold())); ok {
		t.Fatal("still wants frames after sending everything")
	}
}

func TestStoreHoldsAPageForTwoFrames(t *testing.T) {
	s, _ := NewStore(bar)
	s.SetInterval(10 * time.Millisecond)
	now := time.Unix(100, 0)
	if encode(t, s, now).page() != 0 {
		t.Fatal("first page is not 0")
	}
	// any number of frames inside the hold keep the page
	for _, dt := range []time.Duration{1, 5, 19} {
		if p := encode(t, s, now.Add(dt*time.Millisecond)).page(); p != 0 {
			t.Fatalf("at +%dms page %d, want 0 still", dt, p)
		}
	}
	if at, _ := s.Next(now); !at.Equal(now.Add(20 * time.Millisecond)) {
		t.Fatalf("next frame at %v, want the end of the hold", at.Sub(now))
	}
	if p := encode(t, s, now.Add(20*time.Millisecond)).page(); p != 1 {
		t.Fatalf("after the hold page %d, want 1", p)
	}
}

func TestStoreFields(t *testing.T) {
	s, _ := NewStore(bar)
	payload := bytes.Repeat([]byte{0xab}, s.PageBytes())
	if err := s.Write(s.PageBytes()*2, payload); err != nil {
		t.Fatal(err)
	}
	now := drain(t, s, time.Unix(100, 0))
	if err := s.Write(s.PageBytes()*2, bytes.Repeat([]byte{0xcd}, 3)); err != nil {
		t.Fatal(err)
	}
	f := encode(t, s, now)
	want := []byte{0, 0, 21, 1200 >> 8, 1200 & 0xff, 0, 64, byte(s.Pages()), 2, 2}
	if !bytes.Equal(f.fields[:storeFixedFields], want) {
		t.Fatalf("fixed fields % x, want % x", f.fields[:storeFixedFields], want)
	}
	// page 2 is on its third version: start, the first write, the second
	if !bytes.Equal(f.fields[storeFixedFields:], s.ver) || s.ver[2] != 2 || s.ver[0] != 0 {
		t.Fatalf("versions % x", f.fields[storeFixedFields:])
	}
	if !bytes.Equal(f.data[:3], []byte{0xcd, 0xcd, 0xcd}) || f.data[3] != 0xab {
		t.Fatalf("page payload starts % x", f.data[:4])
	}
}

func TestStoreWriteOnlyQueuesChangedPages(t *testing.T) {
	s, _ := NewStore(bar)
	now := drain(t, s, time.Unix(100, 0))
	if err := s.Write(10, make([]byte, 100)); err != nil {
		t.Fatal(err)
	}
	if len(s.queue) != 0 || s.ver[0] != 0 {
		t.Fatal("writing the bytes already there queued a page")
	}
	// a write across a page boundary touches both pages
	pb := s.PageBytes()
	if err := s.Write(pb-2, []byte{1, 2, 3, 4}); err != nil {
		t.Fatal(err)
	}
	if len(s.queue) != 2 || s.queue[0] != 0 || s.queue[1] != 1 {
		t.Fatalf("queue = %v, want [0 1]", s.queue)
	}
	if err := s.Write(pb-2, []byte{9}); err != nil {
		t.Fatal(err)
	}
	if len(s.queue) != 2 || s.ver[0] != 2 {
		t.Fatalf("a queued page went in twice or kept its version: %v %v", s.queue, s.ver[:2])
	}
	if p := encode(t, s, now).page(); p != 0 {
		t.Fatalf("page %d, want 0", p)
	}
	if err := s.Write(s.BulkBytes()-1, []byte{1, 2}); !errors.Is(err, ErrStoreRange) {
		t.Fatalf("write past the end: %v", err)
	}
}

func TestStoreChangeDuringHoldShowsTheNewBytesForAFullHold(t *testing.T) {
	s, _ := NewStore(bar)
	s.SetInterval(10 * time.Millisecond)
	now := drain(t, s, time.Unix(100, 0))
	s.Write(0, []byte{1})
	encode(t, s, now)
	s.Write(0, []byte{2})
	if at, _ := s.Next(now.Add(15 * time.Millisecond)); !at.Equal(now.Add(15 * time.Millisecond)) {
		t.Fatal("a change on screen does not ask for a frame right away")
	}
	f := encode(t, s, now.Add(15*time.Millisecond))
	if f.page() != 0 || f.fields[9] != s.ver[0] || f.data[0] != 2 {
		t.Fatalf("page %d version %d byte %d", f.page(), f.fields[9], f.data[0])
	}
	if p := encode(t, s, now.Add(30*time.Millisecond)).page(); p != 0 {
		t.Fatal("the hold did not restart with the new bytes")
	}
}

func TestStoreBackground(t *testing.T) {
	s, _ := NewStore(bar)
	now := drain(t, s, time.Unix(100, 0))
	if _, ok := s.Next(now); ok {
		t.Fatal("idle store wants frames")
	}
	s.SetBackground(true)
	var seen []int
	for range s.Pages() + 1 {
		at, ok := s.Next(now)
		if !ok {
			t.Fatal("background idle")
		}
		now = at
		seen = append(seen, encode(t, s, now).page())
		now = now.Add(s.hold())
		if at, _ := s.Next(now); at.Sub(now) < BackgroundEvery-s.hold() {
			t.Fatalf("next background page in %v", at.Sub(now))
		}
	}
	for i, p := range seen {
		if p != i%s.Pages() {
			t.Fatalf("background went %v, want round robin", seen)
		}
	}
	// a write jumps the background
	s.Write(s.PageBytes()*5, []byte{7})
	if at, _ := s.Next(now); !at.Equal(now) {
		t.Fatal("a write waits for the background")
	}
	if p := encode(t, s, now).page(); p != 5 {
		t.Fatalf("page %d, want the written one", p)
	}
}

func TestStoreResend(t *testing.T) {
	s, _ := NewStore(bar)
	now := drain(t, s, time.Unix(100, 0))
	before := bytes.Clone(s.ver)
	s.Resend()
	if len(s.queue) != s.Pages() || !bytes.Equal(before, s.ver) {
		t.Fatal("resend has to queue every page and keep the versions")
	}
	if _, ok := s.Next(now); !ok {
		t.Fatal("resend wants no frames")
	}
}

func TestStoreRelayout(t *testing.T) {
	s, _ := NewStore(bar)
	s.Write(0, []byte{1, 2, 3})
	now := drain(t, s, time.Unix(100, 0))
	wide := bar
	wide.Width = 2877
	if err := s.Relayout(wide); err != nil {
		t.Fatal(err)
	}
	f := encode(t, s, now)
	if f.fields[0] != 1 || len(s.queue) != s.Pages()-1 || f.page() != 0 {
		t.Fatalf("generation %d, queued %d, page %d", f.fields[0], len(s.queue), f.page())
	}
	if !bytes.Equal(s.Bytes()[:3], []byte{1, 2, 3}) {
		t.Fatal("bytes that still fit were dropped")
	}
	bad := bar
	bad.Height = 1
	pages := s.Pages()
	if err := s.Relayout(bad); err == nil || s.Pages() != pages || s.gen != 1 {
		t.Fatal("a failed relayout changed the store")
	}
}

func TestStoreEncodeNeedsRoom(t *testing.T) {
	s, _ := NewStore(bar)
	if err := s.Encode(time.Now(), make([]byte, s.FieldBytes()-1), make([]byte, s.PageBytes())); err == nil {
		t.Error("short fields")
	}
	if err := s.Encode(time.Now(), make([]byte, s.FieldBytes()), make([]byte, s.PageBytes()-1)); err == nil {
		t.Error("short data")
	}
}

func TestStoreFieldBaseAndMaxPages(t *testing.T) {
	s, err := NewStore(StoreLayout{Width: 1917, Height: 21, PageTexels: 10, FieldBase: 2})
	if err != nil {
		t.Fatal(err)
	}
	if s.Pages() != MaxStorePages-2 || s.FieldBytes()+2 != MaxFieldBytes {
		t.Fatalf("pages %d fields %d", s.Pages(), s.FieldBytes())
	}
	if _, err := NewEncoder(make([]byte, 1917*3), 2+s.FieldBytes()); err != nil {
		t.Fatalf("encoder with field base: %v", err)
	}
	capped, err := NewStore(StoreLayout{Width: 1917, Height: 21, PageTexels: 10, FieldBase: 2, MaxPages: 12})
	if err != nil {
		t.Fatal(err)
	}
	if capped.Pages() != 12 {
		t.Fatalf("capped pages %d, want 12", capped.Pages())
	}
	for name, l := range map[string]StoreLayout{
		"negative base": {Width: 100, Height: 21, FieldBase: -1},
		"base too big":  {Width: 100, Height: 21, FieldBase: MaxStorePages + 1},
		"negative cap":  {Width: 100, Height: 21, PageTexels: 10, MaxPages: -1},
	} {
		if _, err := NewStore(l); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
