//go:build !unix

package tools

import "os/exec"

// killGroup leaves the default: the context kills the command itself.
func killGroup(*exec.Cmd) {}
