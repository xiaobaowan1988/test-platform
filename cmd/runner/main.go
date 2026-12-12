package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"test-platform/internal/report"
	"test-platform/internal/server"
	"test-platform/internal/suite"
)

func main() {
	if err := rootCmd().Execute(); err != nil {
		os.Exit(1)
	}
}

func rootCmd() *cobra.Command {
	root := &cobra.Command{Use: "runner", Short: "Lightweight automated test platform", SilenceUsage: true, SilenceErrors: false}
	root.AddCommand(runCmd(), validateCmd(), serverCmd(), generateCmd(), selftestCmd())
	return root
}

func runCmd() *cobra.Command {
	var o suite.Options
	var junit, jsonOut, htmlOut string
	var tags []string
	cmd := &cobra.Command{
		Use:   "run [paths...]",
		Short: "Run test cases (files or directories; default ./testcases)",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
			defer stop()
			o.Paths, o.Tags = args, tags
			o.OnResult = func(r *report.CaseReport) { report.PrintCase(os.Stdout, r) }
			reports, err := suite.Run(ctx, o)
			if err != nil {
				return err
			}
			report.PrintSummary(os.Stdout, reports)
			if err := writeReports(reports, junit, jsonOut, htmlOut); err != nil {
				return err
			}
			if report.Summarize(reports).Failed > 0 {
				os.Exit(1)
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVarP(&o.Env, "env", "e", "", "environment name from the config file (required)")
	f.StringVarP(&o.ConfigPath, "config", "c", "configs/datasources.yaml", "datasource config file")
	f.IntVarP(&o.Jobs, "jobs", "j", 1, "number of cases to run in parallel")
	f.StringSliceVar(&tags, "tags", nil, "only run cases having any of these tags (comma separated)")
	f.StringVar(&junit, "junit", "", "write JUnit XML report to this path")
	f.StringVar(&jsonOut, "json", "", "write JSON report to this path")
	f.StringVar(&htmlOut, "html", "", "write HTML report to this path")
	_ = cmd.MarkFlagRequired("env")
	return cmd
}

func validateCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "validate [paths...]",
		Short: "Parse and validate test cases without running them",
		RunE: func(cmd *cobra.Command, args []string) error {
			cases, err := suite.LoadCases(args, nil)
			if err != nil {
				return err
			}
			fmt.Printf("OK: %d test case(s) valid\n", len(cases))
			return nil
		},
	}
}

func serverCmd() *cobra.Command {
	var cfg server.Config
	var token string
	cmd := &cobra.Command{
		Use:   "server",
		Short: "Run the control plane: HTTP API, scheduler, run history, alerts and Web UI",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg.Token = server.TokenFromEnv(token)
			srv, err := server.New(cfg)
			if err != nil {
				return err
			}
			defer srv.Close()
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			fmt.Printf("listening on %s (cases root: %s)\n", cfg.Addr, cfg.CasesRoot)
			return srv.Serve(ctx)
		},
	}
	f := cmd.Flags()
	f.StringVar(&cfg.Addr, "addr", "127.0.0.1:8080", "listen address (non-loopback requires a token)")
	f.StringVar(&token, "token", "", "API bearer token (or env TP_TOKEN)")
	f.StringVar(&cfg.DBPath, "db", "test-platform.db", "SQLite database file")
	f.StringVar(&cfg.CasesRoot, "cases", "testcases", "root directory of test cases; runs cannot leave it")
	f.StringVarP(&cfg.ConfigPath, "config", "c", "configs/datasources.yaml", "datasource config file")
	f.StringVar(&cfg.BaseURL, "base-url", "", "public URL of this server, used for links in alerts")
	f.IntVar(&cfg.MaxConcurrent, "max-concurrent", 2, "maximum simultaneous runs")
	return cmd
}

func writeReports(reports []*report.CaseReport, junit, jsonOut, htmlOut string) error {
	for path, w := range map[string]func(string, []*report.CaseReport) error{
		junit: report.WriteJUnit, jsonOut: report.WriteJSON, htmlOut: report.WriteHTML,
	} {
		if path != "" {
			if err := w(path, reports); err != nil {
				return fmt.Errorf("write report %s: %w", path, err)
			}
		}
	}
	return nil
}
