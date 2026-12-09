package main

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"test-platform/internal/config"
	"test-platform/internal/dsl"
	"test-platform/internal/engine"
	"test-platform/internal/executor"
	"test-platform/internal/report"
)

func main() {
	if err := rootCmd().Execute(); err != nil {
		os.Exit(1)
	}
}

func rootCmd() *cobra.Command {
	root := &cobra.Command{Use: "runner", Short: "Lightweight automated test platform", SilenceUsage: true, SilenceErrors: false}
	root.AddCommand(runCmd(), validateCmd())
	return root
}

func runCmd() *cobra.Command {
	var envName, cfgPath, junit string
	cmd := &cobra.Command{
		Use:   "run [paths...]",
		Short: "Run test cases (files or directories; default ./testcases)",
		RunE: func(cmd *cobra.Command, args []string) error {
			env, err := config.Load(cfgPath, envName)
			if err != nil {
				return err
			}
			cases, err := loadCases(args)
			if err != nil {
				return err
			}

			reg := executor.NewRegistry()
			reg.Register(executor.NewMySQL(env))
			reg.Register(executor.NewRedis(env))
			reg.Register(executor.NewES(env))
			reg.Register(executor.NewHTTP(env))
			defer reg.Close()

			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
			defer stop()

			runner := engine.NewRunner(reg, envName, env.Vars)
			var reports []*report.CaseReport
			for _, tc := range cases {
				r := runner.RunCase(ctx, tc)
				report.PrintCase(os.Stdout, r)
				reports = append(reports, r)
			}
			report.PrintSummary(os.Stdout, reports)

			if junit != "" {
				if err := report.WriteJUnit(junit, reports); err != nil {
					return fmt.Errorf("write junit: %w", err)
				}
			}
			if report.Summarize(reports).Failed > 0 {
				os.Exit(1)
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&envName, "env", "e", "", "environment name from the config file (required)")
	cmd.Flags().StringVarP(&cfgPath, "config", "c", "configs/datasources.yaml", "datasource config file")
	cmd.Flags().StringVar(&junit, "junit", "", "write JUnit XML report to this path")
	_ = cmd.MarkFlagRequired("env")
	return cmd
}

func validateCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "validate [paths...]",
		Short: "Parse and validate test cases without running them",
		RunE: func(cmd *cobra.Command, args []string) error {
			cases, err := loadCases(args)
			if err != nil {
				return err
			}
			fmt.Printf("OK: %d test case(s) valid\n", len(cases))
			return nil
		},
	}
}

// loadCases expands files/directories into parsed, validated cases.
func loadCases(paths []string) ([]*dsl.TestCase, error) {
	if len(paths) == 0 {
		paths = []string{"testcases"}
	}
	var files []string
	for _, p := range paths {
		info, err := os.Stat(p)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			files = append(files, p)
			continue
		}
		err = filepath.WalkDir(p, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			ext := strings.ToLower(filepath.Ext(path))
			if !d.IsDir() && (ext == ".yaml" || ext == ".yml") {
				files = append(files, path)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	sort.Strings(files)
	var cases []*dsl.TestCase
	var bad []string
	for _, f := range files {
		tc, err := dsl.Load(f)
		if err != nil {
			bad = append(bad, err.Error())
			continue
		}
		cases = append(cases, tc)
	}
	if len(bad) > 0 {
		return nil, fmt.Errorf("invalid test case(s):\n  %s", strings.Join(bad, "\n  "))
	}
	if len(cases) == 0 {
		return nil, fmt.Errorf("no test cases found in %v", paths)
	}
	return cases, nil
}
