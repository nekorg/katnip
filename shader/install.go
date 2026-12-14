// Copyright (c) 2025 Nekorg All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.
//
// SPDX-License-Identifier: bsd

// Package shader puts kitty custom shaders (kitty 0.49+, needs slangc at
// runtime) into a katnip instance and carries data to them through a strip of
// pixels the program draws.
package shader

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

//go:embed strip.slang
var stripSource []byte

//go:embed store.slang
var storeSource []byte

//go:embed store_copy.slang
var storeCopySource []byte

// StripModule is the file name of the decoder Install puts next to the effect
// shaders, so they can "import strip;".
const StripModule = "strip.slang"

// StoreModule is the persist store library, "import store;", see Store.
const StoreModule = "store.slang"

// StoreCopy is the shader for the group that copies the store's update pass
// from texture a into persist. Name it in a group's Shaders, Install supplies
// it.
const StoreCopy = "katnip_store_copy.slang"

const pipelineFile = "katnip.pipeline"

// Group is one startgroup block of a pipeline.
type Group struct {
	// On is the user event that turns the group on for a panel, sent with
	// Kitty.ShaderEvent. It stays on until Off or the panel closes. Empty
	// means on for every panel in the instance.
	On string
	// Off is the user event that turns the group off again. Empty means
	// never. It needs On.
	Off string
	// Step is the animation_step, 0 redraws only when content changes. An
	// attached group takes the step of the group it follows.
	Step time.Duration
	// Shaders are file names in Pipeline.Files, run in order.
	Shaders []string
	// Attach runs the group whenever the one before it runs, for the later
	// passes of a multi pass effect. It takes no On.
	Attach bool
	// Output is the named texture the group writes, "" for the screen. The
	// last group has to write the screen.
	Output string
	// Viewport is the region the group draws, x, y, w, h as fractions of the
	// screen from its bottom left. Zero is the whole screen, which the last
	// group has to draw.
	Viewport [4]float64
	// Extra are pipeline directives written into the group as they are.
	Extra []string
}

// Pipeline is what kitty's custom_shaders points at.
type Pipeline struct {
	// Textures are the named textures the groups use: a, b, persist.
	Textures []string
	Groups   []Group
	// Files holds the effect shaders named by the groups.
	Files fs.FS
	// Modules are library files in Files that shaders import but no group
	// runs. Changing one makes kitty recompile every shader.
	Modules []string
	// Precompiled holds optional prebuilt .slang-module files written alongside
	// the .slang sources so kitty loads binary ir instead of reparsing source.
	Precompiled map[string][]byte
}

// Install writes p into dir and returns the kitty option that loads it, for
// HostConfig.KittyOverrides.
//
// dir has to be the same on every run: kitty's compile cache is keyed on the
// pipeline's path, a new one means seconds of compiling with no effects.
// kitty also leaves imported modules out of that key, so every effect shader
// is stamped with the decoder's hash and a decoder change still recompiles.
func Install(dir string, p Pipeline) (string, error) {
	if len(p.Groups) == 0 {
		return "", errors.New("shader: a pipeline needs at least one group")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	h := sha256.New()
	h.Write(stripSource)
	h.Write(storeSource)
	modules := map[string][]byte{StripModule: stripSource, StoreModule: storeSource}
	for _, name := range p.Modules {
		if reserved(name) || name == StoreCopy || modules[name] != nil {
			return "", fmt.Errorf("shader: %q is not a usable module file name", name)
		}
		src, err := fs.ReadFile(p.Files, name)
		if err != nil {
			return "", err
		}
		modules[name] = src
		// the name too, so a rename is a change
		fmt.Fprintf(h, "%s\x00%d\x00", name, len(src))
		h.Write(src)
	}
	stamp := []byte("\n// katnip modules " + hex.EncodeToString(h.Sum(nil)[:8]) + "\n")

	var pl strings.Builder
	declared := map[string]bool{}
	if len(p.Textures) > 0 {
		for _, tex := range p.Textures {
			if !namedTexture(tex) {
				return "", fmt.Errorf("shader: %q is not a named texture (a, b, persist)", tex)
			}
			declared[tex] = true
		}
		pl.WriteString("textures " + strings.Join(p.Textures, " ") + "\n")
	}
	written := map[string]bool{}
	var step time.Duration
	for i, g := range p.Groups {
		last := i == len(p.Groups)-1
		switch {
		case len(g.Shaders) == 0:
			return "", fmt.Errorf("shader: group %d has no shaders", i)
		case strings.ContainsAny(g.On, " \t\n|"):
			return "", fmt.Errorf("shader: event %q has to be one word", g.On)
		case g.Attach && i == 0:
			return "", errors.New("shader: the first group has nothing to attach to")
		case g.Attach && g.On != "":
			return "", fmt.Errorf("shader: group %d is attached, it cannot have its own event", i)
		case strings.ContainsAny(g.Off, " \t\n|"):
			return "", fmt.Errorf("shader: event %q has to be one word", g.Off)
		case g.Off != "" && g.On == "":
			return "", fmt.Errorf("shader: group %d has Off without On", i)
		case g.Off != "" && g.Off == g.On:
			return "", fmt.Errorf("shader: group %d turns on and off with the same event", i)
		case !validViewport(g.Viewport):
			return "", fmt.Errorf("shader: group %d viewport %v is not inside the screen", i, g.Viewport)
		case g.Viewport != [4]float64{} && last:
			return "", errors.New("shader: the last group has to draw the whole screen")
		case g.Output != "" && !declared[g.Output]:
			return "", fmt.Errorf("shader: group %d writes %q, which is not in Textures", i, g.Output)
		case g.Output != "" && last:
			return "", errors.New("shader: the last group has to write the screen")
		}
		pl.WriteString("startgroup\n")
		if g.Attach {
			// an attached group copies the animation of the one before it,
			// all but the step, which kitty would default to 50ms and so
			// redraw 20 times a second for good
			pl.WriteString("attach\n")
		} else {
			step = g.Step
		}
		fmt.Fprintf(&pl, "animation_step %d\n", step.Milliseconds())
		if g.On != "" {
			// start plus never or an event are the only combinations safe to
			// send again: a toggle would flip it, a start alone times out
			stop := "never"
			if g.Off != "" {
				stop = "user:" + g.Off
			}
			fmt.Fprintf(&pl, "animation_start user:%s\nanimation_stop %s\n", g.On, stop)
		}
		if g.Viewport != [4]float64{} {
			v := g.Viewport
			fmt.Fprintf(&pl, "viewport_pos %g %g\nviewport_size %g %g\n", v[0], v[1], v[2], v[3])
		}
		if g.Output != "" {
			pl.WriteString("output_texture " + g.Output + "\n")
		}
		for _, x := range g.Extra {
			pl.WriteString(x + "\n")
		}
		for _, name := range g.Shaders {
			if reserved(name) || modules[name] != nil {
				return "", fmt.Errorf("shader: %q is not a usable shader file name", name)
			}
			if written[name] {
				continue
			}
			var src []byte
			var err error
			if name == StoreCopy {
				src = storeCopySource
			} else if src, err = fs.ReadFile(p.Files, name); err != nil {
				return "", err
			}
			if err := writeIfChanged(filepath.Join(dir, name), append(src, stamp...)); err != nil {
				return "", err
			}
			written[name] = true
		}
		pl.WriteString("shaders " + strings.Join(g.Shaders, " ") + "\nendgroup\n")
	}
	for name, src := range modules {
		if err := writeIfChanged(filepath.Join(dir, name), src); err != nil {
			return "", err
		}
	}
	for name, data := range p.Precompiled {
		if filepath.Base(name) != name || !strings.HasSuffix(name, ".slang-module") {
			return "", fmt.Errorf("shader: %q is not a usable precompiled module name", name)
		}
		if err := writeIfChanged(filepath.Join(dir, name), data); err != nil {
			return "", err
		}
	}
	path := filepath.Join(dir, pipelineFile)
	if err := writeIfChanged(path, []byte(pl.String())); err != nil {
		return "", err
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return "custom_shaders=" + abs, nil
}

// reserved names are katnip's own files, or no slang file name at all
func reserved(name string) bool {
	return name == StripModule || name == StoreModule || name == pipelineFile ||
		filepath.Base(name) != name || !strings.HasSuffix(name, ".slang")
}

// validViewport is zero, or a region of positive size inside the screen
func validViewport(v [4]float64) bool {
	if v == [4]float64{} {
		return true
	}
	return v[0] >= 0 && v[1] >= 0 && v[2] > 0 && v[3] > 0 && v[0]+v[2] <= 1 && v[1]+v[3] <= 1
}

func namedTexture(s string) bool { return s == "a" || s == "b" || s == "persist" }

// writeIfChanged swaps the file in whole, a running instance reloading its
// config must never see half of it.
func writeIfChanged(path string, data []byte) error {
	if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, data) {
		return nil
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".katnip-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
