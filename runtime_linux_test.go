package main

import (
	"io"
	"os"
	"os/exec"
	"testing"
	"time"
)

// The pipe must close on plugin death even when the child outlives cmd.Wait.
func TestRuntimeDiesWithPlugin(t *testing.T) {
	if os.Getenv("GOY_TEST_RUNTIME_PARENT") == "1" {
		child := exec.Command("sleep", "5")
		child.ExtraFiles = []*os.File{os.NewFile(3, "marker")}
		if err := startRuntime(child); err != nil {
			t.Fatal(err)
		}
		os.Exit(0) // no cleanup, like a killed plugin
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	parent := exec.Command(os.Args[0], "-test.run=^TestRuntimeDiesWithPlugin$")
	parent.Env = append(os.Environ(), "GOY_TEST_RUNTIME_PARENT=1")
	parent.ExtraFiles = []*os.File{w}
	err = parent.Run()
	w.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := r.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("player survived plugin: %v", err)
	}
}
