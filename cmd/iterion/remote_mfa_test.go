package main

import (
	"bytes"
	"github.com/iterion-cloud/iterion/pkg/cli"
	"strings"
	"testing"
)

func TestRemoteMFAPrompt(t *testing.T) {
	out := new(bytes.Buffer)
	answers := []string{"2", "example-code"}
	term := &mfaTerminal{printer: &cli.Printer{W: out}, read: func() (string, error) {
		answer := answers[0]
		answers = answers[1:]
		return answer, nil
	}}
	index, code, err := term.respond([]cli.MFAFactor{{ID: "first", Kind: "totp"}, {ID: "second", Kind: "recovery"}})
	if err != nil || index != 1 || code != "example-code" || !strings.Contains(out.String(), "Recovery code") || strings.Contains(out.String(), code) {
		t.Error("recovery choice missing or input echoed")
	}
	for _, cmd := range []string{"enroll", "recovery"} {
		sub, _, err := remoteCmd.Find([]string{"mfa", cmd})
		if err != nil || sub.Name() != cmd || sub.Flags().Lookup("code") != nil || sub.Flags().Lookup("password") != nil {
			t.Error("unexpected MFA command or secret input flag")
		}
	}
}

func TestRemoteMFAPromptForLinkedIdentity(t *testing.T) {
	var out bytes.Buffer
	term := &mfaTerminal{printer: &cli.Printer{W: &out}, read: func() (string, error) {
		t.Fatal("linked identity unexpectedly prompted for a code")
		return "", nil
	}}
	choice, code, err := term.respond([]cli.MFAFactor{{Kind: "link", ID: "fixture"}})
	if choice != 0 || code != "" || err != nil || !strings.Contains(out.String(), "browser") {
		t.Fatal("missing browser confirmation prompt")
	}
}
