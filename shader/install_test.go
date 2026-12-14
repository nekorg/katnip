// Copyright (c) 2025 Nekorg All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.
//
// SPDX-License-Identifier: bsd

package shader

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

var effects = fstest.MapFS{
	"glow.slang":  {Data: []byte("#language slang 2026\nimport strip;\n")},
	"blur.slang":  {Data: []byte("#language slang 2026\n")},
	"strip.slang": {Data: []byte("not ours")},
}

func TestInstallWritesPipeline(t *testing.T) {
	dir := t.TempDir()
	ov, err := Install(dir, Pipeline{
		Files: effects,
		Groups: []Group{
			{On: "bar", Step: 16 * time.Millisecond, Shaders: []string{"glow.slang"}, Extra: []string{"animation_curve ease"}},
			{Shaders: []string{"blur.slang", "glow.slang"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if ov != "custom_shaders="+filepath.Join(dir, pipelineFile) {
		t.Fatalf("override = %q", ov)
	}
	got, _ := os.ReadFile(filepath.Join(dir, pipelineFile))
	want := "startgroup\nanimation_step 16\nanimation_start user:bar\nanimation_stop never\nanimation_curve ease\nshaders glow.slang\nendgroup\n" +
		"startgroup\nanimation_step 0\nshaders blur.slang glow.slang\nendgroup\n"
	if string(got) != want {
		t.Fatalf("pipeline:\n%s\nwant:\n%s", got, want)
	}
	strip, _ := os.ReadFile(filepath.Join(dir, StripModule))
	if string(strip) != string(stripSource) {
		t.Fatal("strip.slang is not the embedded decoder")
	}
	glow, _ := os.ReadFile(filepath.Join(dir, "glow.slang"))
	if !strings.HasPrefix(string(glow), "#language slang 2026\nimport strip;\n") || !strings.Contains(string(glow), "// katnip modules ") {
		t.Fatalf("glow.slang not copied and stamped:\n%s", glow)
	}
}

func TestInstallIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	p := Pipeline{Files: effects, Groups: []Group{{Shaders: []string{"glow.slang"}}}}
	if _, err := Install(dir, p); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "glow.slang")
	old := time.Unix(1, 0)
	os.Chtimes(path, old, old)
	if _, err := Install(dir, p); err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(path)
	if !st.ModTime().Equal(old) {
		t.Fatal("an unchanged file was rewritten")
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".katnip-") {
			t.Fatalf("temp file left behind: %s", e.Name())
		}
	}
}

func TestInstallRejects(t *testing.T) {
	cases := map[string]Pipeline{
		"no groups":         {Files: effects},
		"empty group":       {Files: effects, Groups: []Group{{}}},
		"two word event":    {Files: effects, Groups: []Group{{On: "a b", Shaders: []string{"glow.slang"}}}},
		"or in event":       {Files: effects, Groups: []Group{{On: "a|b", Shaders: []string{"glow.slang"}}}},
		"decoder name":      {Files: effects, Groups: []Group{{Shaders: []string{StripModule}}}},
		"path":              {Files: effects, Groups: []Group{{Shaders: []string{"../glow.slang"}}}},
		"not slang":         {Files: effects, Groups: []Group{{Shaders: []string{"glow.glsl"}}}},
		"missing":           {Files: effects, Groups: []Group{{Shaders: []string{"nope.slang"}}}},
		"store name":        {Files: effects, Groups: []Group{{Shaders: []string{StoreModule}}}},
		"bad texture":       {Files: effects, Textures: []string{"c"}, Groups: []Group{{Shaders: []string{"glow.slang"}}}},
		"attach first":      {Files: effects, Groups: []Group{{Attach: true, Shaders: []string{"glow.slang"}}}},
		"attach and on":     {Files: effects, Groups: []Group{{Shaders: []string{"glow.slang"}}, {Attach: true, On: "x", Shaders: []string{"glow.slang"}}}},
		"undeclared output": {Files: effects, Groups: []Group{{Output: "a", Shaders: []string{"glow.slang"}}, {Shaders: []string{"glow.slang"}}}},
		"last not screen":   {Files: effects, Textures: []string{"a"}, Groups: []Group{{Output: "a", Shaders: []string{"glow.slang"}}}},
		"module as shader":  {Files: effects, Modules: []string{"blur.slang"}, Groups: []Group{{Shaders: []string{"blur.slang"}}}},
		"strip as module":   {Files: effects, Modules: []string{StripModule}, Groups: []Group{{Shaders: []string{"glow.slang"}}}},
		"missing module":    {Files: effects, Modules: []string{"nope.slang"}, Groups: []Group{{Shaders: []string{"glow.slang"}}}},
		"off without on":    {Files: effects, Groups: []Group{{Off: "x", Shaders: []string{"glow.slang"}}}},
		"off is on":         {Files: effects, Groups: []Group{{On: "x", Off: "x", Shaders: []string{"glow.slang"}}}},
		"two word off":      {Files: effects, Groups: []Group{{On: "x", Off: "y z", Shaders: []string{"glow.slang"}}}},
		"viewport outside":  {Files: effects, Textures: []string{"a"}, Groups: []Group{{Output: "a", Viewport: [4]float64{0.5, 0, 0.6, 1}, Shaders: []string{"glow.slang"}}, {Shaders: []string{"glow.slang"}}}},
		"viewport empty":    {Files: effects, Textures: []string{"a"}, Groups: []Group{{Output: "a", Viewport: [4]float64{0.1, 0, 0, 1}, Shaders: []string{"glow.slang"}}, {Shaders: []string{"glow.slang"}}}},
		"last viewport":     {Files: effects, Groups: []Group{{Viewport: [4]float64{0, 0, 0.5, 0.5}, Shaders: []string{"glow.slang"}}}},
	}
	for name, p := range cases {
		if _, err := Install(t.TempDir(), p); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestInstallWritesStorePipeline(t *testing.T) {
	dir := t.TempDir()
	_, err := Install(dir, Pipeline{
		Files:    effects,
		Textures: []string{"a", "persist"},
		Groups: []Group{
			{On: "fx", Output: "a", Shaders: []string{"glow.slang"}},
			{Attach: true, Output: "persist", Shaders: []string{StoreCopy}},
			{Attach: true, Shaders: []string{"blur.slang"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(dir, pipelineFile))
	want := "textures a persist\n" +
		"startgroup\nanimation_step 0\nanimation_start user:fx\nanimation_stop never\noutput_texture a\nshaders glow.slang\nendgroup\n" +
		"startgroup\nattach\nanimation_step 0\noutput_texture persist\nshaders " + StoreCopy + "\nendgroup\n" +
		"startgroup\nattach\nanimation_step 0\nshaders blur.slang\nendgroup\n"
	if string(got) != want {
		t.Fatalf("pipeline:\n%s\nwant:\n%s", got, want)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, StoreModule)); string(b) != string(storeSource) {
		t.Fatal("store.slang is not the embedded library")
	}
	if b, _ := os.ReadFile(filepath.Join(dir, StoreCopy)); !strings.HasPrefix(string(b), string(storeCopySource)) {
		t.Fatal("the copy shader was not supplied")
	}
}

func TestInstallWritesModulesAndStampsTheirHash(t *testing.T) {
	dir := t.TempDir()
	files := fstest.MapFS{
		"main.slang": {Data: []byte("#language slang 2026\nimport lib;\n")},
		"lib.slang":  {Data: []byte("#language slang 2026\n// v1\n")},
	}
	p := Pipeline{Files: files, Modules: []string{"lib.slang"}, Groups: []Group{{Shaders: []string{"main.slang"}}}}
	if _, err := Install(dir, p); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "lib.slang")); string(b) != string(files["lib.slang"].Data) {
		t.Fatalf("lib.slang = %q, want it as is", b)
	}
	first, _ := os.ReadFile(filepath.Join(dir, "main.slang"))
	files["lib.slang"] = &fstest.MapFile{Data: []byte("#language slang 2026\n// v2\n")}
	if _, err := Install(dir, p); err != nil {
		t.Fatal(err)
	}
	second, _ := os.ReadFile(filepath.Join(dir, "main.slang"))
	if string(first) == string(second) {
		t.Fatal("a changed module left the shader's stamp alone, kitty would not recompile")
	}
	if pl, _ := os.ReadFile(filepath.Join(dir, pipelineFile)); strings.Contains(string(pl), "lib.slang") {
		t.Fatalf("a module went into the pipeline:\n%s", pl)
	}
}

func TestInstallWritesOffViewportAndLeaderStep(t *testing.T) {
	dir := t.TempDir()
	_, err := Install(dir, Pipeline{
		Files:    effects,
		Textures: []string{"a"},
		Groups: []Group{
			{On: "tick", Off: "idle", Step: time.Millisecond, Output: "a", Viewport: [4]float64{0, 0, 0.25, 0.5}, Shaders: []string{"glow.slang"}},
			{On: "fx", Step: 16 * time.Millisecond, Output: "a", Shaders: []string{"glow.slang"}},
			{Attach: true, Shaders: []string{"blur.slang"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(dir, pipelineFile))
	want := "textures a\n" +
		"startgroup\nanimation_step 1\nanimation_start user:tick\nanimation_stop user:idle\n" +
		"viewport_pos 0 0\nviewport_size 0.25 0.5\noutput_texture a\nshaders glow.slang\nendgroup\n" +
		"startgroup\nanimation_step 16\nanimation_start user:fx\nanimation_stop never\noutput_texture a\nshaders glow.slang\nendgroup\n" +
		"startgroup\nattach\nanimation_step 16\nshaders blur.slang\nendgroup\n"
	if string(got) != want {
		t.Fatalf("pipeline:\n%s\nwant:\n%s", got, want)
	}
}
