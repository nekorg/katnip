// Copyright (c) 2025 Nekorg All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.
//
// SPDX-License-Identifier: bsd

package shader

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// testKitty is the kitty the checks read, KATNIP_TEST_KITTY or kitty
func testKitty() string {
	if k := os.Getenv("KATNIP_TEST_KITTY"); k != "" {
		return k
	}
	return "kitty"
}

func checker(t *testing.T, libs map[string][]byte) *Checker {
	t.Helper()
	for _, bin := range []string{testKitty(), Slangc()[0]} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("no %s", bin)
		}
	}
	c, err := NewChecker(t.TempDir(), testKitty(), libs)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

const goodShader = `#language slang 2026
import kitty_custom_shader_types;
import strip;
import lib;
public float4 fragment_main(float4 color, KittyTextures t, KittyCustomShaderData d) {
    Strip s = strip_open(t, d);
    return s.ok ? color * half_of(1.0) : color;
}
`

var lib = map[string][]byte{"lib.slang": []byte("#language slang 2026\npublic float half_of(float x) { return x * 0.5; }\n")}

func TestCheckerModule(t *testing.T) {
	c := checker(t, lib)
	if err := c.Module("good.slang", []byte(goodShader)); err != nil {
		t.Fatal(err)
	}
	bad := strings.Replace(goodShader, "half_of(1.0)", "no_such(1.0)", 1)
	err := c.Module("bad.slang", []byte(bad))
	if err == nil || !strings.Contains(err.Error(), "no_such") {
		t.Fatalf("err = %v, want slangc's message naming the identifier", err)
	}
	// kitty fails on warnings too
	warn := strings.Replace(goodShader, "Strip s =", "int lossy = 1.5; color *= float(lossy); Strip s =", 1)
	if err := c.Module("warn.slang", []byte(warn)); err == nil {
		t.Fatal("a warning passed")
	}
	if err := c.Module(StripModule, []byte(goodShader)); err == nil {
		t.Fatal("checked over katnip's own module")
	}
}

func TestCheckerReflectSeesUserAttributes(t *testing.T) {
	c := checker(t, nil)
	src := `#language slang 2026
[__AttributeUsage(_AttributeTargets.Var)]
public struct DefaultAttribute { float v; };
struct Params { [Default(0.25)] float level; };
uniform Params p;
[shader("fragment")]
float4 entry(float4 pos: SV_Position) : SV_Target { return float4(p.level); }
`
	j, err := c.Reflect("r.slang", []byte(src), "entry")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(j, []byte(`"Default"`)) || !bytes.Contains(j, []byte("0.25")) {
		t.Fatalf("no attribute in:\n%s", j)
	}
}

func TestCheckerLinkCatchesWhatTheProfileLacks(t *testing.T) {
	c := checker(t, nil)
	if !slices.ContainsFunc(c.targets, func(t Target) bool { return slices.Contains(t.Args, "glsl_150") }) {
		t.Skipf("kitty links for %v", c.targets)
	}
	src := `#language slang 2026
uniform uint u;
[shader("fragment")]
float4 entry(float4 pos: SV_Position) : SV_Target { return float4(CAST); }
`
	if err := c.Link("ok.slang", []byte(strings.Replace(src, "CAST", "float(u)", 1)), "entry"); err != nil {
		t.Fatal(err)
	}
	bits := []byte(strings.Replace(src, "CAST", "asfloat(u)", 1))
	if err := c.Module("bits.slang", bits); err != nil {
		t.Fatalf("module: %v", err)
	}
	// glsl_150 has no bit casts, kitty fails the pipeline on them at link time
	err := c.Link("bits.slang", bits, "entry")
	if err == nil || !strings.Contains(err.Error(), "profile") {
		t.Fatalf("err = %v, want the profile upgrade", err)
	}
	if len(c.targets) > 1 && !strings.HasPrefix(err.Error(), "glsl-") {
		t.Fatalf("err = %v, want the target named", err)
	}
}

func TestCheckerTargets(t *testing.T) {
	c := checker(t, nil)
	ids := []string{}
	for _, tg := range c.Targets() {
		if len(tg.Args) < 2 || tg.Args[0] != "-target" {
			t.Errorf("%s links with %v", tg.ID, tg.Args)
		}
		ids = append(ids, tg.ID)
	}
	t.Logf("targets %v", ids)
	// every kitty links glsl; the ones with a vulkan driver spirv too
	if !slices.ContainsFunc(ids, func(id string) bool { return strings.HasPrefix(id, "glsl-") }) {
		t.Fatalf("no glsl target in %v", ids)
	}
}

func TestCheckerKeyFollowsTheTargets(t *testing.T) {
	a := checker(t, nil)
	b := *a
	b.targets = append(slices.Clone(a.targets), Target{ID: "spirv-99", Args: []string{"-target", "spirv"}})
	tj := func(c *Checker) []byte { return keyOf(c.targetsKey(), nil, nil) }
	if bytes.Equal(tj(a), tj(&b)) {
		t.Fatal("a new target kept the key")
	}
}

func TestCheckerKeyFollowsTheLibraries(t *testing.T) {
	a, b := checker(t, lib), checker(t, lib)
	if !bytes.Equal(a.Key(), b.Key()) {
		t.Fatal("same inputs, different keys")
	}
	changed := map[string][]byte{"lib.slang": append([]byte("// v2\n"), lib["lib.slang"]...)}
	if bytes.Equal(a.Key(), checker(t, changed).Key()) {
		t.Fatal("a changed library kept the key")
	}
}

func TestCheckerReusesCachedEnv(t *testing.T) {
	if Available(testKitty()) != nil {
		t.Skip("needs kitty 0.49+ and slangc")
	}
	dir := t.TempDir()
	a, err := NewChecker(dir, testKitty(), nil)
	if err != nil {
		t.Fatalf("first NewChecker: %v", err)
	}
	mod := filepath.Join(dir, typesModFile)
	before, err := os.Stat(mod)
	if err != nil {
		t.Fatalf("stat types module: %v", err)
	}
	b, err := NewChecker(dir, testKitty(), nil)
	if err != nil {
		t.Fatalf("second NewChecker: %v", err)
	}
	after, err := os.Stat(mod)
	if err != nil {
		t.Fatalf("stat types module after: %v", err)
	}
	if !before.ModTime().Equal(after.ModTime()) {
		t.Fatal("second NewChecker recompiled kitty_custom_shader_types")
	}
	if !bytes.Equal(a.Key(), b.Key()) {
		t.Fatal("cached NewChecker returned different key")
	}
}

func TestProbeCached(t *testing.T) {
	if Available(testKitty()) != nil {
		t.Skip("needs kitty 0.49+ and slangc")
	}
	dir := t.TempDir()
	a, err := ProbeCached(dir, testKitty())
	if err != nil {
		t.Fatalf("first ProbeCached: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, probeCacheFile)); err != nil {
		t.Fatalf("probe cache file missing: %v", err)
	}
	b, err := ProbeCached(dir, testKitty())
	if err != nil {
		t.Fatalf("second ProbeCached: %v", err)
	}
	if a.Version != b.Version {
		t.Fatalf("version mismatch: %v vs %v", a.Version, b.Version)
	}
}

func TestCheckerLibModulesAndCompileModule(t *testing.T) {
	c := checker(t, lib)
	mods := c.LibModules()
	for _, want := range []string{"strip.slang-module", "store.slang-module", "lib.slang-module"} {
		if len(mods[want]) == 0 {
			t.Fatalf("missing precompiled lib module %s", want)
		}
	}
	b, err := c.CompileModule("good.slang", []byte(goodShader))
	if err != nil || len(b) == 0 {
		t.Fatalf("CompileModule: %v (len=%d)", err, len(b))
	}
}

func TestKittyServerFraming(t *testing.T) {
	var buf bytes.Buffer
	putU32(&buf, 0)
	putU32(&buf, slangFlagExiting)
	putBytes(&buf, []byte("v2026"))
	putBytes(&buf, []byte("warn"))
	st, fl, out, errOut, err := readServerResponse(&buf)
	if err != nil || st != 0 || fl != slangFlagExiting || string(out) != "v2026" || string(errOut) != "warn" {
		t.Fatalf("framing mismatch: st=%d fl=%d out=%q errOut=%q err=%v", st, fl, out, errOut, err)
	}
}
