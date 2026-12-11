// Copyright (c) 2025 Nekorg All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.
//
// SPDX-License-Identifier: bsd

//go:build linux || darwin

package shader

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/ebitengine/purego"
)

// libSlangCompiler calls libslang-compiler.so directly via purego, reusing one
// global session across compiles instead of paying ~330ms per slangc spawn.
type libSlangCompiler struct {
	mu      sync.Mutex
	session uintptr

	getBuildTag func() string
	createSess  func(uintptr) uintptr
	createReq   func(uintptr) uintptr
	destroyReq  func(uintptr)
	setCLIMode  func(uintptr)
	processArgs func(uintptr, **byte, int32) int32
	compileReq  func(uintptr) int32
	getDiag     func(uintptr) string
}

var (
	libSlangOnce sync.Once
	libSlangInst *libSlangCompiler
)

func openLibSlang(slangcBin string) compiler {
	libSlangOnce.Do(func() {
		libSlangInst = loadLibSlang(slangcBin)
	})
	if libSlangInst == nil {
		return nil
	}
	return libSlangInst
}

func loadLibSlang(slangcBin string) *libSlangCompiler {
	var names []string
	if runtime.GOOS == "darwin" {
		names = []string{"libslang-compiler.dylib", "libslang.dylib"}
	} else {
		names = []string{"libslang-compiler.so"}
	}
	var candidates []string
	if p, err := exec.LookPath(slangcBin); err == nil {
		if real, err := filepath.EvalSymlinks(p); err == nil {
			p = real
		}
		libDir := filepath.Join(filepath.Dir(p), "..", "lib")
		for _, n := range names {
			candidates = append(candidates, filepath.Join(libDir, n))
		}
	}
	candidates = append(candidates, names...)

	var handle uintptr
	for _, cand := range candidates {
		h, err := purego.Dlopen(cand, purego.RTLD_NOW|purego.RTLD_LOCAL)
		if err == nil && h != 0 {
			handle = h
			break
		}
	}
	if handle == 0 {
		return nil
	}

	// verify every required symbol before using the library
	const cliModeSym = "_Z28spSetCommandLineCompilerModePN5slang15ICompileRequestE"
	required := []string{
		"spGetBuildTagString",
		"spCreateSession",
		"spCreateCompileRequest",
		"spDestroyCompileRequest",
		"spProcessCommandLineArguments",
		"spCompile",
		"spGetDiagnosticOutput",
		cliModeSym,
	}
	for _, sym := range required {
		if _, err := purego.Dlsym(handle, sym); err != nil {
			return nil
		}
	}

	c := &libSlangCompiler{}
	purego.RegisterLibFunc(&c.getBuildTag, handle, "spGetBuildTagString")
	purego.RegisterLibFunc(&c.createSess, handle, "spCreateSession")
	purego.RegisterLibFunc(&c.createReq, handle, "spCreateCompileRequest")
	purego.RegisterLibFunc(&c.destroyReq, handle, "spDestroyCompileRequest")
	purego.RegisterLibFunc(&c.setCLIMode, handle, cliModeSym)
	purego.RegisterLibFunc(&c.processArgs, handle, "spProcessCommandLineArguments")
	purego.RegisterLibFunc(&c.compileReq, handle, "spCompile")
	purego.RegisterLibFunc(&c.getDiag, handle, "spGetDiagnosticOutput")
	return c
}

func (c *libSlangCompiler) version() (string, error) {
	v := strings.TrimSpace(c.getBuildTag())
	if v == "" {
		return "", errors.New("libslang: empty build tag")
	}
	return v, nil
}

func (c *libSlangCompiler) compile(stdin []byte, workDir string, args ...string) (string, error) {
	// replace stdin ("--", "-") with a temp file so we never touch process fd 0
	var tmpPath string
	if stdin != nil {
		dir := workDir
		if dir == "" {
			dir = os.TempDir()
		}
		f, err := os.CreateTemp(dir, ".slang-in-*.slang")
		if err != nil {
			return "", err
		}
		tmpPath = f.Name()
		defer os.Remove(tmpPath)
		if _, err := f.Write(stdin); err != nil {
			f.Close()
			return "", err
		}
		if err := f.Close(); err != nil {
			return "", err
		}
		replaced := make([]string, 0, len(args))
		for i := 0; i < len(args); i++ {
			if args[i] == "--" && i+1 < len(args) && args[i+1] == "-" {
				replaced = append(replaced, tmpPath)
				i++
				continue
			}
			if args[i] == "-" && i == len(args)-1 {
				replaced = append(replaced, tmpPath)
				continue
			}
			replaced = append(replaced, args[i])
		}
		args = replaced
	}

	bufs := make([][]byte, len(args))
	ptrs := make([]*byte, len(args))
	for i, a := range args {
		b := make([]byte, len(a)+1)
		copy(b, a)
		bufs[i] = b
		ptrs[i] = &b[0]
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.session == 0 {
		c.session = c.createSess(0)
		if c.session == 0 {
			return "", errors.New("libslang: spCreateSession failed")
		}
	}
	req := c.createReq(c.session)
	if req == 0 {
		return "", errors.New("libslang: spCreateCompileRequest failed")
	}
	defer c.destroyReq(req)

	c.setCLIMode(req)
	var argv **byte
	if len(ptrs) > 0 {
		argv = &ptrs[0]
	}
	rc := c.processArgs(req, argv, int32(len(ptrs)))
	if rc >= 0 {
		rc = c.compileReq(req)
	}
	runtime.KeepAlive(bufs)
	runtime.KeepAlive(ptrs)

	diag := strings.TrimSpace(c.getDiag(req))
	if rc < 0 {
		if diag != "" {
			return "", errors.New(diag)
		}
		return "", fmt.Errorf("libslang compile failed (%d)", rc)
	}
	return diag, nil
}

// process-wide singleton stays warm across Checker instances until exit.
func (c *libSlangCompiler) close() {}
