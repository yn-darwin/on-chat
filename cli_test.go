package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestRootHelp(t *testing.T) {
	for _, command := range []string{"help", "-h", "-help", "--help"} {
		t.Run(command, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := runCLI([]string{command}, &stdout, &stderr)
			if code != 0 {
				t.Fatalf("exit code = %d, want 0", code)
			}
			if stderr.Len() != 0 {
				t.Fatalf("stderr = %q, want empty", stderr.String())
			}
			help := stdout.String()
			if !strings.Contains(help, "onchat serve") || !strings.Contains(help, "onchat admin") {
				t.Fatalf("help output missing commands: %q", help)
			}
		})
	}
}

func TestUnknownCommandPrintsUsageToStderr(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := runCLI([]string{"not-a-command"}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout = %q, want empty", stdout.String())
	}
	if !strings.Contains(stderr.String(), "用法:") {
		t.Fatalf("stderr = %q, want usage", stderr.String())
	}
}
