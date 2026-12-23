//go:build !windows

package model

import "os/exec"

func hideWindow(cmd *exec.Cmd) {}
