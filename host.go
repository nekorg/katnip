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
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A Host is one kitty process that many panels live in.
//
// Every panel is an OS window created over remote control, which costs a few
// megabytes instead of the couple of hundred a whole kitty process costs. The
// panels share the instance's configuration, so anything that would have been
// a per-panel --config or -o belongs on [HostConfig] instead.

const (
	hostSocketWait       = 10 * time.Second
	hostShaderSocketWait = 30 * time.Second
	// hostExitWait is how long Close gives the instance to notice its last
	// window has gone before killing it.
	hostExitWait = 2 * time.Second
	// hostPollInterval is how often the host re-reads its window list to
	// notice panels that have gone. There is no push notification for a
	// closed window, so this is what backs Panel.Wait.
	hostPollInterval = time.Second
	// hurryInterval is the same question asked faster, right after a panel
	// has been told to exit.
	hurryInterval = 25 * time.Millisecond
	// panelVar tags a window as one of ours, so it can be addressed
	// without depending on a window id.
	panelVar = "katnip_panel"
)

// HostConfig describes the kitty instance panels will live in.
type HostConfig struct {
	// Socket is the control socket to listen on, as a path. Required.
	Socket string

	// ConfigFile is kitty's --config for the whole instance. "NONE"
	// ignores the user's kitty.conf.
	ConfigFile string
	// KittyOverrides are -o settings for the whole instance. Panels cannot
	// carry their own, so everything a panel needs goes here.
	KittyOverrides []string

	// InstanceGroup keeps this instance from being joined by unrelated
	// kitty invocations.
	InstanceGroup string
	// KittyCmd is the kitty binary, default "kitty".
	KittyCmd string
}

// Host is a kitty instance that hosts panels.
type Host struct {
	mu     sync.Mutex
	k      *Kitty
	socket string

	// proc is the kitty process, for an instance this Host started. Nil
	// when this Host attached to one somebody else owns.
	proc  *exec.Cmd
	owned bool
	// exited is closed once proc is gone, which takes every panel with it.
	exited chan struct{}

	panels map[string]*Panel

	closeOnce sync.Once
	done      chan struct{}
}

// Spawn starts a kitty instance whose first window is the panel first, and
// returns a host that puts further panels in it.
//
// The instance is a child of this process and dies with it, so panels do not
// outlive their supervisor. It lives as long as it has a window, so it goes
// away with the last panel rather than with a dedicated one.
func Spawn(cfg HostConfig, name string, first Config) (*Host, *Panel, error) {
	if cfg.Socket == "" {
		return nil, nil, errors.New("katnip: a host needs a control socket path")
	}

	// A socket left behind by a host that died would be dialled instead of
	// the new one, and kitty refuses to bind over it.
	if err := os.Remove(cfg.Socket); err != nil && !os.IsNotExist(err) {
		return nil, nil, fmt.Errorf("clearing a stale host socket: %w", err)
	}

	// The instance's settings are the instance's, not this panel's; every
	// other panel in it inherits them and cannot override them.
	first.ListenOn = "unix:" + cfg.Socket
	first.ConfigFile = cfg.ConfigFile
	first.KittyOverrides = cfg.KittyOverrides
	first.InstanceGroup = cfg.InstanceGroup
	first.KittyCmd = cfg.KittyCmd

	p := NewPanel(name, first)
	if p.shmErr != nil {
		return nil, nil, p.shmErr
	}
	if err := p.Start(); err != nil {
		return nil, nil, fmt.Errorf("starting the panel host: %w", err)
	}

	h := newHost(cfg.Socket)
	h.owned = true
	h.proc = p.Cmd
	go h.reapInstance()

	if err := h.awaitSocket(hostStartupTimeout(cfg.KittyOverrides)); err != nil {
		p.Kill()
		p.Close()
		return nil, nil, err
	}
	if err := h.adopt(p); err != nil {
		p.Kill()
		p.Close()
		return nil, nil, err
	}
	go h.watch()
	return h, p, nil
}

// Attach returns a host for a kitty instance that is already running and
// listening on socket, for example the terminal the user already has open.
//
// Panels created in it are not children of this process and will outlive it,
// so whatever runs inside them has to notice on its own when to exit.
func Attach(socket string) (*Host, error) {
	h := newHost(socket)
	if _, err := h.k.Command("ls", nil); err != nil {
		return nil, fmt.Errorf("katnip: cannot reach the kitty instance at %s: %w", socket, err)
	}
	go h.watch()
	return h, nil
}

func newHost(socket string) *Host {
	return &Host{
		k:      NewKitty(socket),
		socket: socket,
		panels: make(map[string]*Panel),
		done:   make(chan struct{}),
		exited: make(chan struct{}),
	}
}

// adopt turns the instance's own first window into an ordinary hosted panel.
// It is tagged like a launched one, so nothing after this has to know which
// window came first.
//
// The panel has to lose its Cmd: that process is kitty itself, and signalling
// it to stop one panel would take every other panel with it. Closing its
// window is the only correct way to stop it, which is what the hosted path
// does.
func (h *Host) adopt(p *Panel) error {
	id, err := h.firstWindow()
	if err != nil {
		return err
	}

	// Tag first, and only then hand the panel over to the hosted path: an
	// untagged window cannot be addressed, so a failure here has to leave
	// the panel killable by its process.
	tag := newPanelID(p.name)
	if _, err := h.k.Command("set-user-vars", map[string]any{
		"match": "id:" + strconv.FormatUint(id, 10),
		"var":   []string{panelVar + "=" + tag},
	}); err != nil {
		return fmt.Errorf("katnip: tagging the host's first panel: %w", err)
	}

	p.host = h
	p.Cmd = nil
	p.windowID = id
	p.id = tag
	p.done = make(chan struct{})

	h.mu.Lock()
	h.panels[p.id] = p
	h.mu.Unlock()
	return nil
}

// firstWindow is the id of the only window a fresh instance has. More than
// one means we joined an instance that was already running, which is not a
// host we may take over.
func (h *Host) firstWindow() (uint64, error) {
	resp, err := h.k.Command("ls", nil)
	if err != nil {
		return 0, err
	}
	raw, ok := resp["data"].(string)
	if !ok {
		return 0, errors.New("katnip: unexpected ls response")
	}
	var oswins []struct {
		Tabs []struct {
			Windows []struct {
				ID uint64 `json:"id"`
			} `json:"windows"`
		} `json:"tabs"`
	}
	if err := json.Unmarshal([]byte(raw), &oswins); err != nil {
		return 0, fmt.Errorf("katnip: decoding ls: %w", err)
	}

	var ids []uint64
	for _, osw := range oswins {
		for _, tab := range osw.Tabs {
			for _, w := range tab.Windows {
				ids = append(ids, w.ID)
			}
		}
	}
	if len(ids) != 1 {
		return 0, fmt.Errorf("katnip: the host instance came up with %d windows, want 1", len(ids))
	}
	return ids[0], nil
}

// reapInstance waits on the kitty process and releases everything in it.
func (h *Host) reapInstance() {
	h.proc.Wait()
	close(h.exited)
	h.reap(nil, errors.New("katnip: the kitty instance exited"))
}

// Done is closed once the kitty instance is gone, whether it was killed, it
// crashed, or its last panel closed. Never closed for an attached host, whose
// instance is not ours to watch.
func (h *Host) Done() <-chan struct{} { return h.exited }

func hostStartupTimeout(overrides []string) time.Duration {
	for _, override := range overrides {
		value, ok := strings.CutPrefix(strings.TrimSpace(override), "custom_shaders")
		if !ok || value == "" {
			continue
		}
		switch value[0] {
		case '=', ' ', '\t':
			value, _ = strings.CutPrefix(strings.TrimSpace(value), "=")
			if strings.TrimSpace(value) != "" {
				return hostShaderSocketWait
			}
		}
	}
	return hostSocketWait
}

// awaitSocket waits for the instance to start listening. kitty binds the
// socket well after fork, so the first command has to be held back.
func (h *Host) awaitSocket(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		if _, err := h.k.Command("ls", nil); err == nil {
			return nil
		} else {
			lastErr = err
		}
		select {
		case <-h.exited:
			return fmt.Errorf("katnip: the panel host exited before it was reachable: %w", lastErr)
		case <-time.After(50 * time.Millisecond):
		}
	}
	return fmt.Errorf("katnip: the panel host did not start listening on %s: %w", h.socket, lastErr)
}

// Socket is the instance's control socket.
func (h *Host) Socket() string { return h.socket }

// LoadConfig reloads kitty config with extra overrides (like custom_shaders=...)
// while keeping previous overrides intact.
func (h *Host) LoadConfig(overrides ...string) error {
	_, err := h.k.CommandTimeout("load-config", map[string]any{
		"override":         overrides,
		"ignore_overrides": false,
	}, hostShaderSocketWait)
	return err
}

// NewPanel builds a panel that will live in this host as one more OS window.
// Nothing is created until [Panel.Start].
//
// Config options that configure a kitty process rather than a surface
// (ConfigFile, KittyOverrides, StartAsHidden, single instance, and the
// debugging flags) have no meaning here and are ignored; put them on
// [HostConfig], or hide the panel after starting it.
func (h *Host) NewPanel(name string, config Config) *Panel {
	p := &Panel{
		host:   h,
		id:     newPanelID(name),
		name:   name,
		config: config,
		done:   make(chan struct{}),
	}
	var env []string
	env = append(env, GetEnvPair("INSTANCE", name))
	env = append(env, config.Env...)
	p.openStream(func(kv string) { env = append(env, kv) })
	p.hostEnv = env
	return p
}

var panelSeq struct {
	sync.Mutex
	n uint64
}

func newPanelID(name string) string {
	panelSeq.Lock()
	defer panelSeq.Unlock()
	panelSeq.n++
	return fmt.Sprintf("%s-%d-%d", name, os.Getpid(), panelSeq.n)
}

// start creates the panel's window in the host.
func (h *Host) start(p *Panel) error {
	payload := map[string]any{
		"args":                 p.config.command(),
		"type":                 "os-panel",
		"os_panel":             p.config.panelSettings(),
		"env":                  p.hostEnv,
		"var":                  []string{panelVar + "=" + p.id},
		"os_window_class":      p.config.class(p.name),
		"allow_remote_control": true,
		// A panel appearing must not take the keyboard away from whatever
		// the user was doing; a menu asks for focus later, by changing its
		// focus policy.
		"keep_focus": true,
	}
	if p.config.OSWindowTag != "" {
		payload["os_window_name"] = p.config.OSWindowTag
	}

	resp, err := h.k.Command("launch", payload)
	if err != nil {
		return fmt.Errorf("creating the panel window: %w", err)
	}
	if id, ok := resp["data"].(string); ok {
		p.windowID, _ = strconv.ParseUint(strings.TrimSpace(id), 10, 64)
	}

	h.mu.Lock()
	h.panels[p.id] = p
	h.mu.Unlock()
	return nil
}

func (h *Host) match(p *Panel) string {
	return "var:" + panelVar + "=" + p.id
}

func (h *Host) signal(p *Panel, sig string) error {
	_, err := h.k.Command("signal-child", map[string]any{
		"match":   h.match(p),
		"signals": []string{sig},
	})
	// The process takes a moment to act on the signal, and a caller that
	// asked it to stop is usually waiting on a short deadline. Watch for
	// the window going away now rather than at the next tick.
	h.hurry()
	return err
}

func (h *Host) closeWindow(p *Panel) error {
	_, err := h.k.Command("close-window", map[string]any{
		"match":           h.match(p),
		"ignore_no_match": true,
	})
	if err == nil {
		// kitty closes the window before it answers, so there is nothing
		// to wait for: whoever is in Wait can go now.
		h.finish(p, nil)
	}
	return err
}

// hurry looks for panels that have gone, more often than the poll tick, for
// as long as something that was just asked to exit could plausibly take.
func (h *Host) hurry() {
	go func() {
		for range int(hostPollInterval / hurryInterval) {
			select {
			case <-h.done:
				return
			case <-time.After(hurryInterval):
			}
			live, err := h.livePanels()
			if err != nil {
				return
			}
			h.reap(live, nil)
		}
	}()
}

// watch notices panels whose window has gone and releases whoever is waiting
// on them. kitty has no way to push that, so it is one listing per tick for
// every panel rather than one watcher each.
func (h *Host) watch() {
	tick := time.NewTicker(hostPollInterval)
	defer tick.Stop()
	for {
		select {
		case <-h.done:
			return
		case <-tick.C:
		}

		live, err := h.livePanels()
		if err != nil {
			// A host that has gone away takes every panel with it, which
			// the next successful listing would report anyway. Losing one
			// poll is not evidence of anything.
			continue
		}
		h.reap(live, nil)
	}
}

// livePanels is the set of panel ids the instance still has windows for.
func (h *Host) livePanels() (map[string]bool, error) {
	resp, err := h.k.Command("ls", nil)
	if err != nil {
		return nil, err
	}
	raw, ok := resp["data"].(string)
	if !ok {
		return nil, errors.New("katnip: unexpected ls response")
	}
	var windows []struct {
		Tabs []struct {
			Windows []struct {
				UserVars map[string]string `json:"user_vars"`
			} `json:"windows"`
		} `json:"tabs"`
	}
	if err := json.Unmarshal([]byte(raw), &windows); err != nil {
		return nil, fmt.Errorf("katnip: decoding ls: %w", err)
	}

	live := make(map[string]bool)
	for _, osw := range windows {
		for _, tab := range osw.Tabs {
			for _, w := range tab.Windows {
				if id := w.UserVars[panelVar]; id != "" {
					live[id] = true
				}
			}
		}
	}
	return live, nil
}

// finish releases one panel's waiters, if it has not been released already.
func (h *Host) finish(p *Panel, cause error) {
	h.mu.Lock()
	_, tracked := h.panels[p.id]
	delete(h.panels, p.id)
	h.mu.Unlock()
	if !tracked {
		return
	}
	p.waitErr = cause
	close(p.done)
}

// reap finishes every started panel that is no longer live. A nil live map
// means everything is gone.
func (h *Host) reap(live map[string]bool, cause error) {
	h.mu.Lock()
	var gone []*Panel
	for id, p := range h.panels {
		if live != nil && live[id] {
			continue
		}
		gone = append(gone, p)
		delete(h.panels, id)
	}
	h.mu.Unlock()

	for _, p := range gone {
		p.waitErr = cause
		close(p.done)
	}
}

// Close tears down the host by closing every panel it created. An owned
// instance exits with its last window; one that lingers is killed. An
// attached instance is left running.
func (h *Host) Close() error {
	var err error
	h.closeOnce.Do(func() {
		close(h.done)

		h.mu.Lock()
		panels := make([]*Panel, 0, len(h.panels))
		for _, p := range h.panels {
			panels = append(panels, p)
		}
		h.mu.Unlock()
		for _, p := range panels {
			if cerr := h.closeWindow(p); cerr != nil {
				err = cerr
			}
		}

		h.reap(nil, errors.New("katnip: the panel host is gone"))

		if h.owned {
			select {
			case <-h.exited:
			case <-time.After(hostExitWait):
				if h.proc.Process != nil {
					h.proc.Process.Kill()
				}
			}
		}
		h.k.Close()
	})
	return err
}
