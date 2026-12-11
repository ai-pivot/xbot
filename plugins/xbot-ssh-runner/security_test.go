package main

import (
	"strings"
	"testing"
)

func TestBuildSSHArgv_RejectsNonSSHAndDangerousOptions(t *testing.T) {
	badCommands := []string{
		"bash -c id",
		"/bin/sh -c id",
		"ssh -o ProxyCommand=id user@host",
		"ssh -oProxyCommand=id user@host",
		"ssh -o LocalCommand=id user@host",
		"ssh -o PermitLocalCommand=yes user@host",
		"ssh -o proxycommand=/bin/sh user@host",
	}
	for _, cmd := range badCommands {
		if _, err := buildSSHArgv(cmd, "echo hi"); err == nil {
			t.Errorf("buildSSHArgv(%q) should have been rejected", cmd)
		}
	}

	// Valid ssh commands (including /usr/bin/ssh) must succeed
	for _, okCmd := range []string{
		"ssh user@host -p 2222",
		"/usr/bin/ssh -i ~/.ssh/id_ed25519 user@host",
	} {
		if _, err := buildSSHArgv(okCmd, "echo hi"); err != nil {
			t.Errorf("buildSSHArgv(%q) unexpectedly failed: %v", okCmd, err)
		}
	}
}

func TestBuildRemoteScript_ShellQuotesInjectedConnectCmd(t *testing.T) {
	spec := tunnelSpec()
	spec.ConnectCmd = "--server ws://xbot.example:8082/ws --token s3cr3t --name m1;id;$(whoami)"
	s := &supervisor{spec: spec}
	_, script, err := s.buildPipeCommand()
	if err != nil {
		t.Fatalf("buildPipeCommand: %v", err)
	}
	if !strings.Contains(script, `'m1;id;$(whoami)'`) {
		t.Fatalf("expected injected connect_cmd arg to be single-quoted, got:\n%s", script)
	}
}
