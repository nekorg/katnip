// Copyright (c) 2025 Nekorg All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.
//
// SPDX-License-Identifier: bsd

package shader

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
)

const kittyPrewarmScript = `import sys
from kitty.shaders import slang
pipeline = slang.parse_pipeline(sys.argv[1])
if hasattr(slang, 'build_custom_shader_pipeline_glsl'):
    slang.build_custom_shader_pipeline_glsl(pipeline)
else:
    from kitty.constants import shaders_dir
    import os
    for t in sorted(os.listdir(shaders_dir)):
        if os.path.isfile(os.path.join(shaders_dir, t, 'graphics.json')):
            slang.build_custom_shader_pipeline(pipeline, slang.ShaderTarget.parse(t))
`

// PrewarmKitty builds kitty's custom shader cache for pipelinePath so a live
// load-config or next kitty start hits cache instead of compiling synchronously.
func PrewarmKitty(kittyCmd, pipelinePath string) error {
	if kittyCmd == "" {
		kittyCmd = "kitty"
	}
	ctx, cancel := context.WithTimeout(context.Background(), checkTimeout)
	defer cancel()
	var errb bytes.Buffer
	cmd := exec.CommandContext(ctx, kittyCmd, "+runpy", kittyPrewarmScript, pipelinePath)
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(errb.String()); msg != "" {
			return fmt.Errorf("shader: prewarming kitty cache: %v: %s", err, msg)
		}
		return fmt.Errorf("shader: prewarming kitty cache: %w", err)
	}
	return nil
}
