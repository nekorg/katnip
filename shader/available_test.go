// Copyright (c) 2025 Nekorg All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.
//
// SPDX-License-Identifier: bsd

package shader

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// fake writes an executable script named name into dir that prints out and
// exits with code.
func fake(t *testing.T, dir, name, out string, code int) string {
	t.Helper()
	p := filepath.Join(dir, name)
	script := "#!/bin/sh\nprintf '%s\\n' '" + out + "'\nexit " + string(rune('0'+code)) + "\n"
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestAvailable(t *testing.T) {
	dir := t.TempDir()
	newKitty := fake(t, dir, "kitty-new", "kitty 0.51.1 created by Kovid Goyal", 0)
	oldKitty := fake(t, dir, "kitty-old", "kitty 0.42.2 created by Kovid Goyal", 0)
	weird := fake(t, dir, "kitty-weird", "hello", 0)
	fake(t, dir, "slangc", "2026.1", 0)
	broken := fake(t, dir, "slangc-broken", "boom", 1)

	t.Setenv("PATH", dir)
	t.Setenv("SLANGC", "")
	if err := Available(newKitty); err != nil {
		t.Fatalf("all present: %v", err)
	}
	if err := Available(oldKitty); !errors.Is(err, ErrOldKitty) {
		t.Fatalf("old kitty: %v", err)
	}
	if err := Available(weird); err == nil || errors.Is(err, ErrOldKitty) {
		t.Fatalf("unparsable version: %v", err)
	}
	t.Setenv("SLANGC", broken)
	if err := Available(newKitty); !errors.Is(err, ErrNoSlangc) {
		t.Fatalf("broken slangc: %v", err)
	}
	t.Setenv("SLANGC", filepath.Join(dir, "nope"))
	if err := Available(newKitty); !errors.Is(err, ErrNoSlangc) {
		t.Fatalf("missing SLANGC: %v", err)
	}
	t.Setenv("SLANGC", "")
	t.Setenv("PATH", t.TempDir())
	if err := Available(newKitty); !errors.Is(err, ErrNoSlangc) {
		t.Fatalf("no slangc on PATH: %v", err)
	}
}

func TestProbe(t *testing.T) {
	dir := t.TempDir()
	fake(t, dir, "slangc", "2026.1", 0)
	t.Setenv("PATH", dir)
	t.Setenv("SLANGC", "")
	cases := []struct {
		out     string
		version [3]int
		perWin  bool
		old     bool
	}{
		{"kitty 0.42.2 created by Kovid Goyal", [3]int{0, 42, 2}, false, true},
		{"kitty 0.51.1 created by Kovid Goyal", [3]int{0, 51, 1}, false, false},
		{"kitty 0.51.2 created by Kovid Goyal", [3]int{0, 51, 2}, true, false},
		{"kitty 0.52.0 created by Kovid Goyal", [3]int{0, 52, 0}, true, false},
		{"kitty 1.0.0 created by Kovid Goyal", [3]int{1, 0, 0}, true, false},
	}
	for i, tc := range cases {
		k, err := Probe(fake(t, dir, "kitty"+string(rune('a'+i)), tc.out, 0))
		if tc.old != errors.Is(err, ErrOldKitty) || (!tc.old && err != nil) {
			t.Errorf("%s: %v", tc.out, err)
		}
		if k.Version != tc.version || k.PersistPerWindow() != tc.perWin {
			t.Errorf("%s: got %v per window %v", tc.out, k.Version, k.PersistPerWindow())
		}
	}
}

func TestSplitShell(t *testing.T) {
	cases := map[string][]string{
		"":                          nil,
		"slangc":                    {"slangc"},
		"  /opt/slangc  -v ":        {"/opt/slangc", "-v"},
		`"/my dir/slangc" -x`:       {"/my dir/slangc", "-x"},
		`'/my dir/slangc'`:          {"/my dir/slangc"},
		`/my\ dir/slangc`:           {"/my dir/slangc"},
		`a"b c"d`:                   {"ab cd"},
		`'it''s'`:                   {"its"},
		`env FOO=1 /usr/bin/slangc`: {"env", "FOO=1", "/usr/bin/slangc"},
	}
	for in, want := range cases {
		if got := splitShell(in); !reflect.DeepEqual(got, want) {
			t.Errorf("splitShell(%q) = %q, want %q", in, got, want)
		}
	}
}
