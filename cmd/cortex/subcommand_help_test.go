// subcommand_help_test.go — `cortex <subcommand> --help` / `-h` must print that
// subcommand's usage and exit 0, without running the subcommand (issue #263).
// Builds the real binary so the test exercises main()'s dispatch.
package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSubcommandHelpFlag(t *testing.T) {
	bin := filepath.Join(t.TempDir(), exeName("cortex"))
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build cortex: %v\n%s", err, out)
	}

	cases := []struct {
		sub  string
		want string
	}{
		{"turn", "cortex turn"},
		{"study", "cortex study"},
		{"learn", "cortex learn"},
		{"scan", "cortex scan"},
		{"model", "cortex model"},
	}
	for _, tc := range cases {
		for _, flag := range []string{"--help", "-h"} {
			tc, flag := tc, flag
			t.Run(tc.sub+" "+flag, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				home := t.TempDir()
				cmd := exec.CommandContext(ctx, bin, tc.sub, flag)
				cmd.Env = append(os.Environ(), "HOME="+home, "USERPROFILE="+home, "NO_COLOR=1")
				// Scratch CWD so a subcommand that wrongly runs cannot write .cortex/ here.
				cmd.Dir = t.TempDir()
				var stdout, stderr strings.Builder
				cmd.Stdout = &stdout
				cmd.Stderr = &stderr
				err := cmd.Run()
				if err != nil {
					t.Errorf("cortex %s %s exited non-zero: %v\nstderr:\n%s",
						tc.sub, flag, err, stderr.String())
				}
				if !strings.HasPrefix(stdout.String(), tc.want) {
					t.Errorf("cortex %s %s: stdout does not show the %s usage line; got:\n%s",
						tc.sub, flag, tc.sub, stdout.String())
				}
				if strings.Contains(stdout.String(), "Usage:") {
					t.Errorf("cortex %s %s: printed the whole usage, not the subcommand's:\n%s",
						tc.sub, flag, stdout.String())
				}
			})
		}
	}
}
