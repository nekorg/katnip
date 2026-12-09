// Copyright (c) 2025 Nekorg All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.
//
// SPDX-License-Identifier: bsd

package shader

import (
	"errors"
	"fmt"
	"time"
)

// A Store keeps data in kitty's persist texture, where shaders read it, and
// feeds it there a page at a time through the strip. It lives on the program
// side and mirrors what the texture should hold. store.slang is the shader
// side.
//
// The content area of persist splits in two:
//
//	top    (Height+1)/2 rows   image, one texel per 1x2 px, for effects
//	bottom Height/2 rows       data texels, 3 bytes each, read bottom up:
//	         0                 marker: 'K', 'S', generation
//	         1..pages          page table: version, 255 once loaded
//	         then SlotTexels   slots, 16 bit state the shaders own
//	         then the pages    bulk, PageTexels texels a page
//
// kitty never says which frames it drew, persist starts out transparent and
// kittys before PersistKitty wipe it when they grow their textures, so
// delivery is versioned and repeated:
//   - a page that changed gets a new version, shaders only trust a page whose
//     loaded version matches the list in the strip
//   - each page is shown long enough for kitty to draw it twice
//   - while SetBackground is on, one page a second is sent again
//   - Resend sends everything, for when the program knows persist is gone
//
// Fields, which the store owns from byte 0 of the strip's fields:
//
//	0       generation
//	1..2    height
//	3..4    page texels
//	5..6    slot texels
//	7       pages
//	8       page in this frame, 255 for none
//	9       its version
//	10...   version of every page
//
// The page in the frame is the first PageTexels pixels of the strip's data.
type Store struct {
	l     StoreLayout
	gen   byte
	pages int
	bulk  []byte
	ver   []byte

	queue  []int
	queued []bool

	cur      int
	curVer   byte
	shownAt  time.Time
	interval time.Duration

	bg     bool
	bgNext int
	bgDue  time.Time
}

// StoreLayout sizes a store. Width and Height are the content area in pixels,
// the area the strip is laid over.
type StoreLayout struct {
	Width, Height int
	// PageTexels is how many bulk texels one frame carries. It has to fit in
	// the strip's data, after the header and the fields. 0 is a store with
	// no bulk area, for slots alone.
	PageTexels int
	// SlotTexels are reserved for state the shaders keep themselves.
	SlotTexels int
	// FieldBase is field bytes the caller keeps before the store's, matching
	// store_open_at(..., base).
	FieldBase int
	// MaxPages caps the page count; 0 uses all that fit.
	MaxPages int
}

const (
	// storeFixedFields is the part of the fields before the version list.
	storeFixedFields = 10
	// MaxStorePages is as many pages as the field bytes have room for.
	MaxStorePages = MaxFieldBytes - storeFixedFields
	// BackgroundEvery is how often SetBackground sends a page again.
	BackgroundEvery = time.Second
	// drawsPerPage is how many kitty frames a page is shown for
	drawsPerPage = 2
	noPage       = 255
)

// ErrStoreRange is a write past the end of the bulk area.
var ErrStoreRange = errors.New("shader: store write out of range")

// NewStore lays out a store, generation 0.
func NewStore(l StoreLayout) (*Store, error) {
	s := &Store{cur: -1, interval: time.Second / 60}
	if err := s.layout(l); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) layout(l StoreLayout) error {
	switch {
	case l.Width < 1 || l.Width > MaxWidth:
		return fmt.Errorf("shader: store width %d out of range", l.Width)
	case l.Height < 2 || l.Height > 0xffff:
		return fmt.Errorf("shader: store height %d out of range, 2 to 65535", l.Height)
	case l.PageTexels < 0 || l.PageTexels > 0xffff:
		return fmt.Errorf("shader: %d texel pages", l.PageTexels)
	case l.SlotTexels < 0 || l.SlotTexels > 0xffff:
		return fmt.Errorf("shader: %d slot texels", l.SlotTexels)
	case l.FieldBase < 0 || l.FieldBase+storeFixedFields > MaxFieldBytes:
		return fmt.Errorf("shader: field base %d out of range", l.FieldBase)
	case l.MaxPages < 0:
		return fmt.Errorf("shader: %d max pages", l.MaxPages)
	}
	free := (l.Height/2)*l.Width - 1 - l.SlotTexels
	if free < 0 {
		return fmt.Errorf("shader: %d slot texels do not fit", l.SlotTexels)
	}
	// every page costs its texels plus one page table entry
	pages := 0
	if l.PageTexels > 0 {
		cap := MaxStorePages - l.FieldBase
		if l.MaxPages > 0 && l.MaxPages < cap {
			cap = l.MaxPages
		}
		pages = min(free/(l.PageTexels+1), cap)
	}
	fieldPx := (l.FieldBase + storeFixedFields + pages + 2) / 3
	if HeaderPixels+fieldPx+l.PageTexels > l.Width {
		return fmt.Errorf("shader: a %d texel page does not fit a %d px strip", l.PageTexels, l.Width)
	}

	bulk := make([]byte, pages*l.PageTexels*3)
	copy(bulk, s.bulk)
	ver := make([]byte, pages)
	for i := range ver {
		if i < len(s.ver) {
			ver[i] = s.ver[i] + 1
		}
	}
	s.l, s.pages, s.bulk, s.ver = l, pages, bulk, ver
	s.queue, s.queued = nil, make([]bool, pages)
	s.cur, s.bgNext = -1, 0
	for i := range pages {
		s.enqueue(i)
	}
	return nil
}

// Relayout changes the layout and the generation. Shaders drop everything the
// old generation left in persist, the bytes that still fit are sent again.
// Call it on every change of the content area, width too: from PersistKitty
// on, kitty keeps persist across resizes, so data texels would sit where the
// old width put them.
func (s *Store) Relayout(l StoreLayout) error {
	// layout checks everything before it touches the store
	if err := s.layout(l); err != nil {
		return err
	}
	s.gen++
	return nil
}

// Layout is the current layout.
func (s *Store) Layout() StoreLayout { return s.l }

// Pages is how many pages fit.
func (s *Store) Pages() int { return s.pages }

// PageBytes is the size of one page.
func (s *Store) PageBytes() int { return s.l.PageTexels * 3 }

// BulkBytes is the size of the bulk area.
func (s *Store) BulkBytes() int { return len(s.bulk) }

// FieldBytes is how much of the strip's fields the store needs.
func (s *Store) FieldBytes() int { return storeFixedFields + s.pages }

// SetInterval is the time between kitty frames, one over the refresh rate.
func (s *Store) SetInterval(d time.Duration) {
	if d > 0 {
		s.interval = d
	}
}

// SetBackground turns on sending a page again every BackgroundEvery, so a
// wipe nobody saw heals. Only worth it while something reads the bulk area,
// every page costs kitty a frame.
func (s *Store) SetBackground(on bool) {
	if on && !s.bg {
		s.bgDue = time.Time{}
	}
	s.bg = on
}

// Write puts b at off in the bulk area. Pages whose bytes change get a new
// version and go in the queue.
func (s *Store) Write(off int, b []byte) error {
	if off < 0 || off+len(b) > len(s.bulk) {
		return fmt.Errorf("%w: %d+%d of %d", ErrStoreRange, off, len(b), len(s.bulk))
	}
	pb := s.PageBytes()
	for len(b) > 0 {
		p := off / pb
		n := min(len(b), (p+1)*pb-off)
		dst := s.bulk[off : off+n]
		if string(dst) != string(b[:n]) {
			copy(dst, b[:n])
			s.ver[p]++
			s.enqueue(p)
		}
		off, b = off+n, b[n:]
	}
	return nil
}

// Bytes is the mirror of the bulk area. Read only, change it with Write.
func (s *Store) Bytes() []byte { return s.bulk }

// Resend queues every page again, for when persist is known to be gone: a new
// panel, a new output, anything that grows kitty's textures before
// PersistKitty.
func (s *Store) Resend() {
	for i := range s.pages {
		s.enqueue(i)
	}
}

func (s *Store) enqueue(p int) {
	if !s.queued[p] {
		s.queued[p] = true
		s.queue = append(s.queue, p)
	}
}

func (s *Store) hold() time.Duration { return drawsPerPage * s.interval }

// pick moves on to the next page when the current one has been shown long
// enough.
func (s *Store) pick(now time.Time) {
	if s.cur >= 0 && s.ver[s.cur] != s.curVer {
		// changed while on screen, show the new bytes for a full hold
		s.curVer, s.shownAt = s.ver[s.cur], now
		return
	}
	if s.cur >= 0 && now.Sub(s.shownAt) < s.hold() {
		return
	}
	next := -1
	switch {
	case len(s.queue) > 0:
		next = s.queue[0]
		s.queue = s.queue[1:]
		s.queued[next] = false
	case s.bg && s.pages > 0 && !now.Before(s.bgDue):
		next = s.bgNext % s.pages
		s.bgNext = next + 1
		s.bgDue = now.Add(BackgroundEvery)
	}
	if next >= 0 {
		s.cur, s.curVer, s.shownAt = next, s.ver[next], now
	}
}

// Encode writes the store's fields and page for a frame drawn at now. fields
// and data are the strip's, see Encoder. The last page stays in the strip
// after its hold, the shader loading it again is harmless.
func (s *Store) Encode(now time.Time, fields, data []byte) error {
	if len(fields) < s.FieldBytes() {
		return fmt.Errorf("shader: store needs %d field bytes, got %d", s.FieldBytes(), len(fields))
	}
	if len(data) < s.PageBytes() {
		return fmt.Errorf("shader: store needs %d data bytes, got %d", s.PageBytes(), len(data))
	}
	s.pick(now)
	fields[0] = s.gen
	PutU16(fields[1:], uint16(s.l.Height))
	PutU16(fields[3:], uint16(s.l.PageTexels))
	PutU16(fields[5:], uint16(s.l.SlotTexels))
	fields[7] = byte(s.pages)
	fields[8], fields[9] = noPage, 0
	page := data[:s.PageBytes()]
	if s.cur >= 0 {
		fields[8], fields[9] = byte(s.cur), s.curVer
		copy(page, s.bulk[s.cur*len(page):])
	} else {
		clear(page)
	}
	copy(fields[storeFixedFields:], s.ver)
	return nil
}

// Next is when the store wants another frame, false when it is idle.
func (s *Store) Next(now time.Time) (time.Time, bool) {
	if s.cur >= 0 && s.ver[s.cur] != s.curVer {
		return now, true
	}
	if len(s.queue) > 0 {
		if s.cur < 0 {
			return now, true
		}
		return s.shownAt.Add(s.hold()), true
	}
	if s.bg && s.pages > 0 {
		at := s.bgDue
		if s.cur >= 0 && at.Before(s.shownAt.Add(s.hold())) {
			at = s.shownAt.Add(s.hold())
		}
		return at, true
	}
	return time.Time{}, false
}
