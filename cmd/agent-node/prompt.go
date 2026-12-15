package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/term"
)

// setupPrompter reads setup input from a TTY without echoing secrets, or from
// piped stdin for non-interactive tests/automation. Secrets are returned only
// in memory and never logged.
type setupPrompter struct {
	in          *bufio.Reader
	stdin       *os.File
	stdout      io.Writer
	stderr      io.Writer
	interactive bool
}

func newSetupPrompter(stdin *os.File, stdout, stderr io.Writer) *setupPrompter {
	if stdin == nil {
		stdin = os.Stdin
	}
	return &setupPrompter{
		in:          bufio.NewReader(stdin),
		stdin:       stdin,
		stdout:      stdout,
		stderr:      stderr,
		interactive: term.IsTerminal(int(stdin.Fd())),
	}
}

func (p *setupPrompter) readLineVisible(prompt string) (string, error) {
	if prompt != "" {
		if p.interactive {
			fmt.Fprint(p.stderr, prompt)
		}
	}
	line, err := p.in.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	line = strings.TrimRight(line, "\r\n")
	if line == "" && errors.Is(err, io.EOF) {
		return "", errors.New("unexpected end of input")
	}
	return line, nil
}

func (p *setupPrompter) readPassword(prompt string) (string, error) {
	if p.interactive {
		fmt.Fprint(p.stderr, prompt)
		raw, err := term.ReadPassword(int(p.stdin.Fd()))
		fmt.Fprintln(p.stderr)
		if err != nil {
			return "", err
		}
		pw := strings.TrimRight(string(raw), "\r\n")
		for i := range raw {
			raw[i] = 0
		}
		if pw == "" {
			return "", errors.New("password must not be empty")
		}
		return pw, nil
	}
	line, err := p.in.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	line = strings.TrimRight(line, "\r\n")
	if line == "" && errors.Is(err, io.EOF) {
		return "", errors.New("unexpected end of input while reading password")
	}
	if line == "" {
		return "", errors.New("password must not be empty")
	}
	return line, nil
}

// selectWorkspace picks a workspace interactively when more than one exists.
// Non-interactive runs require an explicit --workspace.
func (p *setupPrompter) selectWorkspace(options []workspaceOption) (workspaceOption, error) {
	if len(options) == 0 {
		return workspaceOption{}, errors.New("no accessible workspaces; create one in the Hub first")
	}
	if len(options) == 1 {
		return options[0], nil
	}
	if !p.interactive {
		var lines []string
		for _, opt := range options {
			lines = append(lines, fmt.Sprintf("%s (%s)", opt.ID, opt.Name))
		}
		return workspaceOption{}, fmt.Errorf("multiple workspaces available; pass --workspace <UUID>: %s", strings.Join(lines, ", "))
	}
	fmt.Fprintln(p.stderr, "Select a workspace:")
	for i, opt := range options {
		fmt.Fprintf(p.stderr, "  %d) %s  %s\n", i+1, opt.ID, opt.Name)
	}
	for {
		line, err := p.readLineVisible("Workspace number or UUID: ")
		if err != nil {
			return workspaceOption{}, err
		}
		line = strings.TrimSpace(line)
		for i, opt := range options {
			if line == fmt.Sprintf("%d", i+1) || strings.EqualFold(line, opt.ID) {
				return opt, nil
			}
		}
		fmt.Fprintf(p.stderr, "invalid selection %q; choose 1-%d or a workspace UUID\n", line, len(options))
	}
}
