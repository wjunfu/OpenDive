package command

import (
	"strings"
	"testing"
)

func TestNeedsShellConfirmation(t *testing.T) {
	risky := []string{
		"rm -rf /tmp/test",
		"Remove-Item -Path C:\\Users\\foo\\Docs -Recurse -Force",
		"del /s /q C:\\temp\\*",
		"format D:",
		"reg delete HKCU\\Software\\Test /f",
		"shutdown /s /t 0",
		"Get-Content .env",
		"type C:\\Users\\me\\.ssh\\id_rsa",
		"cat secrets.json",
	}
	for _, cmd := range risky {
		ok, reason := NeedsShellConfirmation(cmd)
		if !ok || reason == "" {
			t.Fatalf("expected confirmation for %q, got ok=%v reason=%q", cmd, ok, reason)
		}
	}

	benign := []string{
		"Get-Date",
		"Get-ChildItem",
		"git status",
		"echo hello world",
		"python --version",
	}
	for _, cmd := range benign {
		ok, reason := NeedsShellConfirmation(cmd)
		if ok {
			t.Fatalf("did not expect confirmation for benign %q, got reason=%q", cmd, reason)
		}
	}
}

func TestShellDeclinedConfirmationDoesNotRun(t *testing.T) {
	var lines []string
	confirmedCalled := false
	env := &Env{
		Line: func(s string) { lines = append(lines, s) },
		ConfirmShell: func(script, reason string) bool {
			confirmedCalled = true
			return false
		},
	}
	err := sh(Cmd{Verb: "sh", Text: "Remove-Item C:\\temp -Recurse -Force"}, env)
	if err == nil {
		t.Fatal("expected error when user declines confirmation")
	}
	if !confirmedCalled {
		t.Fatal("expected ConfirmShell callback to be invoked")
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "sh cancelled:") {
		t.Fatalf("expected sh cancelled line, got %v", lines)
	}
}
