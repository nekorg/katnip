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
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	// kitty compiles custom shaders before it listens, which takes a while
	// on a cold cache; the wait ends early if kitty exits.
	startupWait  = 30 * time.Second
	announcePoll = 5 * time.Millisecond
	// window user vars katnip sets and reads
	varMark   = "katnip"
	varTag    = "katnip_tag"
	varTTY    = "katnip_tty"
	markPanel = "panel"
	markAnchr = "anchor"
)

var minKitty = [3]int{0, 42, 2}

var errGone = errors.New("katnip: the panel's holder already exited")

// Host is one kitty instance and the panels in it.
type Host struct {
	cfg      config
	rc       *rcClient
	lock     *os.File
	attached bool

	holderOnce sync.Once
	holder     installed

	// openMu orders everything that changes which windows exist, so the
	// keep-alive anchor is never torn down under a panel that needs it.
	openMu sync.Mutex

	mu     sync.Mutex
	inst   *instance
	panels map[uint64]*Panel
	// closing are windows this host asked kitty to close; ls can list them
	// for a while after
	closing map[uint64]bool
	anchor  uint64
	closed  bool
	done    chan struct{}
}

// instance is one running kitty process.
type instance struct {
	pid    int
	cmd    *exec.Cmd
	stderr *tailBuffer
	done   chan struct{}

	// pidfd is closed once kitty is reaped; signalling a closed number
	// could hit whatever reuses it
	mu    sync.Mutex
	pidfd int
}

func (i *instance) signal(sig unix.Signal) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.pidfd >= 0 {
		unix.PidfdSendSignal(i.pidfd, sig, nil, 0)
	}
}

// Start prepares a kitty instance. kitty itself starts with the first
// [Host.Open], so a host that never opens a panel costs nothing.
func Start(opts ...Option) (*Host, error) {
	cfg := newConfig()
	if err := cfg.apply(inStart, opts); err != nil {
		return nil, err
	}
	if cfg.socket == "" {
		dir := os.Getenv("XDG_RUNTIME_DIR")
		if dir == "" {
			dir = os.TempDir()
		}
		cfg.socket = filepath.Join(dir, "katnip-"+strconv.Itoa(os.Getpid())+".sock")
	}
	if err := checkKitty(cfg.kitty); err != nil {
		return nil, err
	}

	h := newHost(cfg)
	if err := h.takeLock(); err != nil {
		return nil, err
	}
	if h.rc.reachable() {
		h.dropLock()
		return nil, fmt.Errorf("katnip: kitty already listens on %s, Attach to it: %w", cfg.socket, ErrBusy)
	}
	if err := os.Remove(cfg.socket); err != nil && !errors.Is(err, os.ErrNotExist) {
		h.dropLock()
		return nil, fmt.Errorf("katnip: clearing a stale socket: %w", err)
	}
	return h, nil
}

// Attach takes control of the instance listening on socket, usually one a
// crashed process started with [WithLifetime]([Detached]). Its panels are
// in [Host.Panels]. Shutting the host down quits that kitty.
func Attach(socket string) (*Host, error) {
	cfg := newConfig()
	cfg.socket = socket
	cfg.lifetime = Detached
	h := newHost(cfg)
	h.attached = true

	if !h.rc.reachable() {
		h.rc.close()
		return nil, ErrNoInstance
	}
	if err := h.takeLock(); err != nil {
		h.rc.close()
		return nil, err
	}
	pid, err := h.rc.peerPID()
	if err != nil {
		h.dropLock()
		return nil, fmt.Errorf("katnip: finding the kitty process: %w", err)
	}
	inst, err := watchInstance(pid, nil, nil)
	if err != nil {
		h.dropLock()
		return nil, err
	}
	h.inst = inst
	go h.reap(inst)
	return h, nil
}

func newHost(cfg config) *Host {
	return &Host{
		cfg:     cfg,
		rc:      &rcClient{path: cfg.socket, timeout: cfg.timeout},
		panels:  map[uint64]*Panel{},
		closing: map[uint64]bool{},
		done:    make(chan struct{}),
	}
}

func checkKitty(bin string) error {
	out, err := exec.Command(bin, "--version").Output()
	if err != nil {
		return fmt.Errorf("katnip: running %s --version: %w", bin, err)
	}
	f := strings.Fields(string(out))
	if len(f) < 2 {
		return fmt.Errorf("katnip: unexpected %s --version output %q", bin, out)
	}
	var v [3]int
	for i, s := range strings.SplitN(f[1], ".", 3) {
		v[i], _ = strconv.Atoi(strings.TrimFunc(s, func(r rune) bool { return r < '0' || r > '9' }))
	}
	for i := range v {
		if v[i] != minKitty[i] {
			if v[i] < minKitty[i] {
				return fmt.Errorf("%w: have %s, need %d.%d.%d", ErrKittyTooOld, f[1], minKitty[0], minKitty[1], minKitty[2])
			}
			break
		}
	}
	return nil
}

func (h *Host) takeLock() error {
	f, err := os.OpenFile(h.cfg.socket+".lock", os.O_CREATE|os.O_RDWR|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("katnip: opening the instance lock: %w", err)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return ErrBusy
		}
		return fmt.Errorf("katnip: taking the instance lock: %w", err)
	}
	h.lock = f
	return nil
}

func (h *Host) dropLock() {
	h.rc.close()
	if h.lock != nil {
		h.lock.Close()
		h.lock = nil
	}
}

// Socket is the instance's control socket.
func (h *Host) Socket() string { return h.cfg.socket }

// Done is closed once the host is shut down or released, or, for a host from
// [Attach], when its kitty exits. A started host outlives its kitty: the
// next Open starts a new one.
func (h *Host) Done() <-chan struct{} { return h.done }

func (h *Host) installedHolder() installed {
	h.holderOnce.Do(func() {
		if h.cfg.holder != nil {
			h.holder = h.cfg.holder.install()
		} else {
			h.holder = DefaultHolder.install()
		}
	})
	return h.holder
}

// Open puts a new panel on screen. It returns once the panel's terminal is
// open and in raw mode.
func (h *Host) Open(opts ...Option) (*Panel, error) {
	c := h.cfg
	c.layer = map[string]string{}
	c.holder = nil
	if err := c.apply(inOpen, opts); err != nil {
		return nil, err
	}
	hold := h.installedHolder()
	if c.holder != nil {
		hold = c.holder.install()
		if hold.keep != nil {
			// the panel's process keeps the image mapped once it runs
			defer hold.keep.Close()
		}
	}
	if c.class == "" {
		c.class = c.tag
		if c.class == "" {
			c.class = "katnip"
		}
	}

	h.openMu.Lock()
	defer h.openMu.Unlock()

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil, ErrClosed
	}
	inst := h.inst
	h.mu.Unlock()

	var id uint64
	var err error
	if inst != nil {
		id, err = h.launch(c, hold)
		if err != nil && h.dying(inst) {
			// kitty took the last window with it and is on its way out
			inst = nil
		}
	}
	if inst == nil {
		if h.attached {
			return nil, ErrClosed
		}
		id, err = h.spawn(c, hold)
	}
	if err != nil {
		return nil, err
	}

	p, err := h.awaitPanel(id, c.tag)
	if err != nil {
		h.closeWindow(id)
		return nil, err
	}
	h.dropAnchor()
	return p, nil
}

// dying reports whether inst exits within the timeout. kitty removes its
// socket before it exits, so a failed call can mean it is quitting.
func (h *Host) dying(inst *instance) bool {
	if h.rc.reachable() {
		return false
	}
	select {
	case <-inst.done:
		return true
	case <-time.After(h.cfg.timeout):
		return false
	}
}

func matchID(id uint64) string { return "id:" + strconv.FormatUint(id, 10) }

// spawn starts kitty with the panel kitten, which makes the first window.
func (h *Host) spawn(c config, hold installed) (uint64, error) {
	args := []string{"+kitten", "panel",
		"--listen-on", "unix:" + h.cfg.socket,
		"-o", "allow_remote_control=socket-only",
		"--class", c.class,
	}
	if c.name != "" {
		args = append(args, "--name", c.name)
	}
	if c.configFile != "" {
		args = append(args, "--config", c.configFile)
	}
	for _, o := range c.overrides {
		args = append(args, "-o", o)
	}
	if c.instanceGroup != "" {
		args = append(args, "--single-instance", "--instance-group", c.instanceGroup)
	}
	if c.hidden {
		args = append(args, "--start-as-hidden")
	}
	for _, kv := range c.panelSettings() {
		args = append(args, "--"+kv)
	}
	args = append(args, hold.command(c.tag)...)

	cmd := exec.Command(h.cfg.kitty, args...)
	stderr := &tailBuffer{max: 4096}
	cmd.Stderr = stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{}
	if h.cfg.lifetime == Owned {
		cmd.SysProcAttr.Pdeathsig = syscall.SIGTERM
	} else {
		cmd.SysProcAttr.Setsid = true
	}
	if err := startPinned(cmd); err != nil {
		return 0, fmt.Errorf("katnip: starting kitty: %w", err)
	}
	inst, err := watchInstance(cmd.Process.Pid, cmd, stderr)
	if err != nil {
		cmd.Process.Kill()
		cmd.Wait()
		return 0, err
	}
	go h.reap(inst)
	// a connection to the kitty that died would fail the first call
	h.rc.close()

	if err := h.awaitSocket(inst); err != nil {
		inst.signal(unix.SIGKILL)
		<-inst.done
		return 0, err
	}
	h.mu.Lock()
	h.inst = inst
	h.mu.Unlock()

	wins, err := h.rc.windows("")
	if err != nil {
		return 0, err
	}
	if len(wins) != 1 {
		return 0, fmt.Errorf("katnip: a new kitty has %d windows, want 1", len(wins))
	}
	id := wins[0].ID
	vars := []string{varMark + "=" + markPanel}
	if c.tag != "" {
		vars = append(vars, varTag+"="+c.tag)
	}
	if _, err := h.rc.call(rcSetUserVars{Match: matchID(id), Var: vars}); err != nil {
		return 0, err
	}
	return id, nil
}

func (h *Host) awaitSocket(inst *instance) error {
	deadline := time.Now().Add(startupWait)
	for {
		if c, err := net.Dial("unix", h.cfg.socket); err == nil {
			c.Close()
			return nil
		}
		select {
		case <-inst.done:
			msg := strings.TrimSpace(inst.stderr.String())
			if msg == "" {
				msg = inst.cmd.ProcessState.String()
			}
			return fmt.Errorf("katnip: kitty exited during startup: %s", msg)
		case <-time.After(10 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("katnip: kitty never opened %s: %w", h.cfg.socket, ErrTimeout)
		}
	}
}

// launch adds a panel to the running instance.
func (h *Host) launch(c config, hold installed) (uint64, error) {
	vars := []string{varMark + "=" + markPanel}
	if c.tag != "" {
		vars = append(vars, varTag+"="+c.tag)
	}
	return h.launchWindow(rcLaunch{
		Args:          hold.command(c.tag),
		Type:          "os-panel",
		OsPanel:       c.panelSettings(),
		Var:           vars,
		OsWindowClass: c.class,
		OsWindowName:  c.name,
		KeepFocus:     ptr(true),
	}, c.hidden)
}

func (h *Host) launchWindow(l rcLaunch, hidden bool) (uint64, error) {
	data, err := h.rc.call(l)
	if err != nil {
		return 0, err
	}
	var s string
	if err := jsonString(data, &s); err != nil {
		return 0, fmt.Errorf("katnip: launch: %w", err)
	}
	id, err := strconv.ParseUint(strings.TrimSpace(s), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("katnip: launch returned %q, not a window id", s)
	}
	if hidden {
		// a launched panel has no start-hidden setting; this lands before
		// the compositor has configured the surface
		if _, err := h.rc.call(rcResizeOsWindow{Match: matchID(id), Action: "hide"}); err != nil {
			return id, err
		}
	}
	return id, nil
}

// awaitPanel waits for window id's holder to announce its terminal, then
// opens it.
func (h *Host) awaitPanel(id uint64, tag string) (*Panel, error) {
	deadline := time.Now().Add(h.cfg.timeout)
	for {
		wins, err := h.rc.windows(matchID(id))
		if err != nil {
			return nil, err
		}
		if len(wins) == 0 {
			return nil, fmt.Errorf("katnip: panel window %d closed before it announced its terminal", id)
		}
		if tty := wins[0].UserVars[varTTY]; tty != "" {
			return h.adopt(wins[0], tag)
		}
		if time.Now().After(deadline) {
			return nil, ErrNoAnnounce
		}
		time.Sleep(announcePoll)
	}
}

// adopt opens a window's terminal and starts watching its holder.
func (h *Host) adopt(w window, tag string) (*Panel, error) {
	name := w.UserVars[varTTY]
	if syscall.Kill(w.PID, 0) == syscall.ESRCH {
		return nil, errGone
	}
	tty, err := os.OpenFile(name, os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, fmt.Errorf("katnip: opening the panel terminal: %w", err)
	}
	if err := makeRaw(int(tty.Fd())); err != nil {
		tty.Close()
		return nil, fmt.Errorf("katnip: raw mode on %s: %w", name, err)
	}
	p, err := newPanel(h, w.ID, tag, tty, w.PID)
	if err != nil {
		tty.Close()
		return nil, err
	}
	h.mu.Lock()
	h.panels[w.ID] = p
	h.mu.Unlock()
	return p, nil
}

// Panels lists the tagged panels in the instance, the ones this host opened
// and any left behind by an earlier process.
func (h *Host) Panels() ([]*Panel, error) {
	h.openMu.Lock()
	defer h.openMu.Unlock()
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil, ErrClosed
	}
	running := h.inst != nil
	h.mu.Unlock()
	if !running {
		return nil, nil
	}

	wins, err := h.rc.windows("")
	if err != nil {
		return nil, err
	}
	var out []*Panel
	for _, w := range wins {
		tag, tagged := w.UserVars[varTag]
		if w.UserVars[varMark] != markPanel || !tagged || w.UserVars[varTTY] == "" {
			continue
		}
		h.mu.Lock()
		p, closing := h.panels[w.ID], h.closing[w.ID]
		h.mu.Unlock()
		if closing {
			continue
		}
		if p == nil {
			if p, err = h.adopt(w, tag); errors.Is(err, errGone) {
				// listed, but its holder already exited: kitty is closing it
				continue
			} else if err != nil {
				return out, err
			}
		}
		out = append(out, p)
	}
	return out, nil
}

// Reload rereads kitty's config files and applies overrides on top. Every
// panel in the instance sees the result.
func (h *Host) Reload(overrides ...string) error {
	if err := h.live(); err != nil {
		return err
	}
	_, err := h.rc.callTimeout(rcLoadConfig{Override: overrides}, max(h.cfg.timeout, startupWait))
	return err
}

func (h *Host) live() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return ErrClosed
	}
	if h.inst == nil {
		return errors.New("katnip: no panel is open yet, so kitty is not running")
	}
	return nil
}

// keepAlive puts up a hidden anchor window before the last panel closes,
// because kitty quits with its last window.
func (h *Host) keepAlive(closing uint64) {
	h.mu.Lock()
	others := 0
	for id := range h.panels {
		if id != closing {
			others++
		}
	}
	skip := h.closed || h.inst == nil || h.anchor != 0 || others > 0
	h.mu.Unlock()
	if skip {
		return
	}
	// panels left behind by an earlier process keep kitty alive too
	if wins, err := h.rc.windows(""); err == nil {
		h.mu.Lock()
		listed := map[uint64]bool{}
		left := false
		for _, w := range wins {
			listed[w.ID] = true
			if w.ID != closing && !h.closing[w.ID] && w.UserVars[varMark] != "" {
				left = true
			}
		}
		for id := range h.closing {
			if !listed[id] {
				delete(h.closing, id)
			}
		}
		h.mu.Unlock()
		if left {
			return
		}
	}
	id, err := h.launchWindow(rcLaunch{
		Args: h.installedHolder().command(markAnchr),
		Type: "os-panel",
		OsPanel: []string{"edge=none", "layer=background", "columns=1px", "lines=1px",
			"focus-policy=not-allowed", "exclusive-zone=0", "override-exclusive-zone=yes"},
		Var:           []string{varMark + "=" + markAnchr},
		OsWindowClass: "katnip-anchor",
		KeepFocus:     ptr(true),
	}, true)
	if err != nil {
		return
	}
	h.mu.Lock()
	h.anchor = id
	h.mu.Unlock()
}

func (h *Host) dropAnchor() {
	h.mu.Lock()
	id := h.anchor
	h.anchor = 0
	h.mu.Unlock()
	if id != 0 {
		h.closeWindow(id)
	}
}

func (h *Host) closeWindow(id uint64) error {
	h.mu.Lock()
	h.closing[id] = true
	h.mu.Unlock()
	_, err := h.rc.call(rcCloseWindow{Match: matchID(id), IgnoreNoMatch: ptr(true)})
	return err
}

// Shutdown closes every panel and quits kitty.
func (h *Host) Shutdown() error {
	h.openMu.Lock()
	defer h.openMu.Unlock()
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return ErrClosed
	}
	h.closed = true
	inst := h.inst
	h.mu.Unlock()

	var err error
	if inst != nil {
		inst.signal(unix.SIGTERM)
		select {
		case <-inst.done:
		case <-time.After(max(h.cfg.timeout, time.Second)):
			inst.signal(unix.SIGKILL)
			<-inst.done
			err = fmt.Errorf("katnip: kitty ignored SIGTERM: %w", ErrTimeout)
		}
		os.Remove(h.cfg.socket)
	}
	h.forget()
	return err
}

// Release lets go of the instance without touching it: kitty and its panels
// keep running for a later [Attach]. Releasing an [Owned] host is a bug and
// panics, since its kitty dies with this process anyway.
func (h *Host) Release() error {
	if h.cfg.lifetime == Owned && !h.attached {
		panic("katnip: Release on an Owned host; start it WithLifetime(Detached)")
	}
	h.openMu.Lock()
	defer h.openMu.Unlock()
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return ErrClosed
	}
	h.closed = true
	h.mu.Unlock()
	h.forget()
	return nil
}

// forget drops every panel handle and the lock, leaving windows alone.
func (h *Host) forget() {
	h.mu.Lock()
	panels := make([]*Panel, 0, len(h.panels))
	for _, p := range h.panels {
		panels = append(panels, p)
	}
	h.mu.Unlock()
	for _, p := range panels {
		p.release(ErrClosed)
	}
	h.dropLock()
	if h.holder.keep != nil {
		h.holder.keep.Close()
	}
	close(h.done)
}

func watchInstance(pid int, cmd *exec.Cmd, stderr *tailBuffer) (*instance, error) {
	fd, err := unix.PidfdOpen(pid, unix.PIDFD_NONBLOCK)
	if err != nil {
		return nil, fmt.Errorf("katnip: watching kitty: %w", err)
	}
	return &instance{pid: pid, pidfd: fd, cmd: cmd, stderr: stderr, done: make(chan struct{})}, nil
}

// reap waits for kitty to exit. A started host starts a new one on the next
// Open; an attached host is over.
func (h *Host) reap(inst *instance) {
	if inst.cmd != nil {
		inst.cmd.Wait()
	} else {
		waitReadable(inst.pidfd)
	}
	inst.mu.Lock()
	unix.Close(inst.pidfd)
	inst.pidfd = -1
	inst.mu.Unlock()
	close(inst.done)

	h.mu.Lock()
	if h.inst == inst {
		h.inst = nil
		h.anchor = 0
		clear(h.closing)
	}
	over := h.attached && !h.closed
	if over {
		h.closed = true
	}
	h.mu.Unlock()
	if over {
		h.forget()
	}
}

func waitReadable(fd int) {
	pfd := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	for {
		if _, err := unix.Poll(pfd, -1); err != unix.EINTR {
			return
		}
	}
}

var spawnReqs chan spawnReq

type spawnReq struct {
	cmd  *exec.Cmd
	done chan error
}

var spawnerOnce sync.Once

// startPinned starts cmd from one OS thread that lives as long as the
// process. The kernel sends the parent-death signal when the thread that
// forked exits, not the process, and Go retires threads freely.
func startPinned(cmd *exec.Cmd) error {
	spawnerOnce.Do(func() {
		spawnReqs = make(chan spawnReq)
		go func() {
			runtime.LockOSThread()
			for r := range spawnReqs {
				r.done <- r.cmd.Start()
			}
		}()
	})
	done := make(chan error, 1)
	spawnReqs <- spawnReq{cmd, done}
	return <-done
}

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	mu  sync.Mutex
	max int
	b   []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if over := len(t.b) - t.max; over > 0 {
		t.b = t.b[over:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(bytes.ToValidUTF8(t.b, nil))
}
