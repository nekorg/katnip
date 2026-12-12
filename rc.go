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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nekorg/katnip/internal/hook"
	"golang.org/x/sys/unix"
)

var (
	rcPrefix = []byte("\x1bP@kitty-cmd")
	rcSuffix = []byte("\x1b\\")
	// rcVersion is what requests claim to be. kitty refuses a client newer
	// than itself, so this is the oldest kitty katnip supports.
	rcVersion = [3]int{0, 42, 2}
)

type rcPayload interface {
	rcName() string
	rcAsync() bool
}

type rcRequest struct {
	Cmd     string `json:"cmd"`
	Version [3]int `json:"version"`
	Async   string `json:"async,omitempty"`
	Payload any    `json:"payload,omitempty"`
}

type rcResponse struct {
	OK    bool            `json:"ok"`
	Data  json.RawMessage `json:"data"`
	Error string          `json:"error"`
}

// rcClient speaks kitty's remote control protocol over the instance socket.
// One connection, redialled after any failure, one request at a time.
type rcClient struct {
	mu      sync.Mutex
	path    string
	timeout time.Duration
	conn    net.Conn
	r       *bufio.Reader
}

var asyncSeq atomic.Uint64

func (c *rcClient) call(p rcPayload) (json.RawMessage, error) {
	return c.send(p.rcName(), p, p.rcAsync(), c.timeout)
}

func (c *rcClient) callTimeout(p rcPayload, d time.Duration) (json.RawMessage, error) {
	return c.send(p.rcName(), p, p.rcAsync(), d)
}

// send runs one command and returns its data field.
func (c *rcClient) send(cmd string, payload any, async bool, d time.Duration) (json.RawMessage, error) {
	req := rcRequest{Cmd: cmd, Version: rcVersion, Payload: payload}
	if async {
		req.Async = "katnip-" + strconv.FormatUint(asyncSeq.Add(1), 10)
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("katnip: encoding %s: %w", cmd, err)
	}
	frame := make([]byte, 0, len(rcPrefix)+len(body)+len(rcSuffix))
	frame = append(append(append(frame, rcPrefix...), body...), rcSuffix...)

	c.mu.Lock()
	defer c.mu.Unlock()
	raw, err := c.roundTrip(frame, d)
	if err != nil {
		c.drop()
		return nil, fmt.Errorf("katnip: %s: %w", cmd, err)
	}

	var resp rcResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("katnip: %s: decoding the response: %w", cmd, err)
	}
	if !resp.OK {
		if strings.Contains(resp.Error, "newer than this kitty instance") {
			return nil, fmt.Errorf("%w: %s", ErrKittyTooOld, resp.Error)
		}
		return nil, fmt.Errorf("katnip: %s: kitty: %s", cmd, resp.Error)
	}
	return resp.Data, nil
}

func (c *rcClient) roundTrip(frame []byte, d time.Duration) ([]byte, error) {
	if c.conn == nil {
		conn, err := net.Dial("unix", c.path)
		if err != nil {
			return nil, err
		}
		c.conn, c.r = conn, bufio.NewReader(conn)
	}
	if d <= 0 {
		d = 5 * time.Second
	}
	c.conn.SetDeadline(time.Now().Add(d))
	if _, err := c.conn.Write(frame); err != nil {
		return nil, timeoutErr(err)
	}
	head := make([]byte, len(rcPrefix))
	if _, err := io.ReadFull(c.r, head); err != nil {
		return nil, timeoutErr(err)
	}
	if !bytes.Equal(head, rcPrefix) {
		return nil, errors.New("unexpected response framing")
	}
	var body []byte
	for {
		chunk, err := c.r.ReadBytes('\\')
		if err != nil {
			return nil, timeoutErr(err)
		}
		body = append(body, chunk...)
		if len(body) >= 2 && body[len(body)-2] == 0x1b {
			return body[:len(body)-2], nil
		}
	}
}

func timeoutErr(err error) error {
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return ErrTimeout
	}
	return err
}

func (c *rcClient) drop() {
	if c.conn != nil {
		c.conn.Close()
	}
	c.conn, c.r = nil, nil
}

func (c *rcClient) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.drop()
}

// peerPID is the pid of the process on the other end of the socket.
func (c *rcClient) peerPID() (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil {
		return 0, errors.New("not connected")
	}
	raw, err := c.conn.(*net.UnixConn).SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *unix.Ucred
	var serr error
	if err := raw.Control(func(fd uintptr) {
		cred, serr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if serr != nil {
		return 0, serr
	}
	return int(cred.Pid), nil
}

// reachable reports whether something answers on the socket.
func (c *rcClient) reachable() bool {
	_, err := c.call(rcLs{})
	return err == nil
}

func ptr[T any](v T) *T { return &v }

// window is the part of kitty's ls output katnip reads.
type window struct {
	ID       uint64            `json:"id"`
	PID      int               `json:"pid"`
	UserVars map[string]string `json:"user_vars"`
}

// windows lists every window in the instance, or the ones match selects.
func (c *rcClient) windows(match string) ([]window, error) {
	data, err := c.call(rcLs{Match: match})
	if err != nil {
		return nil, err
	}
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("katnip: ls: %w", err)
	}
	var oswins []struct {
		Tabs []struct {
			Windows []window `json:"windows"`
		} `json:"tabs"`
	}
	if err := json.Unmarshal([]byte(s), &oswins); err != nil {
		return nil, fmt.Errorf("katnip: ls: %w", err)
	}
	var out []window
	for _, osw := range oswins {
		for _, t := range osw.Tabs {
			out = append(out, t.Windows...)
		}
	}
	return out, nil
}

func init() {
	hook.Send = func(host any, cmd string, payload any) (json.RawMessage, error) {
		h := host.(*Host)
		if err := h.live(); err != nil {
			return nil, err
		}
		return h.rc.send(cmd, payload, rcAsyncNames[cmd], h.cfg.timeout)
	}
}
