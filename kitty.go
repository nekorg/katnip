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
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"time"
)

const esc byte = 0x1b

var (
	kittyMsgPrefix  = []byte("\x1bP@kitty-cmd")
	kittyMsgSuffix  = []byte("\x1b\\")
	kittyMinVersion = [3]uint64{0, 42, 2}
)

// rcTimeout bounds a request/response round trip on the socket transport. A
// wedged kitty must not park the caller forever holding the lock.
const rcTimeout = 5 * time.Second

type kittySockMsg struct {
	Command       string          `json:"cmd"`
	Version       [3]uint64       `json:"version"`
	NoResponse    bool            `json:"no_response,omitempty"`
	Async         string          `json:"async,omitempty"`
	KittyWindowId uint64          `json:"kitty_window_id,omitempty"`
	Payload       json.RawMessage `json:"payload,omitempty"`
}

// transport carries remote control frames to kitty. Two of them exist: a
// panel's own terminal, and an instance's unix socket.
type transport interface {
	// send writes one framed message.
	send(frame []byte) error
	// receive reads one framed response. Only valid when duplex reports true.
	receive() ([]byte, error)
	duplex() bool
	close() error
}

// ttyTransport talks to kitty over the panel's own terminal, by writing the
// remote control escape sequence into the output stream. kitty answers on
// stdin, which a TUI already owns, so this side never reads: commands go out
// with no_response and "self", which needs no window id and no socket. That
// works the same whether the panel is its own kitty process or one window of
// many, which is the point.
//
// The writer must not interleave with the rest of the terminal output. For a
// vaxis app that is its control writer, not stdout.
type ttyTransport struct {
	mu sync.Mutex
	w  io.Writer
}

func (t *ttyTransport) send(frame []byte) error {
	t.mu.Lock()
	defer t.mu.Unlock()

	w := t.w
	if w == nil {
		w = os.Stdout
	}
	if _, err := w.Write(frame); err != nil {
		return fmt.Errorf("writing remote control frame: %w", err)
	}
	return nil
}

func (t *ttyTransport) receive() ([]byte, error) {
	return nil, fmt.Errorf("katnip: this client talks over its own terminal and cannot read responses")
}

func (t *ttyTransport) duplex() bool { return false }

func (t *ttyTransport) close() error { return nil }

func (t *ttyTransport) setWriter(w io.Writer) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.w = w
}

// sockTransport talks to a kitty instance over its --listen-on socket. It
// dials lazily and drops the connection after a failed write, so the next
// command redials instead of the client needing to be rebuilt.
type sockTransport struct {
	path    string
	conn    net.Conn
	reader  *bufio.Reader
	timeout time.Duration
}

func (t *sockTransport) deadline() time.Time {
	d := t.timeout
	if d <= 0 {
		d = rcTimeout
	}
	return time.Now().Add(d)
}

func (t *sockTransport) connect() error {
	if t.conn != nil {
		return nil
	}
	conn, err := net.Dial("unix", t.path)
	if err != nil {
		return fmt.Errorf("failed to connect to kitty socket: %w", err)
	}
	t.conn = conn
	t.reader = bufio.NewReader(conn)
	return nil
}

func (t *sockTransport) send(frame []byte) error {
	if err := t.connect(); err != nil {
		return err
	}
	t.conn.SetWriteDeadline(t.deadline())
	defer func() {
		if t.conn != nil {
			t.conn.SetWriteDeadline(time.Time{})
		}
	}()

	if _, err := t.conn.Write(frame); err != nil {
		t.drop()
		return fmt.Errorf("failed to write message: %w", err)
	}
	return nil
}

func (t *sockTransport) receive() ([]byte, error) {
	if t.conn == nil {
		return nil, fmt.Errorf("katnip: not connected")
	}
	t.conn.SetReadDeadline(t.deadline())
	defer func() {
		if t.conn != nil {
			t.conn.SetReadDeadline(time.Time{})
		}
	}()

	if _, err := io.ReadFull(t.reader, make([]byte, len(kittyMsgPrefix))); err != nil {
		t.drop()
		return nil, fmt.Errorf("failed to read response header: %w", err)
	}
	frame, err := t.readFrame()
	if err != nil {
		t.drop()
		return nil, err
	}
	return frame, nil
}

func (t *sockTransport) readFrame() ([]byte, error) {
	var buf bytes.Buffer
	for {
		b, err := t.reader.ReadByte()
		if err != nil {
			return nil, fmt.Errorf("reading frame: %w", err)
		}

		if b == esc {
			next, err := t.reader.ReadByte()
			if err != nil {
				return nil, fmt.Errorf("reading frame: %w", err)
			}
			if next == '\\' {
				return buf.Bytes(), nil
			}

			buf.WriteByte(b)
			buf.WriteByte(next)
			continue
		}
		buf.WriteByte(b)
	}
}

func (t *sockTransport) drop() {
	if t.conn != nil {
		t.conn.Close()
	}
	t.conn = nil
	t.reader = nil
}

func (t *sockTransport) duplex() bool { return true }

func (t *sockTransport) close() error {
	if t.conn == nil {
		return nil
	}
	err := t.conn.Close()
	t.drop()
	return err
}

// Kitty sends remote control commands to kitty.
type Kitty struct {
	mu sync.Mutex
	tr transport
	// self addresses every command at the window this process runs in,
	// which is what a panel controlling itself wants. Without it a command
	// lands on whichever window kitty considers active, which for a panel
	// is somebody else's.
	self bool
}

// NewSelfKitty returns a client that controls the panel this process runs in,
// by writing remote control escape sequences to w. Every command carries
// "self", so it needs neither a socket nor a window id.
//
// w must not interleave with the rest of the terminal output; pass nil and
// call [Kitty.SetWriter] once the TUI exists. Until then commands go to
// os.Stdout.
func NewSelfKitty(w io.Writer) *Kitty {
	return &Kitty{tr: &ttyTransport{w: w}, self: true}
}

// SetWriter points a self client at its terminal. Call it as soon as
// whatever owns the terminal is up.
func (k *Kitty) SetWriter(w io.Writer) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if t, ok := k.tr.(*ttyTransport); ok {
		t.setWriter(w)
	}
}

// NewKitty returns a client that talks to a kitty instance over its
// --listen-on socket.
//
// Deprecated: a panel controlling itself should use [NewSelfKitty], which
// needs no socket and no window id. This remains for driving an instance
// from the outside, which is what [Host] does.
func NewKitty(socketPath string) *Kitty {
	return &Kitty{tr: &sockTransport{path: socketPath}}
}

func (k *Kitty) Close() error {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.tr.close()
}

func packMsg(msg []byte) []byte {
	frame := make([]byte, 0, len(kittyMsgPrefix)+len(msg)+len(kittyMsgSuffix))
	frame = append(frame, kittyMsgPrefix...)
	frame = append(frame, msg...)
	frame = append(frame, kittyMsgSuffix...)
	return frame
}

// withSelf adds "self" to a payload that does not already say who it is for.
// A caller that set "self" or "match" itself is left alone.
func withSelf(p []byte) ([]byte, error) {
	fields := map[string]json.RawMessage{}
	if len(p) > 0 {
		if err := json.Unmarshal(p, &fields); err != nil {
			return nil, fmt.Errorf("payload must be a JSON object to be self-addressed: %w", err)
		}
	}
	if _, ok := fields["self"]; ok {
		return p, nil
	}
	if _, ok := fields["match"]; ok {
		return p, nil
	}
	fields["self"] = json.RawMessage("true")
	return json.Marshal(fields)
}

// Dispatch sends a command without waiting for a result. Over a panel's own
// terminal there is nothing to wait for, so a command kitty rejects fails
// silently; use [Kitty.Command] when the answer matters.
func (k *Kitty) Dispatch(cmd string, payload any) error {
	k.mu.Lock()
	defer k.mu.Unlock()

	_, err := k.command(cmd, payload, false, false)
	return err
}

// Command sends a command and returns kitty's response. It needs a transport
// that can read, so it is for driving an instance over a socket, not for a
// panel talking to itself.
func (k *Kitty) Command(cmd string, payload any) (map[string]any, error) {
	k.mu.Lock()
	defer k.mu.Unlock()

	return k.command(cmd, payload, true, false)
}

// CommandTimeout runs a command with a custom socket deadline (for slow
// operations like load-config that may compile shaders).
func (k *Kitty) CommandTimeout(cmd string, payload any, timeout time.Duration) (map[string]any, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if st, ok := k.tr.(*sockTransport); ok {
		prev := st.timeout
		st.timeout = timeout
		defer func() { st.timeout = prev }()
	}
	return k.command(cmd, payload, true, false)
}

// sends an asynchronous kitty rc command (like screenshot) that requires an async id.
func (k *Kitty) AsyncCommand(cmd string, payload any) (map[string]any, error) {
	k.mu.Lock()
	defer k.mu.Unlock()

	return k.command(cmd, payload, true, true)
}

func (k *Kitty) command(cmd string, payload any, wantResponse, isAsync bool) (map[string]any, error) {
	var p []byte
	var err error
	// easiest way to induce omitempty for payload
	if payload != nil {
		p, err = json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("failed to mashal payload: %w", err)
		}
	}

	if k.self {
		if p, err = withSelf(p); err != nil {
			return nil, err
		}
	}

	// Asking for a response over a panel's terminal would leave the reply
	// in the TUI's input stream, so that combination is refused rather than
	// silently answered with nothing.
	if wantResponse && !k.tr.duplex() {
		_, err := k.tr.receive()
		return nil, err
	}

	msg := kittySockMsg{
		Command:    cmd,
		Version:    kittyMinVersion,
		NoResponse: !wantResponse,
		Payload:    p,
	}
	if isAsync {
		msg.Async = fmt.Sprintf("katnip-%d", time.Now().UnixNano())
	}

	msgBytes, err := json.Marshal(msg)
	if err != nil {
		return nil, fmt.Errorf("failed to mashal message: %w", err)
	}

	if err := k.tr.send(packMsg(msgBytes)); err != nil {
		return nil, err
	}
	if !wantResponse {
		return nil, nil
	}

	respBytes, err := k.tr.receive()
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}

	var resp map[string]any
	if err = json.Unmarshal(respBytes, &resp); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}

	respOk, ok := resp["ok"].(bool)
	if !ok {
		return nil, fmt.Errorf("invalid response schema: field 'ok' is missing/invalid.")
	}

	if !respOk {
		respError, ok := resp["error"].(string)
		if !ok {
			return nil, fmt.Errorf("invalid response schema: field 'error' is missing/invalid")
		}

		return nil, fmt.Errorf("kitty error: %s", respError)
	}

	return resp, nil
}

// SetFontSize changes the font size of this panel's OS window.
//
// It goes through the action command rather than set-font-size, because
// set-font-size ignores who asked and always resizes kitty's active OS
// window.
func (k *Kitty) SetFontSize(size int) error {
	return k.Dispatch("action", map[string]any{
		"action": fmt.Sprintf("change_font_size current %d", size),
	})
}

// ShaderEvent fires user:<name> at this panel only, which turns on the
// shader groups listening for it (see the shader package). kitty does not
// repaint for it, so draw a frame afterwards.
func (k *Kitty) ShaderEvent(name string) error {
	return k.Dispatch("action", map[string]any{
		"action": "shader_event " + name,
	})
}

func (k *Kitty) SetOpacity(opacity float64) error {
	return k.Dispatch("set-background-opacity", map[string]float64{"opacity": opacity})
}

// sets window padding/margin values (keys like "padding-top", values in points or nil for default).
func (k *Kitty) SetSpacing(settings map[string]any) error {
	return k.Dispatch("set-spacing", map[string]any{"settings": settings})
}

// sets terminal colors (keys like "background"/"foreground", values as 24-bit rgb ints).
func (k *Kitty) SetColors(colors map[string]any) error {
	return k.Dispatch("set-colors", map[string]any{"colors": colors})
}

// applies incremental os-panel layer-shell settings on this panel.
func (k *Kitty) SetPanelSettings(settings []string) error {
	return k.Dispatch("resize-os-window", map[string]any{
		"action":      "os-panel",
		"incremental": true,
		"os_panel":    settings,
	})
}

// Resize sets the panel's size in cells. kitty's "incremental" means "change
// only the settings I named", not "treat these as offsets": the values are
// absolute.
func (k *Kitty) Resize(columns, lines int) error {
	return k.Dispatch("resize-os-window", map[string]any{
		"action":      "os-panel",
		"incremental": true,
		"os_panel": []string{
			fmt.Sprintf("lines=%d", lines),
			fmt.Sprintf("columns=%d", columns),
		},
	})
}

// Move places the panel at the given margins from the top left of its
// output. Only meaningful for a panel on no edge.
func (k *Kitty) Move(x, y int) error {
	return k.Dispatch("resize-os-window", map[string]any{
		"action":      "os-panel",
		"incremental": true,
		"os_panel": []string{
			fmt.Sprintf("margin-left=%d", x),
			fmt.Sprintf("margin-top=%d", y),
		},
	})
}

func (k *Kitty) Show() error {
	return k.Dispatch("resize-os-window", map[string]string{
		"action": "show",
	})
}

func (k *Kitty) Hide() error {
	return k.Dispatch("resize-os-window", map[string]string{
		"action": "hide",
	})
}

func (k *Kitty) ToggleVisibility() error {
	return k.Dispatch("resize-os-window", map[string]string{
		"action": "toggle-visibility",
	})
}

type ScreenshotOptions struct {
	Match      string
	MatchTab   string
	OutputPath string
}

// grabs a png screenshot over kitty's socket rc.
// returns png bytes when OutputPath is empty; otherwise kitty writes the file directly.
func (k *Kitty) Screenshot(opts ScreenshotOptions) ([]byte, error) {
	payload := map[string]any{}
	if opts.Match != "" {
		payload["match"] = opts.Match
	}
	if opts.MatchTab != "" {
		payload["match_tab"] = opts.MatchTab
	}
	if opts.OutputPath != "" {
		payload["output_path"] = opts.OutputPath
	}

	resp, err := k.AsyncCommand("screenshot", payload)
	if err != nil {
		return nil, err
	}
	if opts.OutputPath != "" {
		return nil, nil
	}
	raw, ok := resp["data"].(string)
	if !ok {
		return nil, fmt.Errorf("screenshot: missing data field")
	}
	pngBytes, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return nil, fmt.Errorf("screenshot: invalid base64: %w", err)
	}
	return pngBytes, nil
}
