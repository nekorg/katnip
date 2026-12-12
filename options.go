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

//go:generate stringer -type=Layer,FocusPolicy,Edge,Lifetime -linecomment -output panel_string.go
//go:generate sh -c "kitty +launch internal/rcgen/gen.py | gofmt > zz_rc_generated.go"

package katnip

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"time"
)

type Layer int

const (
	LayerBackground Layer = iota + 1 // background
	LayerBottom                      // bottom
	LayerTop                         // top
	LayerOverlay                     // overlay
)

type FocusPolicy int

const (
	FocusExclusive  FocusPolicy = iota + 1 // exclusive
	FocusNotAllowed                        // not-allowed
	FocusOnDemand                          // on-demand
)

type Edge int

const (
	EdgeBackground  Edge = iota + 1 // background
	EdgeBottom                      // bottom
	EdgeCenter                      // center
	EdgeCenterSized                 // center-sized
	EdgeLeft                        // left
	EdgeNone                        // none
	EdgeRight                       // right
	EdgeTop                         // top
)

// Lifetime is what happens to the kitty instance when the process that
// started it exits without calling [Host.Shutdown].
type Lifetime int

const (
	// Owned instances die with this process, panels and all.
	Owned Lifetime = iota // owned
	// Detached instances keep running, panels frozen on their last frame,
	// until something calls [Attach].
	Detached // detached
)

// Option configures [Start], [Host.Open] or [Panel.Configure]. Each option
// says where it may be used; anywhere else is an error from that call.
type Option interface {
	option() option
}

type scope uint8

const (
	inStart scope = 1 << iota
	inOpen
	inConfigure
)

func (s scope) String() string {
	switch s {
	case inStart:
		return "Start"
	case inOpen:
		return "Open"
	default:
		return "Configure"
	}
}

type option struct {
	name  string
	where scope
	set   func(*config)
}

func (o option) option() option { return o }

// config is everything the options can say, for the instance and for one
// panel. Panel geometry is kept in kitty's own key=value form, so creating a
// panel and changing one later send exactly the same settings.
type config struct {
	socket        string
	kitty         string
	configFile    string
	overrides     []string
	instanceGroup string
	lifetime      Lifetime
	timeout       time.Duration

	holder *Holder

	layer     map[string]string
	class     string
	name      string
	hidden    bool
	tag       string
	tagWasSet bool
}

func newConfig() config {
	return config{kitty: "kitty", timeout: 5 * time.Second, layer: map[string]string{}}
}

// apply runs opts against c, refusing any that do not belong in where.
func (c *config) apply(where scope, opts []Option) error {
	for _, o := range opts {
		if o == nil {
			continue
		}
		op := o.option()
		if op.where&where == 0 {
			return fmt.Errorf("katnip: %s cannot be used in %s", op.name, where)
		}
		op.set(c)
	}
	return nil
}

// panelSettings is the layer shell configuration as kitty spells it, in a
// fixed order so the same options always give the same command.
func (c *config) panelSettings() []string {
	s := make([]string, 0, len(c.layer))
	for _, k := range slices.Sorted(maps.Keys(c.layer)) {
		s = append(s, k+"="+c.layer[k])
	}
	return s
}

func layerOpt(name string, kv ...string) option {
	return option{name: name, where: inOpen | inConfigure, set: func(c *config) {
		for i := 0; i+1 < len(kv); i += 2 {
			c.layer[kv[i]] = kv[i+1]
		}
	}}
}

func hostOpt(name string, set func(*config)) option {
	return option{name: name, where: inStart, set: set}
}

func panelOpt(name string, set func(*config)) option {
	return option{name: name, where: inOpen, set: set}
}

// WithSocket is the instance's control socket. Default
// $XDG_RUNTIME_DIR/katnip-<pid>.sock.
func WithSocket(path string) Option {
	return hostOpt("WithSocket", func(c *config) { c.socket = path })
}

// WithKitty is the kitty binary. Default "kitty".
func WithKitty(path string) Option {
	return hostOpt("WithKitty", func(c *config) { c.kitty = path })
}

// WithConfigFile is kitty's --config for the whole instance. "NONE" ignores
// the user's kitty.conf.
func WithConfigFile(path string) Option {
	return hostOpt("WithConfigFile", func(c *config) { c.configFile = path })
}

// WithOverrides are -o settings for the whole instance. Panels share them and
// cannot carry their own.
func WithOverrides(kv ...string) Option {
	return hostOpt("WithOverrides", func(c *config) { c.overrides = append(c.overrides, kv...) })
}

// WithInstanceGroup keeps unrelated kitty invocations from joining the
// instance.
func WithInstanceGroup(name string) Option {
	return hostOpt("WithInstanceGroup", func(c *config) { c.instanceGroup = name })
}

// WithLifetime decides whether the instance dies with this process. Default
// [Owned].
func WithLifetime(l Lifetime) Option {
	return hostOpt("WithLifetime", func(c *config) { c.lifetime = l })
}

// WithTimeout bounds every round trip to kitty, and how long a new panel's
// holder gets to announce its terminal. Default 5s.
func WithTimeout(d time.Duration) Option {
	return hostOpt("WithTimeout", func(c *config) { c.timeout = d })
}

// WithHolder is the program that keeps a panel's terminal open. In [Start] it
// is the default for every panel, in [Host.Open] it is that panel's.
func WithHolder(h Holder) Option {
	return option{name: "WithHolder", where: inStart | inOpen, set: func(c *config) { c.holder = &h }}
}

func WithEdge(e Edge) Option { return layerOpt("WithEdge", "edge", e.String()) }

// WithLines is the panel's height in cells.
func WithLines(n int) Option { return layerOpt("WithLines", "lines", strconv.Itoa(n)) }

// WithColumns is the panel's width in cells.
func WithColumns(n int) Option { return layerOpt("WithColumns", "columns", strconv.Itoa(n)) }

// WithPixelSize is the panel's size in pixels. Zero on an axis leaves it to
// kitty, which for an edge panel means filling the edge.
func WithPixelSize(w, h int) Option {
	o := layerOpt("WithPixelSize")
	o.set = func(c *config) {
		if w > 0 {
			c.layer["columns"] = strconv.Itoa(w) + "px"
		}
		if h > 0 {
			c.layer["lines"] = strconv.Itoa(h) + "px"
		}
	}
	return o
}

// WithPosition is the panel's top left corner, in pixels from the output's.
// Only meaningful on [EdgeNone] and [EdgeCenter].
func WithPosition(x, y int) Option {
	return layerOpt("WithPosition", "margin-left", strconv.Itoa(x), "margin-top", strconv.Itoa(y))
}

// WithMargins sets all four margins, in pixels.
func WithMargins(top, right, bottom, left int) Option {
	return layerOpt("WithMargins",
		"margin-top", strconv.Itoa(top), "margin-right", strconv.Itoa(right),
		"margin-bottom", strconv.Itoa(bottom), "margin-left", strconv.Itoa(left))
}

func WithLayer(l Layer) Option { return layerOpt("WithLayer", "layer", l.String()) }

func WithFocus(f FocusPolicy) Option { return layerOpt("WithFocus", "focus-policy", f.String()) }

// WithOutput pins the panel to a monitor, by its compositor name.
func WithOutput(name string) Option { return layerOpt("WithOutput", "output-name", name) }

// WithExclusiveZone is how much of the edge the panel reserves, in pixels.
// Wayland only.
func WithExclusiveZone(px int) Option {
	return layerOpt("WithExclusiveZone", "exclusive-zone", strconv.Itoa(px), "override-exclusive-zone", "yes")
}

// WithAutoExclusiveZone hands the exclusive zone back to kitty, undoing
// [WithExclusiveZone].
func WithAutoExclusiveZone() Option {
	o := layerOpt("WithAutoExclusiveZone")
	o.set = func(c *config) {
		delete(c.layer, "exclusive-zone")
		c.layer["override-exclusive-zone"] = "no"
	}
	return o
}

// WithHideOnFocusLoss hides the panel when it loses keyboard focus.
func WithHideOnFocusLoss() Option {
	return layerOpt("WithHideOnFocusLoss", "hide-on-focus-loss", "yes")
}

// WithClass is the panel surface's Wayland namespace (X11 WM_CLASS), and its
// X11 WM_NAME. An empty name falls back to class.
func WithClass(class, name string) Option {
	return panelOpt("WithClass", func(c *config) { c.class, c.name = class, name })
}

// WithHidden creates the panel unmapped; show it with [Panel.Show].
func WithHidden() Option {
	return panelOpt("WithHidden", func(c *config) { c.hidden = true })
}

// WithTag names the panel. It is stored in kitty, so [Host.Panels] can tell
// panels apart after this process is gone.
func WithTag(tag string) Option {
	return panelOpt("WithTag", func(c *config) { c.tag, c.tagWasSet = tag, true })
}
