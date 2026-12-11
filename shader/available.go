// Copyright (c) 2025 Nekorg All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.
//
// SPDX-License-Identifier: bsd

package shader

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// MinKitty is the first kitty with custom shaders.
var MinKitty = [3]int{0, 49, 0}

// PersistKitty is the first kitty that sizes persist to each OS window.
// Older ones give every OS window a persist the size of the largest one,
// which a Store on a small panel pays for in full.
var PersistKitty = [3]int{0, 51, 2}

var (
	// ErrNoSlangc means kitty would not find a working slang compiler.
	ErrNoSlangc = errors.New("slangc not found")
	// ErrOldKitty means kitty predates custom shaders.
	ErrOldKitty = errors.New("kitty is too old for custom shaders")
)

// Kitty is what Probe found out about a kitty.
type Kitty struct {
	Version [3]int
}

// PersistPerWindow reports whether persist is sized to each OS window, see
// PersistKitty.
func (k Kitty) PersistPerWindow() bool { return !older(k.Version, PersistKitty) }

// Available reports whether kitty, run as kittyCmd ("" for "kitty"), can
// load custom shaders. Check before setting custom_shaders: when it can't,
// kitty covers the panel with an error window instead of drawing it.
func Available(kittyCmd string) error {
	_, err := Probe(kittyCmd)
	return err
}

// Probe is Available that also says which kitty it found. The version is
// set whenever it could be read, errors or not.
func Probe(kittyCmd string) (Kitty, error) {
	var k Kitty
	if kittyCmd == "" {
		kittyCmd = "kitty"
	}
	out, err := run(kittyCmd, "--version")
	if err != nil {
		return k, fmt.Errorf("running %s --version: %w", kittyCmd, err)
	}
	v, ok := kittyVersion(out)
	if !ok {
		return k, fmt.Errorf("cannot read a version out of %q", strings.TrimSpace(out))
	}
	k.Version = v
	if older(v, MinKitty) {
		return k, fmt.Errorf("%w: %d.%d.%d, need %d.%d.%d", ErrOldKitty, v[0], v[1], v[2], MinKitty[0], MinKitty[1], MinKitty[2])
	}
	// same lookup as kitty: $SLANGC split like a shell would, else slangc
	cmd := splitShell(os.Getenv("SLANGC"))
	if len(cmd) == 0 {
		cmd = []string{"slangc"}
	}
	if _, err := exec.LookPath(cmd[0]); err != nil {
		return k, fmt.Errorf("%w: %s", ErrNoSlangc, cmd[0])
	}
	// kitty runs this on every pipeline load, a broken install fails here too.
	// prefer libslang/kitty-slangc when SLANGC is unset to avoid a ~330ms spawn.
	comp := selectCompiler(kittyCmd, cmd)
	defer comp.close()
	if _, err := comp.version(); err != nil {
		return k, fmt.Errorf("%w: %s -version: %v", ErrNoSlangc, cmd[0], err)
	}
	return k, nil
}

const probeCacheFile = "probe.json"

type probeCache struct {
	KittyStamp  string `json:"kitty_stamp"`
	SlangcStamp string `json:"slangc_stamp"`
	Version     [3]int `json:"version"`
}

// ProbeCached reuses a cached Probe result in cacheDir when kitty and slangc
// binaries are unchanged, skipping subprocess spawns on cache hit.
func ProbeCached(cacheDir, kittyCmd string) (Kitty, error) {
	if kittyCmd == "" {
		kittyCmd = "kitty"
	}
	kStamp, _ := BinStamp(kittyCmd)
	sl := Slangc()
	sBin, _ := BinStamp(sl[0])
	sStamp := ""
	if sBin != "" {
		sStamp = sBin + "\x00" + strings.Join(sl, "\x00")
	}
	if cacheDir != "" && kStamp != "" && sStamp != "" {
		if b, err := os.ReadFile(filepath.Join(cacheDir, probeCacheFile)); err == nil {
			var pc probeCache
			if json.Unmarshal(b, &pc) == nil && pc.KittyStamp == kStamp && pc.SlangcStamp == sStamp && pc.Version != ([3]int{}) {
				k := Kitty{Version: pc.Version}
				if older(k.Version, MinKitty) {
					return k, fmt.Errorf("%w: %d.%d.%d, need %d.%d.%d", ErrOldKitty, k.Version[0], k.Version[1], k.Version[2], MinKitty[0], MinKitty[1], MinKitty[2])
				}
				return k, nil
			}
		}
	}
	k, err := Probe(kittyCmd)
	if err == nil && cacheDir != "" && kStamp != "" && sStamp != "" {
		if os.MkdirAll(cacheDir, 0o755) == nil {
			if b, merr := json.Marshal(probeCache{
				KittyStamp:  kStamp,
				SlangcStamp: sStamp,
				Version:     k.Version,
			}); merr == nil {
				_ = writeIfChanged(filepath.Join(cacheDir, probeCacheFile), b)
			}
		}
	}
	return k, err
}

func run(name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	return string(out), err
}

var versionRe = regexp.MustCompile(`kitty (\d+)\.(\d+)\.(\d+)`)

func kittyVersion(s string) ([3]int, bool) {
	m := versionRe.FindStringSubmatch(s)
	if m == nil {
		return [3]int{}, false
	}
	var v [3]int
	for i := range v {
		v[i], _ = strconv.Atoi(m[i+1])
	}
	return v, true
}

func older(v, min [3]int) bool {
	for i := range v {
		if v[i] != min[i] {
			return v[i] < min[i]
		}
	}
	return false
}

// splitShell is the subset of shlex kitty applies to $SLANGC: whitespace
// separates words, quotes group them, backslash escapes outside single
// quotes.
func splitShell(s string) []string {
	var (
		words       []string
		cur         strings.Builder
		inWord      bool
		single, dbl bool
		escaped     bool
	)
	for _, r := range s {
		switch {
		case escaped:
			cur.WriteRune(r)
			escaped = false
		case r == '\\' && !single:
			escaped, inWord = true, true
		case r == '\'' && !dbl:
			single, inWord = !single, true
		case r == '"' && !single:
			dbl, inWord = !dbl, true
		case (r == ' ' || r == '\t' || r == '\n') && !single && !dbl:
			if inWord {
				words = append(words, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			cur.WriteRune(r)
			inWord = true
		}
	}
	if inWord {
		words = append(words, cur.String())
	}
	return words
}
