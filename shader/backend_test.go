package shader

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFindKittySlangcLinuxPackageLayout(t *testing.T) {
	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	libDir := filepath.Join(root, "lib", "kitty")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}
	kittyBin := filepath.Join(binDir, "kitty")
	slangcBin := filepath.Join(libDir, "kitty-slangc")
	if err := os.WriteFile(kittyBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(slangcBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// also verify symlinked wrapper in another bin dir resolves back to lib/kitty/kitty-slangc
	linkDir := t.TempDir()
	link := filepath.Join(linkDir, "kitty-master")
	if err := os.Symlink(kittyBin, link); err != nil {
		t.Fatal(err)
	}
	if got := findKittySlangc(link); got != slangcBin {
		t.Fatalf("findKittySlangc(%q) = %q, want %q", link, got, slangcBin)
	}
}

func TestKittyServerVersionFastPath(t *testing.T) {
	dir := t.TempDir()
	fake := filepath.Join(dir, "kitty-slangc")
	script := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo v2026.99.0; exit 0; fi\nexit 1\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	k := &kittyServerCompiler{exe: fake}
	ver, err := k.version()
	if err != nil {
		t.Fatalf("version() error: %v", err)
	}
	if ver != "v2026.99.0" {
		t.Fatalf("version() = %q, want v2026.99.0", ver)
	}
	if k.proc != nil {
		t.Fatal("version() spawned a server process despite --version succeeding")
	}
}
