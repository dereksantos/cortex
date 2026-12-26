//go:build windows

package main

import "os/exec"

// killTree leaves the default: Windows has no process groups to signal, and
// WaitDelay still bounds the wait.
func killTree(*exec.Cmd) {}
