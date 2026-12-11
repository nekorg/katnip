// Copyright (c) 2025 Nekorg All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.
//
// SPDX-License-Identifier: bsd

package shader

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

type compiler interface {
	version() (string, error)
	compile(stdin []byte, workDir string, args ...string) (string, error)
	close()
}

// selectCompiler picks kitty-slangc server, then in-process libslang, then slangc cli.
// explicit SLANGC overrides skip library/server shortcuts so custom wrappers still run.
func selectCompiler(kittyCmd string, slangcCmd []string) compiler {
	if os.Getenv("SLANGC") == "" {
		if srv := findKittySlangc(kittyCmd); srv != "" {
			return &kittyServerCompiler{exe: srv}
		}
		if lib := openLibSlang(slangcCmd[0]); lib != nil {
			return lib
		}
	}
	return &cliCompiler{cmd: slangcCmd}
}

func findKittySlangc(kittyCmd string) string {
	if kittyCmd == "" {
		kittyCmd = "kitty"
	}
	p, err := exec.LookPath(kittyCmd)
	if err != nil {
		return ""
	}
	if real, err := filepath.EvalSymlinks(p); err == nil {
		p = real
	}
	binDir := filepath.Dir(p)
	candidates := []string{
		filepath.Join(binDir, "kitty-slangc"),
		filepath.Join(binDir, "..", "lib", "kitty", "kitty-slangc"),
		filepath.Join(binDir, "..", "lib64", "kitty", "kitty-slangc"),
		filepath.Join(binDir, "..", "lib", "kitty", "kitty", "launcher", "kitty-slangc"),
		filepath.Join(binDir, "..", "lib64", "kitty", "kitty", "launcher", "kitty-slangc"),
		filepath.Join(binDir, "..", "libexec", "kitty", "kitty-slangc"),
	}
	for _, c := range candidates {
		if fi, err := os.Stat(c); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return c
		}
	}
	return ""
}

// cliCompiler shells out to slangc per invocation.
type cliCompiler struct {
	cmd []string
}

func (c *cliCompiler) version() (string, error) {
	out, err := c.compile(nil, "", "-version")
	return strings.TrimSpace(out), err
}

func (c *cliCompiler) compile(stdin []byte, _ string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), checkTimeout)
	defer cancel()
	full := make([]string, 0, len(c.cmd)-1+len(args))
	full = append(full, c.cmd[1:]...)
	full = append(full, args...)
	cmd := exec.CommandContext(ctx, c.cmd[0], full...)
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

func (c *cliCompiler) close() {}

// kittyServerCompiler speaks kitty-slangc --server protocol (kitty 1.0+).
type kittyServerCompiler struct {
	exe string

	mu      sync.Mutex
	proc    *exec.Cmd
	stdin   io.WriteCloser
	stdout  io.ReadCloser
	ver     string
}

const (
	slangOpCompile    uint32 = 1
	slangFlagExiting  uint32 = 1
)

func (k *kittyServerCompiler) ensureLocked() error {
	if k.proc != nil {
		return nil
	}
	cmd := exec.Command(k.exe, "--server")
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		in.Close()
		out.Close()
		return err
	}
	status, flags, sout, serr, err := readServerResponse(out)
	if err != nil || status != 0 || flags&slangFlagExiting != 0 {
		in.Close()
		out.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if err != nil {
			return fmt.Errorf("kitty-slangc handshake: %w", err)
		}
		return fmt.Errorf("kitty-slangc handshake failed (%d): %s", status, strings.TrimSpace(string(serr)))
	}
	k.proc = cmd
	k.stdin = in
	k.stdout = out
	k.ver = strings.TrimSpace(string(sout))
	return nil
}

func (k *kittyServerCompiler) dropLocked() {
	if k.stdin != nil {
		_ = k.stdin.Close()
		k.stdin = nil
	}
	if k.stdout != nil {
		_ = k.stdout.Close()
		k.stdout = nil
	}
	if k.proc != nil {
		_ = k.proc.Wait()
		k.proc = nil
	}
}

func (k *kittyServerCompiler) version() (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.ver != "" {
		return k.ver, nil
	}
	// fast path without spawning a global slang session
	if k.proc == nil {
		ctx, cancel := context.WithTimeout(context.Background(), checkTimeout)
		out, err := exec.CommandContext(ctx, k.exe, "--version").Output()
		cancel()
		if err == nil {
			if v := strings.TrimSpace(string(out)); v != "" {
				k.ver = v
				return k.ver, nil
			}
		}
	}
	if err := k.ensureLocked(); err != nil {
		return "", err
	}
	return k.ver, nil
}

func (k *kittyServerCompiler) compile(stdin []byte, workDir string, args ...string) (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if err := k.ensureLocked(); err != nil {
		return "", err
	}
	if workDir == "" {
		workDir, _ = os.Getwd()
	}
	var req bytes.Buffer
	putU32(&req, slangOpCompile)
	putBytes(&req, []byte(workDir))
	putBytes(&req, stdin)
	putU32(&req, uint32(len(args)))
	for _, a := range args {
		putBytes(&req, []byte(a))
	}
	if _, err := k.stdin.Write(req.Bytes()); err != nil {
		k.dropLocked()
		return "", err
	}
	status, flags, sout, serr, err := readServerResponse(k.stdout)
	if err != nil {
		k.dropLocked()
		return "", err
	}
	if flags&slangFlagExiting != 0 {
		k.dropLocked()
	}
	if status != 0 {
		msg := strings.TrimSpace(string(serr))
		if msg == "" {
			msg = strings.TrimSpace(string(sout))
		}
		if msg == "" {
			msg = fmt.Sprintf("kitty-slangc exited with status %d", status)
		}
		return "", errors.New(msg)
	}
	return string(sout), nil
}

func (k *kittyServerCompiler) close() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.dropLocked()
}

func putU32(b *bytes.Buffer, v uint32) {
	var buf [4]byte
	binary.LittleEndian.PutUint32(buf[:], v)
	b.Write(buf[:])
}

func putBytes(b *bytes.Buffer, data []byte) {
	putU32(b, uint32(len(data)))
	b.Write(data)
}

func readServerResponse(r io.Reader) (status int32, flags uint32, out, errOut []byte, err error) {
	var hdr [8]byte
	if _, err = io.ReadFull(r, hdr[:]); err != nil {
		return 0, 0, nil, nil, err
	}
	status = int32(binary.LittleEndian.Uint32(hdr[0:4]))
	flags = binary.LittleEndian.Uint32(hdr[4:8])
	out, err = readLenBytes(r)
	if err != nil {
		return 0, 0, nil, nil, err
	}
	errOut, err = readLenBytes(r)
	if err != nil {
		return 0, 0, nil, nil, err
	}
	return status, flags, out, errOut, nil
}

func readLenBytes(r io.Reader) ([]byte, error) {
	var sz [4]byte
	if _, err := io.ReadFull(r, sz[:]); err != nil {
		return nil, err
	}
	n := binary.LittleEndian.Uint32(sz[:])
	if n == 0 {
		return nil, nil
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}
