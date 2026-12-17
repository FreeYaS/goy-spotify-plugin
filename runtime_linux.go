package main

import (
	"os/exec"
	"runtime"
	"syscall"
)

// Linux sends Pdeathsig when the spawning thread exits, not just the process.
// Keep that thread for the plugin lifetime, including receiver restarts.
func init() {
	spawn := make(chan func())
	go func() {
		runtime.LockOSThread()
		for launch := range spawn {
			launch()
		}
	}()
	startRuntime = func(cmd *exec.Cmd) error {
		cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
		done := make(chan error, 1)
		spawn <- func() { done <- cmd.Start() }
		return <-done
	}
}
