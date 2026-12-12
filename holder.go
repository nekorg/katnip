// Copyright (c) 2025 Harsh Sharma <harsh@codelif.in>
//
// Permission is hereby granted, free of charge, to any person obtaining a copy of
// this software and associated documentation files (the "Software"), to deal in
// the Software without restriction, including without limitation the rights to
// use, copy, modify, merge, publish, distribute, sublicense, and/or sell copies of
// the Software, and to permit persons to whom the Software is furnished to do so,
// subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in all
// copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY, FITNESS
// FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE AUTHORS OR
// COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER LIABILITY, WHETHER
// IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM, OUT OF OR IN
// CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE SOFTWARE.

package katnip

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"golang.org/x/sys/unix"
)

// Holder is the program kitty runs as a panel's process. It does nothing but
// keep the panel's terminal open, and it must announce that terminal once,
// by printing
//
//	ESC ] 1337 ; SetUserVar=katnip_tty=<base64 of the tty path> BEL
//
// to it. Open waits for the announcement, then opens the terminal itself.
// A holder should also ignore SIGINT, SIGQUIT and SIGTSTP: katnip puts the
// terminal in raw mode, but until it does, a stray ^C kills the panel.
type Holder struct {
	argv  []string
	name  string
	image []byte
}

// Command runs argv as the holder, unchanged.
func Command(argv ...string) Holder {
	return Holder{argv: clone(argv)}
}

// Executable installs image as a program called name and runs that as the
// holder, with the panel's tag as its only argument, so ps shows what it
// holds. The file goes to $XDG_RUNTIME_DIR/<name>/, then ~/.cache/<name>/,
// then an in-memory file; if none of them can execute it, [DefaultHolder]
// runs instead. image must be built for this machine.
func Executable(name string, image []byte) Holder {
	return Holder{name: name, image: image}
}

// DefaultHolder needs nothing but a POSIX shell, base64 and tail.
var DefaultHolder = Command("sh", "-c",
	`trap '' INT QUIT TSTP; printf '\033]1337;SetUserVar=katnip_tty=%s\007' "$(printf %s "$(tty)" | base64 | tr -d '\n')"; exec tail -f /dev/null`)

func clone(s []string) []string { return append([]string(nil), s...) }

// installed is a holder ready to launch. keep holds the in-memory file open,
// since its path dies with the descriptor.
type installed struct {
	argv []string
	exe  bool
	keep *os.File
}

func (i installed) command(tag string) []string {
	if i.exe {
		return append(clone(i.argv), tag)
	}
	return clone(i.argv)
}

func (h Holder) install() installed {
	if h.image == nil {
		if len(h.argv) == 0 {
			return installed{argv: DefaultHolder.argv}
		}
		return installed{argv: h.argv}
	}
	sum := sha256.Sum256(h.image)
	file := h.name + "-" + hex.EncodeToString(sum[:6])

	var dirs []string
	if d := os.Getenv("XDG_RUNTIME_DIR"); d != "" {
		dirs = append(dirs, filepath.Join(d, h.name))
	}
	if d, err := os.UserCacheDir(); err == nil {
		dirs = append(dirs, filepath.Join(d, h.name))
	}
	for _, d := range dirs {
		if p, err := installAt(d, file, h.image); err == nil {
			return installed{argv: []string{p}, exe: true}
		}
	}
	if f, err := memfdInstall(h.name, h.image); err == nil {
		p := "/proc/" + strconv.Itoa(os.Getpid()) + "/fd/" + strconv.Itoa(int(f.Fd()))
		return installed{argv: []string{p}, exe: true, keep: f}
	}
	return installed{argv: DefaultHolder.argv}
}

// installAt writes image to dir/file unless an identical file is already
// there, and refuses directories mounted noexec.
func installAt(dir, file string, image []byte) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return "", err
	}
	if st.Flags&unix.ST_NOEXEC != 0 {
		return "", fmt.Errorf("%s is mounted noexec", dir)
	}
	path := filepath.Join(dir, file)
	if have, err := os.ReadFile(path); err == nil && bytes.Equal(have, image) {
		if fi, err := os.Stat(path); err == nil && fi.Mode()&0o100 != 0 {
			return path, nil
		}
	}
	tmp, err := os.CreateTemp(dir, file+".*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(image); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Chmod(0o700); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return "", err
	}
	return path, nil
}

func memfdInstall(name string, image []byte) (*os.File, error) {
	fd, err := unix.MemfdCreate(name, unix.MFD_CLOEXEC|unix.MFD_EXEC)
	if err != nil {
		// kernels before 6.3 know no MFD_EXEC and make memfds executable anyway
		fd, err = unix.MemfdCreate(name, unix.MFD_CLOEXEC)
	}
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), name)
	if _, err := f.Write(image); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}
