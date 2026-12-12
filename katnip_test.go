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
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestOptionScope(t *testing.T) {
	c := newConfig()
	if err := c.apply(inOpen, []Option{WithSocket("x")}); err == nil || !strings.Contains(err.Error(), "WithSocket cannot be used in Open") {
		t.Fatalf("WithSocket in Open: %v", err)
	}
	if err := c.apply(inConfigure, []Option{WithTag("x")}); err == nil {
		t.Fatal("WithTag in Configure should fail")
	}
	if err := c.apply(inStart, []Option{WithHolder(DefaultHolder), WithTimeout(time.Second)}); err != nil {
		t.Fatal(err)
	}
	if err := c.apply(inOpen, []Option{WithHolder(DefaultHolder), nil}); err != nil {
		t.Fatal(err)
	}
}

func TestPanelSettings(t *testing.T) {
	c := newConfig()
	err := c.apply(inOpen, []Option{
		WithEdge(EdgeBottom), WithLines(2), WithPixelSize(300, 0), WithFocus(FocusNotAllowed),
		WithLayer(LayerTop), WithOutput("eDP-1"), WithExclusiveZone(0), WithHideOnFocusLoss(),
		WithMargins(1, 2, 3, 4), WithPosition(10, 20),
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"columns=300px", "edge=bottom", "exclusive-zone=0", "focus-policy=not-allowed",
		"hide-on-focus-loss=yes", "layer=top", "lines=2", "margin-bottom=3", "margin-left=10",
		"margin-right=2", "margin-top=20", "output-name=eDP-1", "override-exclusive-zone=yes",
	}
	if got := c.panelSettings(); !slices.Equal(got, want) {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

func TestAutoExclusiveZone(t *testing.T) {
	c := newConfig()
	if err := c.apply(inConfigure, []Option{WithExclusiveZone(30), WithAutoExclusiveZone()}); err != nil {
		t.Fatal(err)
	}
	if got := c.panelSettings(); !slices.Equal(got, []string{"override-exclusive-zone=no"}) {
		t.Fatal(got)
	}
}

func TestTailBuffer(t *testing.T) {
	b := &tailBuffer{max: 4}
	io.WriteString(b, "abc")
	io.WriteString(b, "defg")
	if b.String() != "defg" {
		t.Fatal(b.String())
	}
}

// mockKitty answers every request on a unix socket with reply(cmd, payload).
func mockKitty(t *testing.T, reply func(cmd string, payload json.RawMessage) any) string {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "k.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				r := bufio.NewReader(c)
				for {
					if _, err := io.ReadFull(r, make([]byte, len(rcPrefix))); err != nil {
						return
					}
					var body []byte
					for !bytes.HasSuffix(body, rcSuffix) {
						chunk, err := r.ReadBytes('\\')
						if err != nil {
							return
						}
						body = append(body, chunk...)
					}
					var req struct {
						Cmd     string          `json:"cmd"`
						Payload json.RawMessage `json:"payload"`
					}
					json.Unmarshal(body[:len(body)-2], &req)
					out, _ := json.Marshal(reply(req.Cmd, req.Payload))
					c.Write(append(append(append([]byte{}, rcPrefix...), out...), rcSuffix...))
				}
			}()
		}
	}()
	return sock
}

func TestRCClient(t *testing.T) {
	var seen []string
	sock := mockKitty(t, func(cmd string, payload json.RawMessage) any {
		seen = append(seen, cmd+" "+string(payload))
		switch cmd {
		case "ls":
			return map[string]any{"ok": true, "data": `[{"tabs":[{"windows":[{"id":7,"pid":1,"user_vars":{"katnip":"panel"}}]}]}]`}
		case "close-window":
			return map[string]any{"ok": false, "error": "No matching windows"}
		default:
			return map[string]any{"ok": false, "error": "The kitty client you are using to send remote commands is newer than this kitty instance. This is not supported."}
		}
	})
	c := &rcClient{path: sock, timeout: time.Second}
	defer c.close()

	wins, err := c.windows("id:7")
	if err != nil || len(wins) != 1 || wins[0].ID != 7 || wins[0].UserVars[varMark] != markPanel {
		t.Fatalf("windows: %v %v", wins, err)
	}
	if _, err := c.call(rcCloseWindow{Match: "id:9"}); err == nil || !strings.Contains(err.Error(), "No matching windows") {
		t.Fatalf("close-window: %v", err)
	}
	if _, err := c.call(rcAction{Action: "x"}); !errors.Is(err, ErrKittyTooOld) {
		t.Fatalf("version refusal: %v", err)
	}
	if pid, err := c.peerPID(); err != nil || pid != os.Getpid() {
		t.Fatalf("peer pid %d %v", pid, err)
	}
	if seen[0] != `ls {"match":"id:7"}` {
		t.Fatalf("payload %s", seen[0])
	}
}

func TestRCTimeout(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "k.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		c, _ := l.Accept()
		if c != nil {
			defer c.Close()
			time.Sleep(time.Second)
		}
	}()
	c := &rcClient{path: sock, timeout: 50 * time.Millisecond}
	if _, err := c.call(rcLs{}); !errors.Is(err, ErrTimeout) {
		t.Fatalf("want ErrTimeout, got %v", err)
	}
}

func TestExecutableInstall(t *testing.T) {
	rt := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", rt)
	img := []byte("#!/bin/sh\nexec sleep 1\n")
	in := Executable("katnip-test-hold", img).install()
	if !in.exe || !strings.HasPrefix(in.argv[0], filepath.Join(rt, "katnip-test-hold")+"/") {
		t.Fatalf("installed at %v", in.argv)
	}
	fi, err := os.Stat(in.argv[0])
	if err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("%v %v", fi, err)
	}
	if got := in.command("bar"); !slices.Equal(got, []string{in.argv[0], "bar"}) {
		t.Fatal(got)
	}
	// a tampered file is rewritten
	os.WriteFile(in.argv[0], []byte("bad"), 0o700)
	again := Executable("katnip-test-hold", img).install()
	if b, _ := os.ReadFile(again.argv[0]); !bytes.Equal(b, img) {
		t.Fatal("tampered holder reused")
	}
	if got := Command("a", "b").install().command("tag"); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatal(got)
	}
}

func TestMemfdInstall(t *testing.T) {
	f, err := memfdInstall("katnip-test", []byte("#!/bin/sh\nexit 3\n"))
	if err != nil {
		t.Skip(err)
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || fi.Size() == 0 {
		t.Fatal(fi, err)
	}
}

func TestReleaseOwnedPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("no panic")
		}
	}()
	h := newHost(newConfig())
	h.Release()
}

func TestParseColors(t *testing.T) {
	got := parseColors("active_border_color #00ff00\nbackground          #0f1419\ncolor10             #aad94c\nforeground #bfbdb6\nnonsense\n")
	want := map[string]int{"active_border_color": 0x00ff00, "background": 0x0f1419, "color10": 0xaad94c, "foreground": 0xbfbdb6}
	if !maps.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
