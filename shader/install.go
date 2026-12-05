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

// StripModule is the file name of the decoder Install puts next to the effect
// shaders, so they can "import strip;".
const StripModule = "strip.slang"

const pipelineFile = "katnip.pipeline"

// Group is one startgroup block of a pipeline.
type Group struct {
	// On is the user event that turns the group on for a panel, sent with
	// Kitty.ShaderEvent. It stays on until the panel closes. Empty means on
	// for every panel in the instance.
	On string
	// Step is the animation_step, 0 redraws only when content changes.
	Step time.Duration
	// Shaders are file names in Pipeline.Files, run in order.
	Shaders []string
	// Extra are pipeline directives written into the group as they are.
	Extra []string
}

// Pipeline is what kitty's custom_shaders points at.
type Pipeline struct {
	Groups []Group
	// Files holds the effect shaders named by the groups.
	Files fs.FS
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
	sum := sha256.Sum256(stripSource)
	stamp := []byte("\n// katnip strip " + hex.EncodeToString(sum[:8]) + "\n")

	var pl strings.Builder
	written := map[string]bool{}
	for i, g := range p.Groups {
		if len(g.Shaders) == 0 {
			return "", fmt.Errorf("shader: group %d has no shaders", i)
		}
		if strings.ContainsAny(g.On, " \t\n|") {
			return "", fmt.Errorf("shader: event %q has to be one word", g.On)
		}
		pl.WriteString("startgroup\n")
		fmt.Fprintf(&pl, "animation_step %d\n", g.Step.Milliseconds())
		if g.On != "" {
			// start plus never is the only combination that is safe to send
			// again: a toggle would turn it off, a start alone times out
			fmt.Fprintf(&pl, "animation_start user:%s\nanimation_stop never\n", g.On)
		}
		for _, x := range g.Extra {
			pl.WriteString(x + "\n")
		}
		for _, name := range g.Shaders {
			if name == StripModule || filepath.Base(name) != name || !strings.HasSuffix(name, ".slang") {
				return "", fmt.Errorf("shader: %q is not a usable shader file name", name)
			}
			if written[name] {
				continue
			}
			src, err := fs.ReadFile(p.Files, name)
			if err != nil {
				return "", err
			}
			if err := writeIfChanged(filepath.Join(dir, name), append(src, stamp...)); err != nil {
				return "", err
			}
			written[name] = true
		}
		pl.WriteString("shaders " + strings.Join(g.Shaders, " ") + "\nendgroup\n")
	}
	if err := writeIfChanged(filepath.Join(dir, StripModule), stripSource); err != nil {
		return "", err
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
