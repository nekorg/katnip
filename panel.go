// Copyright (c) 2025 Harsh Sharma <harsh@codelif.in>
//
// Permission is hereby granted, free of charge, to any person obtaining a copy of
// this software and associated documentation files (the "Software"), to deal in
// the Software without restriction, including without limitation the rights to
// use, copy, modify, merge, publish, distribute, sublicense, and/or sell copies of
// the Software, and to permit persons to whom the Software is furnished to do so,
// subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in all
// copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY, FITNESS
// FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE AUTHORS OR
// COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER LIABILITY, WHETHER
// IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM, OUT OF OR IN
// CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE SOFTWARE.

package katnip

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image/color"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// Panel is one panel window. Draw on [Panel.TTY] with any terminal library;
// stop drawing before [Panel.Close], which closes it.
type Panel struct {
	host *Host
	id   uint64
	tag  string
	tty  *os.File

	pidfd int
	wake  int // eventfd that stops the watcher

	once      sync.Once
	filesOnce sync.Once
	done      chan struct{}
	err       error
}

func newPanel(h *Host, id uint64, tag string, tty *os.File, pid int) (*Panel, error) {
	pidfd, err := unix.PidfdOpen(pid, unix.PIDFD_NONBLOCK)
	if err == unix.ESRCH {
		return nil, errGone
	} else if err != nil {
		return nil, fmt.Errorf("katnip: watching the holder: %w", err)
	}
	wake, err := unix.Eventfd(0, unix.EFD_CLOEXEC|unix.EFD_NONBLOCK)
	if err != nil {
		unix.Close(pidfd)
		return nil, fmt.Errorf("katnip: watching the holder: %w", err)
	}
	p := &Panel{host: h, id: id, tag: tag, tty: tty, pidfd: pidfd, wake: wake, done: make(chan struct{})}
	go p.watch()
	return p, nil
}

// watch ends the panel when its holder exits or kitty drops the terminal.
func (p *Panel) watch() {
	fds := []unix.PollFd{
		{Fd: int32(p.pidfd), Events: unix.POLLIN},
		{Fd: int32(p.tty.Fd())}, // hangup is always reported
		{Fd: int32(p.wake), Events: unix.POLLIN},
	}
	for {
		if _, err := unix.Poll(fds, -1); err != nil && err != unix.EINTR {
			break
		}
		if fds[2].Revents != 0 {
			return
		}
		if fds[0].Revents != 0 || fds[1].Revents&(unix.POLLHUP|unix.POLLERR|unix.POLLNVAL) != 0 {
			break
		}
	}
	p.release(fmt.Errorf("katnip: panel %s is gone: its holder exited or kitty closed it", p.name()))
	// kitty keeps the window while this process holds the terminal; take it
	// down here, after the anchor if it was the last one, so kitty stays up
	h := p.host
	h.openMu.Lock()
	h.keepAlive(p.id)
	h.closeWindow(p.id)
	h.openMu.Unlock()
}

func (p *Panel) name() string {
	if p.tag != "" {
		return strconv.Quote(p.tag)
	}
	return strconv.FormatUint(p.id, 10)
}

// release ends the panel once: err is what Err reports, nil after Close.
func (p *Panel) release(err error) {
	p.once.Do(func() {
		p.err = err
		var one [8]byte
		one[0] = 1
		unix.Write(p.wake, one[:])
		p.host.mu.Lock()
		if p.host.panels[p.id] == p {
			delete(p.host.panels, p.id)
		}
		p.host.mu.Unlock()
		close(p.done)
	})
}

// closeFiles runs after the watcher can no longer touch them.
func (p *Panel) closeFiles() {
	p.filesOnce.Do(func() {
		p.tty.Close()
		unix.Close(p.pidfd)
		unix.Close(p.wake)
	})
}

// Tag is the name given with [WithTag], empty if none.
func (p *Panel) Tag() string { return p.tag }

// ID is kitty's window id for the panel.
func (p *Panel) ID() uint64 { return p.id }

// TTY is the panel's terminal, open and in raw mode.
func (p *Panel) TTY() *os.File { return p.tty }

// TTYName is the terminal's path, for libraries that open it themselves.
func (p *Panel) TTYName() string { return p.tty.Name() }

// Done is closed when the panel ends, closed or not.
func (p *Panel) Done() <-chan struct{} { return p.done }

// Err says why the panel ended: nil while it lives and after Close.
func (p *Panel) Err() error {
	select {
	case <-p.done:
		return p.err
	default:
		return nil
	}
}

// Close removes the panel and closes its terminal. Call it on a panel that
// ended on its own too, to free the terminal. If it is the last panel, a
// hidden window keeps kitty running until the next Open.
func (p *Panel) Close() error {
	select {
	case <-p.done:
		p.closeFiles()
		return nil
	default:
	}
	h := p.host
	h.openMu.Lock()
	defer h.openMu.Unlock()
	h.keepAlive(p.id)
	p.release(nil)
	err := h.closeWindow(p.id)
	if err == nil {
		// kitty drops the window a beat after replying; the holder going
		// means it is gone, so the next Close or Panels does not see it
		pfd := []unix.PollFd{{Fd: int32(p.pidfd), Events: unix.POLLIN}}
		deadline := time.Now().Add(h.cfg.timeout)
		for time.Now().Before(deadline) {
			n, perr := unix.Poll(pfd, int(time.Until(deadline).Milliseconds())+1)
			if perr != unix.EINTR && (perr != nil || n > 0) {
				break
			}
		}
	}
	p.closeFiles()
	return err
}

func (p *Panel) call(cmd rcPayload) error {
	select {
	case <-p.done:
		return ErrClosed
	default:
	}
	_, err := p.host.rc.call(cmd)
	return err
}

func (p *Panel) match() string { return matchID(p.id) }

// Configure changes the panel's layer shell settings, with the same options
// as [Host.Open]. Settings not named keep their values.
func (p *Panel) Configure(opts ...Option) error {
	c := config{layer: map[string]string{}}
	if err := c.apply(inConfigure, opts); err != nil {
		return err
	}
	if len(c.layer) == 0 {
		return nil
	}
	return p.call(rcResizeOsWindow{Match: p.match(), Action: "os-panel", Incremental: ptr(true), OsPanel: c.panelSettings()})
}

// Resize sets the panel's size in cells.
func (p *Panel) Resize(cols, lines int) error {
	return p.Configure(WithColumns(cols), WithLines(lines))
}

// Move places the panel's top left corner, in pixels; see [WithPosition].
func (p *Panel) Move(x, y int) error {
	return p.Configure(WithPosition(x, y))
}

func (p *Panel) Show() error {
	return p.call(rcResizeOsWindow{Match: p.match(), Action: "show"})
}

func (p *Panel) Hide() error {
	return p.call(rcResizeOsWindow{Match: p.match(), Action: "hide"})
}

// SetOpacity sets the background opacity, 0 to 1. kitty only honours it
// when dynamic_background_opacity is on.
func (p *Panel) SetOpacity(a float64) error {
	return p.call(rcSetBackgroundOpacity{MatchWindow: p.match(), Opacity: &a})
}

// SetColors changes the panel's colors, keyed like kitty.conf (background,
// foreground, color0 to color255, ...). A nil value goes back to the
// configured color, as kitty.conf has it now. Alpha is ignored.
func (p *Panel) SetColors(colors map[string]color.Color) error {
	m := make(map[string]any, len(colors))
	var conf map[string]int
	for k, c := range colors {
		if c == nil {
			// kitty takes null only for nullable colors and paints the rest
			// black, so look the configured value up instead
			if conf == nil {
				var err error
				if conf, err = p.configuredColors(); err != nil {
					return err
				}
			}
			if v, ok := conf[k]; ok {
				m[k] = v
			} else {
				m[k] = nil
			}
			continue
		}
		n := color.NRGBAModel.Convert(c).(color.NRGBA)
		m[k] = int(n.R)<<16 | int(n.G)<<8 | int(n.B)
	}
	return p.call(rcSetColors{MatchWindow: p.match(), Colors: m})
}

func (p *Panel) configuredColors() (map[string]int, error) {
	select {
	case <-p.done:
		return nil, ErrClosed
	default:
	}
	raw, err := p.host.rc.call(rcGetColors{Configured: ptr(true)})
	if err != nil {
		return nil, err
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return nil, fmt.Errorf("katnip: get-colors: decoding the response: %w", err)
	}
	return parseColors(text), nil
}

// parseColors reads get-colors output, one "name #rrggbb" per line. a
// nullable color that is unset is simply absent.
func parseColors(text string) map[string]int {
	out := map[string]int{}
	for line := range strings.Lines(text) {
		f := strings.Fields(line)
		if len(f) != 2 || len(f[1]) != 7 || f[1][0] != '#' {
			continue
		}
		v, err := strconv.ParseUint(f[1][1:], 16, 32)
		if err != nil {
			continue
		}
		out[f[0]] = int(v)
	}
	return out
}

// SetFontSize sets the panel's font size in points.
func (p *Panel) SetFontSize(pt float64) error {
	return p.call(rcAction{MatchWindow: p.match(), Action: "change_font_size current " + strconv.FormatFloat(pt, 'f', -1, 64)})
}

// Pad changes one part of a panel's padding, for [Panel.SetSpacing].
type Pad struct {
	keys []string
	pt   *float64
}

// PadTop, PadRight, PadBottom and PadLeft set one side, in points.
func PadTop(pt float64) Pad    { return Pad{[]string{"padding-top"}, &pt} }
func PadRight(pt float64) Pad  { return Pad{[]string{"padding-right"}, &pt} }
func PadBottom(pt float64) Pad { return Pad{[]string{"padding-bottom"}, &pt} }
func PadLeft(pt float64) Pad   { return Pad{[]string{"padding-left"}, &pt} }

// PadReset puts every side back to kitty.conf's value; pads after it win.
func PadReset() Pad {
	return Pad{keys: []string{"padding-top", "padding-right", "padding-bottom", "padding-left"}}
}

// SetSpacing changes the panel's padding. Sides no pad names keep their
// current value.
func (p *Panel) SetSpacing(pads ...Pad) error {
	m := map[string]any{}
	for _, pad := range pads {
		for _, k := range pad.keys {
			if pad.pt == nil {
				m[k] = nil
			} else {
				m[k] = *pad.pt
			}
		}
	}
	if len(m) == 0 {
		return nil
	}
	return p.call(rcSetSpacing{MatchWindow: p.match(), Settings: m})
}

// Screenshot returns the panel as kitty last rendered it, as PNG.
func (p *Panel) Screenshot() ([]byte, error) {
	select {
	case <-p.done:
		return nil, ErrClosed
	default:
	}
	data, err := p.host.rc.call(rcScreenshot{Match: p.match()})
	if err != nil {
		return nil, err
	}
	var s string
	if err := jsonString(data, &s); err != nil {
		return nil, fmt.Errorf("katnip: screenshot: %w", err)
	}
	return base64.StdEncoding.DecodeString(s)
}

// Event fires user:<name> at the panel, which wakes the shader groups
// listening for it. kitty does not repaint for it; draw a frame afterwards.
func (p *Panel) Event(name string) error {
	return p.call(rcAction{MatchWindow: p.match(), Action: "shader_event " + name})
}

func jsonString(data json.RawMessage, s *string) error {
	if len(data) == 0 {
		return errors.New("empty response")
	}
	return json.Unmarshal(data, s)
}

// makeRaw is cfmakeraw: no echo, no line editing, no signals from ^C.
func makeRaw(fd int) error {
	t, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		return err
	}
	t.Iflag &^= unix.IGNBRK | unix.BRKINT | unix.PARMRK | unix.ISTRIP | unix.INLCR | unix.IGNCR | unix.ICRNL | unix.IXON
	t.Oflag &^= unix.OPOST
	t.Lflag &^= unix.ECHO | unix.ECHONL | unix.ICANON | unix.ISIG | unix.IEXTEN
	t.Cflag &^= unix.CSIZE | unix.PARENB
	t.Cflag |= unix.CS8
	t.Cc[unix.VMIN] = 1
	t.Cc[unix.VTIME] = 0
	return unix.IoctlSetTermios(fd, unix.TCSETS, t)
}
