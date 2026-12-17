// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"bytes"
	"strings"
	"testing"
)

func TestTopLevelHelpListsCommandsAndGlobalFlags(t *testing.T) {
	var stdout, stderr bytes.Buffer
	New().WithProgramName("test").Run([]string{"-help"}, &stdout, &stderr)
	help := stderr.String()
	for _, c := range commands {
		if !strings.Contains(help, "  "+c.name+" ") || !strings.Contains(help, c.summary) {
			t.Errorf("top-level help does not list %q with its summary:\n%s", c.name, help)
		}
	}
	for _, want := range []string{"usage: test [global flags] <run|collect|evaluate|serve|version> [flags]", "-verbose", "test <command> -help"} {
		if !strings.Contains(help, want) {
			t.Errorf("top-level help does not contain %q:\n%s", want, help)
		}
	}
}

// Every command that help lists is one dispatch runs, and its -help shows that
// command's own flags.
func TestEveryListedCommandDispatches(t *testing.T) {
	for _, c := range commands {
		t.Run(c.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			New().WithProgramName("test").Run([]string{c.name, "-help"}, &stdout, &stderr)
			if strings.Contains(stderr.String(), "unknown command") {
				t.Fatalf("%s is listed but not dispatched:\n%s", c.name, stderr.String())
			}
			if want := "Usage of test " + c.name + ":"; !strings.Contains(stderr.String(), want) {
				t.Errorf("%s -help does not show %q:\n%s", c.name, want, stderr.String())
			}
		})
	}
}

func TestNoCommandShowsTopLevelHelp(t *testing.T) {
	var stdout, stderr, help bytes.Buffer
	if code := New().WithProgramName("test").Run(nil, &stdout, &stderr); code != exitError {
		t.Fatalf("Run() = %d, want %d", code, exitError)
	}
	New().WithProgramName("test").Run([]string{"-help"}, &stdout, &help)
	if stderr.String() != help.String() {
		t.Errorf("no-command output differs from -help:\n%s\nwant:\n%s", stderr.String(), help.String())
	}
}

func TestUnknownCommandShowsUsage(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := New().WithProgramName("test").Run([]string{"bogus"}, &stdout, &stderr); code != exitError {
		t.Fatalf("Run(bogus) = %d, want %d", code, exitError)
	}
	if !strings.Contains(stderr.String(), `unknown command "bogus"`) || !strings.Contains(stderr.String(), "<run|collect|evaluate|serve|version>") {
		t.Errorf("unknown command output = %q", stderr.String())
	}
}
