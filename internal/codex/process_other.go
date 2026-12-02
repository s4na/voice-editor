//go:build !linux && !darwin

package codex

import "os/exec"

func configureProcess(cmd *exec.Cmd) {}
