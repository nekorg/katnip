// Copyright (c) 2025 Nekorg All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.
//
// SPDX-License-Identifier: bsd

//go:build linux

package shader_test

import (
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"fmt"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/nekorg/katnip/shader"
)

// The store against a real kitty, in a headless sway so nothing shows up on
// the desktop. Opt in with KATNIP_INTEGRATION=1, it needs sway, grim, kitty
// and slangc, and takes a while: kitty compiles the pipeline first.
//
// The test binary runs itself inside kitty as the program drawing the strip,
// testdata/store/draw.slang paints what persist holds as test colors and the
// test reads them back off screenshots.

const (
	childEnv   = "KATNIP_STORE_CHILD"
	storeEvent = "katnip-store-test"
	appID      = "katnip-store-test"
	slotTexels = 29000 // leaves room for few pages, so a heal is quick
	pageTexels = 1800
)

func TestMain(m *testing.M) {
	if dir := os.Getenv(childEnv); dir != "" {
		if err := child(dir); err != nil {
			os.WriteFile(filepath.Join(dir, "child.err"), []byte(err.Error()), 0o644)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func expect(off int, seed byte) byte {
	return byte(off*31 + (off>>8)*7 + int(seed)*101)
}

// child draws the strip. It takes commands from dir/cmd: "seed P S" rewrites
// page P with seed S, "wipe" has update.slang zero persist for a while, the
// way kitty leaves it when it grows its textures. No Resend follows, only the
// background resend can heal it.
func child(dir string) error {
	out := os.Stdout
	fmt.Fprint(out, "\x1b[?25l\x1b[2J\x1b[2;1Hkatnip store test \x1b[41m      \x1b[0m 0123456789")
	// remote control over our own tty, kitty runs with allow_remote_control
	if _, err := fmt.Fprintf(out, "\x1bP@kitty-cmd"+`{"cmd":"action","version":[0,42,2],"no_response":true,"payload":{"action":"shader_event %s"}}`+"\x1b\\", storeEvent); err != nil {
		return err
	}
	var (
		st    *shader.Store
		px    []byte
		enc   *shader.Encoder
		seeds []byte
		lastW int
		lastH int
		wipe  time.Time
		done  = map[string]bool{}
	)
	write := func(page int, seed byte) error {
		b := make([]byte, st.PageBytes())
		for i := range b {
			b[i] = expect(page*len(b)+i, seed)
		}
		seeds[page] = seed
		return st.Write(page*len(b), b)
	}
	for {
		w, h, err := winsize()
		if err != nil {
			return err
		}
		dirty := false
		if w != lastW || h != lastH {
			l := shader.StoreLayout{Width: w, Height: h, PageTexels: pageTexels, SlotTexels: slotTexels}
			if st == nil {
				st, err = shader.NewStore(l)
			} else {
				err = st.Relayout(l)
			}
			if err != nil {
				return err
			}
			st.SetInterval(time.Second / 60)
			st.SetBackground(true)
			px = make([]byte, w*3)
			if enc, err = shader.NewEncoder(px, st.FieldBytes()); err != nil {
				return err
			}
			seeds = make([]byte, st.Pages())
			for p := range st.Pages() {
				if err := write(p, 1); err != nil {
					return err
				}
			}
			lastW, lastH, dirty = w, h, true
		}
		cmd, _ := os.ReadFile(filepath.Join(dir, "cmd"))
		for _, line := range strings.Split(strings.TrimSpace(string(cmd)), "\n") {
			if line == "" || done[line] {
				continue
			}
			done[line] = true
			f := strings.Fields(line)
			switch f[0] {
			case "seed":
				p, _ := strconv.Atoi(f[1])
				s, _ := strconv.Atoi(f[2])
				if err := write(p, byte(s)); err != nil {
					return err
				}
				dirty = true
			case "wipe":
				// long enough that kitty draws it whatever frames it skips
				wipe, dirty = time.Now().Add(100*time.Millisecond), true
			}
		}
		now := time.Now()
		wiping := now.Before(wipe)
		if at, ok := st.Next(now); dirty || wiping || ok && !now.Before(at) || !wipe.IsZero() && !wiping {
			if !wiping {
				wipe = time.Time{}
			}
			data := enc.Data()
			if err := st.Encode(now, enc.Fields(), data); err != nil {
				return err
			}
			copy(data[st.PageBytes():], seeds)
			data[st.PageBytes()+len(seeds)] = 0
			if wiping {
				data[st.PageBytes()+len(seeds)] = 1
			}
			enc.Seal()
			if err := place(out, px, w); err != nil {
				return err
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func winsize() (int, int, error) {
	var ws [4]uint16
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, 1, syscall.TIOCGWINSZ, uintptr(unsafe.Pointer(&ws))); e != 0 {
		return 0, 0, e
	}
	return int(ws[2]), int(ws[3]), nil
}

// place draws the strip at the top left as image 1, replacing the last one.
func place(out *os.File, px []byte, w int) error {
	var z bytes.Buffer
	zw := zlib.NewWriter(&z)
	zw.Write(px)
	zw.Close()
	data := base64.StdEncoding.EncodeToString(z.Bytes())
	var b strings.Builder
	b.WriteString("\x1b[s\x1b[H")
	for i := 0; i < len(data); i += 4096 {
		chunk := data[i:min(i+4096, len(data))]
		more := 0
		if i+4096 < len(data) {
			more = 1
		}
		if i == 0 {
			fmt.Fprintf(&b, "\x1b_Ga=T,f=24,o=z,s=%d,v=1,i=1,p=1,q=2,C=1,m=%d;%s\x1b\\", w, more, chunk)
		} else {
			fmt.Fprintf(&b, "\x1b_Gm=%d;%s\x1b\\", more, chunk)
		}
	}
	b.WriteString("\x1b[u")
	_, err := out.WriteString(b.String())
	return err
}

type harness struct {
	t   *testing.T
	dir string
	env []string
}

func (h *harness) run(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Env = h.env
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %v: %v: %s", name, args, err, out)
	}
	return nil
}

func (h *harness) start(name string, args ...string) {
	cmd := exec.Command(name, args...)
	cmd.Env = h.env
	log, _ := os.Create(filepath.Join(h.dir, filepath.Base(name)+".log"))
	cmd.Stdout, cmd.Stderr = log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() {
		syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		cmd.Wait()
		log.Close()
	})
}

type colors struct {
	bulk          map[string]int
	marker, slots string
	image         string
}

func classify(r, g, b, _ uint32) string {
	r, g, b = r>>8, g>>8, b>>8
	switch {
	case g > 200 && r < 60 && b < 60:
		return "green"
	case r > 200 && g < 60 && b < 60:
		return "red"
	case r > 200 && g > 200 && b < 60:
		return "yellow"
	case r > 150 && r < 220 && r == g && g == b:
		return "gray"
	}
	return "other"
}

// look takes a screenshot of the bar and reads the test colors off it.
func (h *harness) look() colors {
	path := filepath.Join(h.dir, "shot.png")
	if err := h.run("grim", "-g", "0,0 1920x42", path); err != nil {
		h.t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		h.t.Fatal(err)
	}
	defer f.Close()
	img, err := png.Decode(f)
	if err != nil {
		h.t.Fatal(err)
	}
	at := func(x, y int) string { return classify(img.At(x, y).RGBA()) }
	c := colors{bulk: map[string]int{}}
	// content starts a pixel or so in, kitty centres its cells
	for x := 8; x < img.Bounds().Dx()-8; x++ {
		c.bulk[at(x, 10)]++
	}
	c.marker, c.slots, c.image = at(100, 31), at(300, 31), at(500, 31)
	return c
}

func (h *harness) waitFor(what string, timeout time.Duration, ok func(colors) bool) colors {
	h.t.Helper()
	end := time.Now().Add(timeout)
	var c colors
	for time.Now().Before(end) {
		if b, err := os.ReadFile(filepath.Join(h.dir, "child.err")); err == nil {
			h.t.Fatalf("child: %s", b)
		}
		c = h.look()
		if c.bulk["red"] > 0 || c.marker == "red" || c.slots == "red" {
			h.t.Fatalf("%s: wrong data shown as ready: %+v", what, c)
		}
		if ok(c) {
			h.t.Logf("%s after %v: %+v", what, timeout-time.Until(end), c)
			return c
		}
		time.Sleep(150 * time.Millisecond)
	}
	h.t.Fatalf("%s: timed out at %+v", what, c)
	return c
}

func (h *harness) send(line string) {
	f, err := os.OpenFile(filepath.Join(h.dir, "cmd"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		h.t.Fatal(err)
	}
	fmt.Fprintln(f, line)
	f.Close()
}

func allGreen(c colors) bool {
	return len(c.bulk) == 1 && c.bulk["green"] > 0 && c.marker == "green" &&
		(c.slots == "green" || c.slots == "yellow") && c.image == "green"
}

func TestStoreInKitty(t *testing.T) {
	if os.Getenv("KATNIP_INTEGRATION") == "" {
		t.Skip("set KATNIP_INTEGRATION=1 to run against a real kitty")
	}
	for _, bin := range []string{"sway", "grim", "kitty", "slangc"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("no %s", bin)
		}
	}
	// wayland sockets live under 108 bytes, t.TempDir is too deep
	rt, err := os.MkdirTemp("", "kst")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(rt) })
	h := &harness{t: t, dir: t.TempDir()}
	h.env = []string{
		"HOME=" + os.Getenv("HOME"), "PATH=" + os.Getenv("PATH"),
		"XDG_RUNTIME_DIR=" + rt, "WLR_BACKENDS=headless", "WLR_LIBINPUT_NO_DEVICES=1", "WLR_RENDERER=gles2",
		"XDG_CACHE_HOME=" + filepath.Join(h.dir, "cache"), "KITTY_CONFIG_DIRECTORY=" + filepath.Join(h.dir, "conf"),
	}
	conf := filepath.Join(h.dir, "sway.conf")
	os.WriteFile(conf, []byte("output HEADLESS-1 resolution 1920x1080\ndefault_border none\ndefault_floating_border none\n"+
		"for_window [app_id=\""+appID+"\"] floating enable, resize set 1920 42, move position 0 0\n"), 0o644)
	h.start("sway", "-c", conf)
	for i := 0; ; i++ {
		if _, err := os.Stat(filepath.Join(rt, "wayland-1")); err == nil {
			break
		}
		if i > 100 {
			t.Fatal("sway did not start")
		}
		time.Sleep(50 * time.Millisecond)
	}
	h.env = append(h.env, "WAYLAND_DISPLAY=wayland-1")

	ov, err := shader.Install(filepath.Join(h.dir, "fx"), shader.Pipeline{
		Files:    os.DirFS("testdata/store"),
		Textures: []string{"a", "persist"},
		Groups: []shader.Group{
			{On: storeEvent, Output: "a", Shaders: []string{"update.slang"}},
			{Attach: true, Output: "persist", Shaders: []string{shader.StoreCopy}},
			{Attach: true, Shaders: []string{"draw.slang"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	self, _ := os.Executable()
	kenv := append([]string{}, h.env...)
	h.env = append(h.env, childEnv+"="+h.dir)
	h.start("kitty", "--config", "NONE", "--class", appID, "-o", ov, "-o", "allow_remote_control=yes",
		"-o", "linux_display_server=wayland", "-o", "confirm_os_window_close=0",
		self, "-test.run=^$")
	h.env = kenv

	h.waitFor("first fill", 90*time.Second, allGreen)

	// pages that change go out again, the rest stay where they are
	h.send("seed 1 2")
	h.send("seed 3 9")
	h.waitFor("rewrite", 10*time.Second, allGreen)

	// persist gone behind the store's back
	h.send("wipe")
	h.waitFor("wipe seen", 10*time.Second, func(c colors) bool { return c.marker == "green" && c.bulk["gray"] > 1000 })
	h.waitFor("healed", 20*time.Second, allGreen)
}
