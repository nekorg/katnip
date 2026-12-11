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
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Checker compiles shaders the way kitty does. kitty disables a whole
// pipeline when one shader in it fails, so a program that loads shaders it
// did not write checks each one first and leaves the broken ones out.
type Checker struct {
	dir    string
	slangc []string
	comp   compiler
	// every target kitty may link pipelines for
	targets []Target
	// what the checks depend on besides the file checked, see Key
	key []byte
	// precompiled library .slang-module file names in dir
	libMods []string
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
	if fastTypes, fastTargets, ok := kittyTypesFast(kittyCmd); ok {
		return fastTypes, fastTargets, nil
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

// reads types.slang and shader targets straight from kitty's install tree
// instead of booting python via kitty +runpy (~250ms). falls back on any layout mismatch.
func kittyTypesFast(kittyCmd string) ([]byte, []Target, bool) {
	p, err := exec.LookPath(kittyCmd)
	if err != nil {
		return nil, nil, false
	}
	if real, err := filepath.EvalSymlinks(p); err == nil {
		p = real
	}
	binDir := filepath.Dir(p)
	bases := []string{
		filepath.Join(binDir, "..", "lib", "kitty"),
		filepath.Join(binDir, "..", "lib64", "kitty"),
		filepath.Join(binDir, "..", "Resources", "kitty"),
	}
	for _, base := range bases {
		types, err := os.ReadFile(filepath.Join(base, "kitty", "shaders", "custom", "types.slang"))
		if err != nil || len(types) == 0 {
			continue
		}
		shadersDir := filepath.Join(base, "shaders")
		entries, err := os.ReadDir(shadersDir)
		if err != nil {
			continue
		}
		var targets []Target
		unknown := false
		for _, ent := range entries {
			if !ent.IsDir() {
				continue
			}
			if _, err := os.Stat(filepath.Join(shadersDir, ent.Name(), "graphics.json")); err != nil {
				continue
			}
			tg, ok := parseKittyTarget(ent.Name())
			if !ok {
				unknown = true
				break
			}
			targets = append(targets, tg)
		}
		if unknown {
			return nil, nil, false
		}
		if len(targets) > 0 {
			slices.SortFunc(targets, func(a, b Target) int { return strings.Compare(a.ID, b.ID) })
			return types, targets, true
		}
		// kitty 0.49-0.51 ships flat glsl shaders with glsl-uniforms.json
		if _, err := os.Stat(filepath.Join(shadersDir, "glsl-uniforms.json")); err == nil {
			return types, []Target{{ID: "glsl-150", Args: []string{"-target", "glsl", "-profile", "glsl_150"}}}, true
		}
	}
	return nil, nil, false
}

func parseKittyTarget(spec string) (Target, bool) {
	family, verStr, ok := strings.Cut(spec, "-")
	if !ok {
		return Target{}, false
	}
	ver, err := strconv.Atoi(verStr)
	if err != nil || ver <= 0 {
		return Target{}, false
	}
	maj, minor := ver/10, ver%10
	switch family {
	case "glsl":
		prof := max(150, ver)
		return Target{ID: spec, Args: []string{"-target", "glsl", "-profile", fmt.Sprintf("glsl_%d", prof)}}, true
	case "spirv":
		return Target{ID: spec, Args: []string{"-target", "spirv", "-profile", "glsl_450", "-capability", fmt.Sprintf("spirv_%d_%d", maj, minor), "-fvk-use-entrypoint-name"}}, true
	case "msl":
		return Target{ID: spec, Args: []string{"-target", "metal", "-capability", fmt.Sprintf("METAL_%d_%d", maj, minor), "-line-directive-mode", "none"}}, true
	default:
		return Target{}, false
	}
}

// BinStamp returns a stat fingerprint for executable cmd (resolved path, size,
// and mtime), for fast cache invalidation across runs.
func BinStamp(cmd string) (string, error) {
	p, err := exec.LookPath(cmd)
	if err != nil {
		return "", err
	}
	if real, err := filepath.EvalSymlinks(p); err == nil {
		p = real
	}
	fi, err := os.Stat(p)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s\x00%d\x00%d", p, fi.Size(), fi.ModTime().UnixNano()), nil
}

// LibKey hashes katnip's embedded shader library sources.
func LibKey() string {
	h := sha256.New()
	for _, b := range [][]byte{stripSource, storeSource, storeCopySource} {
		fmt.Fprintf(h, "%d\x00", len(b))
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil))
}

const (
	checkerEnvFile = "checker-env.json"
	typesModFile   = "kitty-custom-shader-types.slang-module"
	libModsKeyFile = "lib-mods.key"
)

type checkerEnv struct {
	KittyStamp  string   `json:"kitty_stamp"`
	SlangcStamp string   `json:"slangc_stamp"`
	SlangcVer   string   `json:"slangc_ver"`
	Targets     []Target `json:"targets"`
	Types       string   `json:"types"`
}

func loadCheckerEnv(dir, kStamp, sStamp string) (checkerEnv, bool) {
	if kStamp == "" || sStamp == "" {
		return checkerEnv{}, false
	}
	b, err := os.ReadFile(filepath.Join(dir, checkerEnvFile))
	if err != nil {
		return checkerEnv{}, false
	}
	var env checkerEnv
	if json.Unmarshal(b, &env) != nil {
		return checkerEnv{}, false
	}
	if env.KittyStamp != kStamp || env.SlangcStamp != sStamp || env.SlangcVer == "" || len(env.Targets) == 0 || env.Types == "" {
		return checkerEnv{}, false
	}
	if _, err := os.Stat(filepath.Join(dir, typesModFile)); err != nil {
		return checkerEnv{}, false
	}
	return env, true
}

// NewChecker sets up dir with kitty's types module and katnip's libraries.
// libs are more library files the checked shaders import.
func NewChecker(dir, kittyCmd string, libs map[string][]byte) (*Checker, error) {
	if kittyCmd == "" {
		kittyCmd = "kitty"
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	slangc := Slangc()
	c := &Checker{dir: dir, slangc: slangc, comp: selectCompiler(kittyCmd, slangc)}

	all := map[string][]byte{StripModule: stripSource, StoreModule: storeSource}
	for name, src := range libs {
		if reserved(name) || all[name] != nil {
			c.Close()
			return nil, fmt.Errorf("shader: %q is not a usable library file name", name)
		}
		all[name] = src
	}
	for name, src := range all {
		if err := writeIfChanged(filepath.Join(dir, name), src); err != nil {
			c.Close()
			return nil, err
		}
	}

	kStamp, _ := BinStamp(kittyCmd)
	sBin, _ := BinStamp(slangc[0])
	sStamp := ""
	if sBin != "" {
		sStamp = sBin + "\x00" + strings.Join(slangc, "\x00")
	}

	var (
		types   []byte
		targets []Target
		ver     string
	)
	if env, ok := loadCheckerEnv(dir, kStamp, sStamp); ok {
		types = []byte(env.Types)
		targets = env.Targets
		ver = env.SlangcVer
	} else {
		var (
			kerr, serr error
			wg         sync.WaitGroup
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			types, targets, kerr = KittyTypes(kittyCmd)
		}()
		go func() {
			defer wg.Done()
			ver, serr = c.comp.version()
		}()
		wg.Wait()
		if kerr != nil {
			c.Close()
			return nil, kerr
		}
		if serr != nil {
			c.Close()
			return nil, fmt.Errorf("%w: %v", ErrNoSlangc, serr)
		}
		modPath := filepath.Join(dir, typesModFile)
		tmp, err := os.CreateTemp(dir, ".types-*.slang-module")
		if err != nil {
			c.Close()
			return nil, err
		}
		tmpName := tmp.Name()
		tmp.Close()
		if _, err := c.run(types, "-module-name", "kitty_custom_shader_types", "-o", tmpName, "--", "-"); err != nil {
			os.Remove(tmpName)
			c.Close()
			return nil, fmt.Errorf("shader: kitty's shader types do not compile: %v", err)
		}
		if err := os.Rename(tmpName, modPath); err != nil {
			os.Remove(tmpName)
			c.Close()
			return nil, err
		}
		if kStamp != "" && sStamp != "" {
			if b, err := json.Marshal(checkerEnv{
				KittyStamp:  kStamp,
				SlangcStamp: sStamp,
				SlangcVer:   ver,
				Targets:     targets,
				Types:       string(types),
			}); err == nil {
				_ = writeIfChanged(filepath.Join(dir, checkerEnvFile), b)
			}
		}
	}
	c.targets = targets
	c.key = keyOf(ver+"\x00"+c.targetsKey(), types, all)
	c.precompileLibs(all)
	return c, nil
}

// Close releases any compiler backend resources held by c.
func (c *Checker) Close() {
	if c != nil && c.comp != nil {
		c.comp.close()
	}
}

// precompileLibs builds .slang-module files for strip, store, and extra libs once
// per checker key so subsequent checks and kitty load binary ir instead of source.
func (c *Checker) precompileLibs(all map[string][]byte) {
	order := make([]string, 0, len(all))
	order = append(order, StripModule, StoreModule)
	var extra []string
	for name := range all {
		if name != StripModule && name != StoreModule {
			extra = append(extra, name)
		}
	}
	slices.Sort(extra)
	order = append(order, extra...)

	keyHex := hex.EncodeToString(c.key)
	keyPath := filepath.Join(c.dir, libModsKeyFile)
	cached := false
	if b, err := os.ReadFile(keyPath); err == nil && string(b) == keyHex {
		cached = true
		for _, name := range order {
			mod := strings.TrimSuffix(name, ".slang") + ".slang-module"
			if _, err := os.Stat(filepath.Join(c.dir, mod)); err != nil {
				cached = false
				break
			}
		}
	}
	if cached {
		for _, name := range order {
			c.libMods = append(c.libMods, strings.TrimSuffix(name, ".slang")+".slang-module")
		}
		return
	}
	// drop stale .slang-module files before rebuilding so slang does not import old ir
	for _, name := range order {
		mod := strings.TrimSuffix(name, ".slang") + ".slang-module"
		_ = os.Remove(filepath.Join(c.dir, mod))
	}
	built := make([]string, 0, len(order))
	allOK := true
	for _, name := range order {
		mod := strings.TrimSuffix(name, ".slang") + ".slang-module"
		out := filepath.Join(c.dir, mod)
		tmp, err := os.CreateTemp(c.dir, ".lib-*.slang-module")
		if err != nil {
			allOK = false
			continue
		}
		tmpName := tmp.Name()
		tmp.Close()
		if _, err := c.run(nil, "-o", tmpName, filepath.Join(c.dir, name)); err != nil {
			os.Remove(tmpName)
			allOK = false
			continue
		}
		if err := os.Rename(tmpName, out); err != nil {
			os.Remove(tmpName)
			allOK = false
			continue
		}
		built = append(built, mod)
	}
	c.libMods = built
	if allOK {
		_ = writeIfChanged(keyPath, []byte(keyHex))
	}
}

// LibModules returns precompiled .slang-module bytes for strip, store, and
// extra libraries so callers can place them into kitty's pipeline dir.
func (c *Checker) LibModules() map[string][]byte {
	if len(c.libMods) == 0 {
		return nil
	}
	out := make(map[string][]byte, len(c.libMods))
	for _, name := range c.libMods {
		if b, err := os.ReadFile(filepath.Join(c.dir, name)); err == nil && len(b) > 0 {
			out[name] = b
		}
	}
	return out
}

// PutModule writes a cached .slang-module into the checker dir so Link can
// import it without recompiling the module from source.
func (c *Checker) PutModule(name string, data []byte) error {
	if filepath.Base(name) != name || !strings.HasSuffix(name, ".slang-module") {
		return fmt.Errorf("shader: %q is not a usable module file name", name)
	}
	return writeIfChanged(filepath.Join(c.dir, name), data)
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

// Module compiles name as kitty compiles a shader of a pipeline and keeps the
// resulting .slang-module in the checker dir so later Link calls reuse it.
func (c *Checker) Module(name string, src []byte) error {
	_, err := c.CompileModule(name, src)
	return err
}

// CompileModule compiles name into a .slang-module, keeps it in the checker
// dir for Link, and returns the compiled binary ir bytes.
func (c *Checker) CompileModule(name string, src []byte) ([]byte, error) {
	if reserved(name) {
		return nil, fmt.Errorf("shader: %q is not a usable shader file name", name)
	}
	path := filepath.Join(c.dir, name)
	if err := writeIfChanged(path, src); err != nil {
		return nil, err
	}
	out := filepath.Join(c.dir, strings.TrimSuffix(name, ".slang")+".slang-module")
	tmp, err := os.CreateTemp(c.dir, ".mod-*.slang-module")
	if err != nil {
		return nil, err
	}
	tmpName := tmp.Name()
	tmp.Close()
	if _, err := c.run(nil, "-o", tmpName, path); err != nil {
		os.Remove(tmpName)
		os.Remove(out)
		return nil, err
	}
	if err := os.Rename(tmpName, out); err != nil {
		os.Remove(tmpName)
		return nil, err
	}
	return os.ReadFile(out)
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
	full := make([]string, 0, 6+len(args))
	full = append(full, "-warnings-as-errors", "all", "-lang", "slang", "-I", c.dir)
	full = append(full, args...)
	return c.comp.compile(stdin, c.dir, full...)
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
