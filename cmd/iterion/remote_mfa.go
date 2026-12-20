package main

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/cli"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

var remoteMFACmd = &cobra.Command{Use: "mfa", Short: "Manage second factors with a fresh interactive sign-in"}

func init() {
	remoteCmd.AddCommand(remoteMFACmd)
	for _, cmd := range []*cobra.Command{remoteMFAEnrollCmd, remoteMFARecoveryCmd} {
		cmd.Flags().String("email", "", "Account email address")
		_ = cmd.MarkFlagRequired("email")
		remoteMFACmd.AddCommand(cmd)
	}
}

// Both the prompt and the input must be terminals. A redirected stdout never
// receives a setup URI or recovery codes. No code is read from args or env.
type mfaTerminal struct {
	printer *cli.Printer
	read    func() (string, error)
}

func activeMFATerminal() (*mfaTerminal, error) {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) || !term.IsTerminal(int(os.Stderr.Fd())) {
		return nil, cli.ErrMFARequired
	}
	p := &cli.Printer{W: os.Stderr, Format: cli.OutputHuman}
	return &mfaTerminal{printer: p, read: func() (string, error) {
		data, err := term.ReadPassword(fd)
		defer clear(data)
		if err != nil {
			return "", err
		}
		if len(data) == 0 {
			return "", errors.New("sign-in cancelled")
		}
		return string(data), nil
	}}, nil
}

func confirmStepUp() error {
	t, err := activeMFATerminal()
	if err != nil || jsonOutput {
		return cli.ErrStepUp
	}
	t.printer.Line("Verified. Submit the same request now? Type yes to continue (hidden input).")
	confirmation, err := t.read()
	if err != nil || confirmation != "yes" {
		return errors.New("request cancelled")
	}
	return nil
}

func reauthenticateAct() (string, error) {
	terminal, err := activeMFATerminal()
	if err != nil {
		return "", err
	}
	terminal.printer.Line("The previous change may have committed. Enter the current password to check the same operation (hidden input).")
	return terminal.read()
}

func interactiveMFA(factors []cli.MFAFactor) (int, string, error) {
	t, err := activeMFATerminal()
	if err != nil {
		return 0, "", err
	}
	return t.respond(factors)
}

func (t *mfaTerminal) respond(factors []cli.MFAFactor) (int, string, error) {
	if len(factors) == 0 {
		return 0, "", cli.ErrMFARequired
	}
	choice := 0
	if len(factors) > 1 {
		for i, f := range factors {
			switch f.Kind {
			case "link":
				t.printer.Line("%d. Linked SSO identity", i+1)
			case "password":
				t.printer.Line("%d. Account password", i+1)
			case "recovery":
				t.printer.Line("%d. Recovery code", i+1)
			default:
				t.printer.Line("%d. Authenticator (%s)", i+1, f.ID)
			}
		}
		t.printer.Line("Choose a verification method by number (hidden input)")
		answer, err := t.read()
		if err != nil {
			return 0, "", err
		}
		n, err := strconv.Atoi(answer)
		if err != nil || n < 1 || n > len(factors) {
			return 0, "", errors.New("invalid verification choice")
		}
		choice = n - 1
	}
	if factors[choice].Kind == "link" {
		t.printer.Line("Confirm your linked identity in your browser.")
		return choice, "", nil
	}
	if factors[choice].Kind == "password" {
		t.printer.Line("Account password (hidden input)")
		password, err := t.read()
		return choice, password, err
	}
	if factors[choice].Kind == "recovery" {
		t.printer.Line("Recovery code (hidden input)")
	} else {
		t.printer.Line("Authenticator code (hidden input)")
	}
	code, err := t.read()
	return choice, strings.TrimSpace(code), err
}

func (t *mfaTerminal) confirm(uri string) (string, error) {
	t.printer.Line("Add this private URI to your authenticator. Keep it out of logs and screenshots.")
	t.printer.Line("%s", uri)
	t.printer.Line("Enter the six-digit code to confirm (hidden input)")
	return t.read()
}

func runRemoteMFA(cmd *cobra.Command, args []string) error {
	if jsonOutput {
		return cli.ErrMFARequired
	}
	terminal, err := activeMFATerminal()
	if err != nil {
		return err
	}
	email, err := cmd.Flags().GetString("email")
	if err != nil || strings.TrimSpace(email) == "" {
		return fmt.Errorf("--email is required")
	}
	client := cli.NewRemoteClientFor(cli.RemoteConfig{BaseURL: remoteLoginURL(args[0])})
	client.SetMFAResponder(terminal.respond)
	client.SetMFALinkOpener(browserOpener)
	client.SetMFAWarnings(terminal.printer)
	client.SetReauthentication(reauthenticateAct)
	client.SetStepUpConfirmation(confirmStepUp)
	terminal.printer.Line("Account password (hidden input)")
	password, err := terminal.read()
	if err != nil {
		return err
	}
	if cmd.Name() == "replay-removal" {
		id, err := client.ReplaySessionRemoval(cmd.Context(), email, password, args[2])
		if err != nil {
			return err
		}
		terminal.printer.Line("Session removal confirmed (act_id=%s).", id)
		return nil
	}
	var codes []string
	if cmd.Name() == "enroll" {
		codes, err = client.EnrollTOTP(cmd.Context(), email, password, terminal.confirm)
	} else {
		codes, err = client.RegenerateRecoveryCodes(cmd.Context(), email, password)
	}
	if err != nil {
		return err
	}
	if len(codes) > 0 {
		terminal.printer.Line("Save these one-time recovery codes somewhere safe. They will only be shown once.")
		for _, code := range codes {
			terminal.printer.Line("%s", code)
		}
	}
	terminal.printer.Line("MFA updated. Sign in again to continue.")
	return nil
}
