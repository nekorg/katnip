// Copyright (c) 2025 Nekorg All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.
//
// SPDX-License-Identifier: bsd

package shader

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Checker compiles shaders the way kitty does. kitty disables a whole
// pipeline when one shader in it fails, so a program that loads shaders it
// did not write checks each one first and leaves the broken ones out.
type Checker struct {
	dir    string
	slangc []string
	// every target kitty may link pipelines for
	targets []Target
	// what the checks depend on besides the file checked, see Key
	key []byte
}

// Target is a shader target kitty links pipelines for, glsl-140 or spirv-16
// for instance, and the slangc flags it links with.
type Target struct {
	ID   string
	Args []string
}

const checkTimeout = 30 * time.Second

// Slangc is the compiler command kitty runs: $SLANGC split like a shell
// would, else slangc.
func Slangc() []string {
	if cmd := splitShell(os.Getenv("SLANGC")); len(cmd) > 0 {
		return cmd
	}
	return []string{"slangc"}
}

// kittyShaders prints the targets as JSON, a newline, then the types. kitty
// picks its gpu driver when it starts and falls back to the next one when a
// driver fails, so every target the build has can end up linking the
// pipeline. kittys from 1.0 on list them with their flags; older ones link
// glsl only, at glsl_version.
const kittyShaders = `import sys, os, json
from kitty.shaders.slang import custom_shader
try:
    from kitty.shaders.slang import ShaderTarget
    from kitty.constants import shaders_dir
    targets = []
    for t in sorted(os.listdir(shaders_dir)):
        if os.path.isfile(os.path.join(shaders_dir, t, 'graphics.json')):
            targets.append([t, ShaderTarget.parse(t).slangc_args])
except ImportError:
    from kitty.shaders.slang import glsl_version
    targets = [['glsl-%d' % glsl_version, ['-target', 'glsl', '-profile', 'glsl_%d' % glsl_version]]]
sys.stdout.buffer.write(json.dumps(targets).encode() + b'\n' + custom_shader()[2])
`

// KittyTypes is the source of the kitty_custom_shader_types module of the
// kitty run as kittyCmd ("" for "kitty"), which kitty compiles in front of
// every pipeline, and the targets it may link pipelines for.
func KittyTypes(kittyCmd string) (types []byte, targets []Target, err error) {
	if kittyCmd == "" {
		kittyCmd = "kitty"
	}
	ctx, cancel := context.WithTimeout(context.Background(), checkTimeout)
	defer cancel()
	var out, errb bytes.Buffer
	cmd := exec.CommandContext(ctx, kittyCmd, "+runpy", kittyShaders)
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return nil, nil, fmt.Errorf("shader: reading kitty's shader types: %v: %s", err, strings.TrimSpace(errb.String()))
	}
	head, rest, _ := strings.Cut(out.String(), "\n")
	var list [][]json.RawMessage
	if json.Unmarshal([]byte(head), &list) != nil {
		return nil, nil, errors.New("shader: kitty listed no shader targets")
	}
	for _, t := range list {
		var tg Target
		if len(t) != 2 || json.Unmarshal(t[0], &tg.ID) != nil || json.Unmarshal(t[1], &tg.Args) != nil {
			return nil, nil, fmt.Errorf("shader: kitty listed a shader target as %s", head)
		}
		targets = append(targets, tg)
	}
	switch {
	case len(targets) == 0:
		return nil, nil, errors.New("shader: kitty has no shader targets")
	case rest == "":
		return nil, nil, errors.New("shader: kitty has no shader types")
	}
	return []byte(rest), targets, nil
}

// NewChecker sets up dir with kitty's types module and katnip's libraries.
// libs are more library files the checked shaders import.
func NewChecker(dir, kittyCmd string, libs map[string][]byte) (*Checker, error) {
	types, targets, err := KittyTypes(kittyCmd)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	c := &Checker{dir: dir, slangc: Slangc(), targets: targets}
	ver, err := c.exec(nil, "-version")
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNoSlangc, err)
	}
	all := map[string][]byte{StripModule: stripSource, StoreModule: storeSource}
	for name, src := range libs {
		if reserved(name) || all[name] != nil {
			return nil, fmt.Errorf("shader: %q is not a usable library file name", name)
		}
		all[name] = src
	}
	for name, src := range all {
		if err := writeIfChanged(filepath.Join(dir, name), src); err != nil {
			return nil, err
		}
	}
	if _, err := c.run(types, "-module-name", "kitty_custom_shader_types", "-o",
		filepath.Join(dir, "kitty-custom-shader-types.slang-module"), "--", "-"); err != nil {
		return nil, fmt.Errorf("shader: kitty's shader types do not compile: %v", err)
	}
	c.key = keyOf(ver+"\x00"+c.targetsKey(), types, all)
	return c, nil
}

func (c *Checker) targetsKey() string {
	b, _ := json.Marshal(c.targets)
	return string(b)
}

// Targets are the targets Link checks against.
func (c *Checker) Targets() []Target { return slices.Clone(c.targets) }

// Key changes whenever something a check depends on changes, other than the
// checked source itself: slangc, kitty's types and targets, the libraries.
// Results cached under it stay true.
func (c *Checker) Key() []byte { return c.key }

// Module compiles name as kitty compiles a shader of a pipeline. The error
// is slangc's message.
func (c *Checker) Module(name string, src []byte) error {
	if reserved(name) {
		return fmt.Errorf("shader: %q is not a usable shader file name", name)
	}
	path := filepath.Join(c.dir, name)
	if err := writeIfChanged(path, src); err != nil {
		return err
	}
	out := filepath.Join(c.dir, strings.TrimSuffix(name, ".slang")+".slang-module")
	defer os.Remove(out)
	_, err := c.run(nil, "-o", out, path)
	return err
}

// Link compiles name with entry as a fragment shader for every target, the
// last step kitty takes. Module alone passes code a target has no room for,
// bit casts on glsl_150 for instance, and kitty then fails the whole
// pipeline at link time. The error names the target that failed when there
// is more than one.
func (c *Checker) Link(name string, src []byte, entry string) error {
	_, err := c.link(name, src, entry, false)
	return err
}

// Reflect is Link that returns slangc's reflection JSON, of the first
// target. User attributes on the parameters show up in it, which makes it a
// parser for declarations written as plain slang.
func (c *Checker) Reflect(name string, src []byte, entry string) ([]byte, error) {
	return c.link(name, src, entry, true)
}

func (c *Checker) link(name string, src []byte, entry string, reflect bool) ([]byte, error) {
	if reserved(name) {
		return nil, fmt.Errorf("shader: %q is not a usable shader file name", name)
	}
	path := filepath.Join(c.dir, name)
	if err := writeIfChanged(path, src); err != nil {
		return nil, err
	}
	base := filepath.Join(c.dir, strings.TrimSuffix(name, ".slang"))
	var refl []byte
	for i, t := range c.targets {
		out := base + "." + t.ID
		args := append([]string{"-line-directive-mode", "none"}, t.Args...)
		args = append(args, "-entry", entry, "-stage", "fragment", "-o", out)
		want := reflect && i == 0
		if want {
			args = append(args, "-reflection-json", base+".json")
		}
		_, err := c.run(nil, append(args, path)...)
		os.Remove(out)
		if err != nil {
			if len(c.targets) > 1 {
				err = fmt.Errorf("%s: %w", t.ID, err)
			}
			return nil, err
		}
		if want {
			refl, err = os.ReadFile(base + ".json")
			os.Remove(base + ".json")
			if err != nil {
				return nil, err
			}
		}
	}
	return refl, nil
}

// run is slangc with kitty's flags
func (c *Checker) run(stdin []byte, args ...string) (string, error) {
	return c.exec(stdin, append([]string{"-warnings-as-errors", "all", "-lang", "slang", "-I", c.dir}, args...)...)
}

func (c *Checker) exec(stdin []byte, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), checkTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.slangc[0], append(append([]string{}, c.slangc[1:]...), args...)...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return "", errors.New(msg)
		}
		return "", err
	}
	return string(out), nil
}

func keyOf(ver string, types []byte, libs map[string][]byte) []byte {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%d\x00", ver, len(types))
	h.Write(types)
	names := slices.Sorted(maps.Keys(libs))
	for _, name := range names {
		fmt.Fprintf(h, "%s\x00%d\x00", name, len(libs[name]))
		h.Write(libs[name])
	}
	return h.Sum(nil)
}
