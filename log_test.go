package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestFileLoggerWithUnavailableStdout(t *testing.T) {
	const env = "HESTIA_TEST_GUI_LOG_DIR"
	if dir := os.Getenv(env); dir != "" {
		os.Stdout = nil
		newRotatingLogger(dir).Print("playback diagnostics test")
		os.Exit(0)
	}

	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestFileLoggerWithUnavailableStdout$")
	cmd.Env = append(os.Environ(), env+"="+dir)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("logger subprocess: %v, output = %s", err, output)
	}
	data, err := os.ReadFile(filepath.Join(dir, "logs", "hestia.log"))
	if err != nil || !strings.Contains(string(data), "playback diagnostics test") {
		t.Fatalf("file log = %q, err = %v", data, err)
	}
}
