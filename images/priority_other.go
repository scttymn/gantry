//go:build !linux

package images

import "os/exec"

func startLowered(cmd *exec.Cmd) error { return cmd.Start() }
