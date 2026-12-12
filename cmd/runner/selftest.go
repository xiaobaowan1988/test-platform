package main

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"test-platform/internal/selftest"
)

func selftestCmd() *cobra.Command {
	var asJSON, caps bool
	cmd := &cobra.Command{
		Use:   "selftest",
		Short: "Check that this build reaches the correct verdicts (no false pass / false fail), no external services needed",
		Long: `Runs a corpus of cases whose correct verdict is known against a built-in target service and
compares: assertion handling, retry, teardown guarantees, variables, parallel isolation, safety
guards. Exit code 1 if any verdict is wrong. Run it in CI after every build of the platform.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if caps {
				text, err := selftest.CapabilitiesText()
				fmt.Print(text)
				return err
			}
			out, err := selftest.Run(cmd.Context())
			if err != nil {
				return err
			}
			text, ok := selftest.Summary(out)
			if asJSON {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				_ = enc.Encode(out)
			} else {
				fmt.Print(text)
			}
			if !ok {
				return fmt.Errorf("selftest: the platform reached a wrong verdict")
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "machine-readable output")
	cmd.Flags().BoolVar(&caps, "capabilities", false, "print the capability matrix (what the platform can and cannot test) instead of running the checks")
	return cmd
}
