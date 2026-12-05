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
	// what the checks depend on besides the file checked, see Key
	key []byte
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

// KittyTypes is the source of the kitty_custom_shader_types module of the
// kitty run as kittyCmd ("" for "kitty"). kitty compiles it in front of
// every pipeline.
func KittyTypes(kittyCmd string) ([]byte, error) {
	if kittyCmd == "" {
		kittyCmd = "kitty"
	}
	ctx, cancel := context.WithTimeout(context.Background(), checkTimeout)
	defer cancel()
	var out, errb bytes.Buffer
	cmd := exec.CommandContext(ctx, kittyCmd, "+runpy",
		"import sys; from kitty.shaders.slang import custom_shader; sys.stdout.buffer.write(custom_shader()[2])")
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("shader: reading kitty's shader types: %v: %s", err, strings.TrimSpace(errb.String()))
	}
	if out.Len() == 0 {
		return nil, errors.New("shader: kitty has no shader types")
	}
	return out.Bytes(), nil
}

// NewChecker sets up dir with kitty's types module and katnip's libraries.
// libs are more library files the checked shaders import.
func NewChecker(dir, kittyCmd string, libs map[string][]byte) (*Checker, error) {
	types, err := KittyTypes(kittyCmd)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	c := &Checker{dir: dir, slangc: Slangc()}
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
	c.key = keyOf(ver, types, all)
	return c, nil
}

// Key changes whenever something a check depends on changes, other than the
// checked source itself: slangc, kitty's types, the libraries. Results
// cached under it stay true.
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

// Reflect compiles name with entry as a fragment shader and returns slangc's
// reflection JSON. User attributes on the parameters show up in it, which
// makes it a parser for declarations written as plain slang.
func (c *Checker) Reflect(name string, src []byte, entry string) ([]byte, error) {
	if reserved(name) {
		return nil, fmt.Errorf("shader: %q is not a usable shader file name", name)
	}
	path := filepath.Join(c.dir, name)
	if err := writeIfChanged(path, src); err != nil {
		return nil, err
	}
	base := filepath.Join(c.dir, strings.TrimSuffix(name, ".slang"))
	defer os.Remove(base + ".glsl")
	defer os.Remove(base + ".json")
	if _, err := c.run(nil, "-target", "glsl", "-entry", entry, "-stage", "fragment",
		"-o", base+".glsl", "-reflection-json", base+".json", path); err != nil {
		return nil, err
	}
	return os.ReadFile(base + ".json")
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
