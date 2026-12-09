package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"test-platform/internal/config"
	"test-platform/internal/generate"
	"test-platform/internal/report"
	"test-platform/internal/suite"
)

type genFlags struct {
	env, cfgPath, out, model               string
	gitRange, diffFile, gitlabMR, githubPR string
	title, description, mrID, examples     string
	maxCases, maxDiffKB, jobs              int
	dryRun, run, strict                    bool
	junit, jsonOut, htmlOut                string
	claudeBin                              string
	claudeTimeout                          time.Duration
	passEnv                                []string
}

func generateCmd() *cobra.Command {
	var f genFlags
	cmd := &cobra.Command{
		Use:   "generate",
		Short: "Generate test cases from a merge request / pull request diff using an LLM",
		Long: `Collects the MR diff and asks the local Claude Code CLI (` + "`claude -p`" + `, using your own
login; no API key or HTTP API is used by this program) for test cases in the platform
DSL. Only cases that pass the validator are kept: known datasources only, no unknown
hosts or secret variables, no destructive SQL/Redis/ES, teardown present.

Diff source (first match wins): --gitlab-mr URL / --github-pr URL (optional; read the MR
through the GitLab/GitHub REST API with GITLAB_TOKEN / GITHUB_TOKEN), --diff-file,
--git-range (e.g. origin/main...HEAD). With none of them the range is detected from a
GitLab MR pipeline / GitHub pull_request workflow, else it is your current branch
against origin/main (or origin/master, main, master).

The claude process runs in an empty temp directory with ALL tools disabled and only an
allowlist of environment variables, because the diff is untrusted input.
NOTE: the diff, MR title and description are sent to Claude by the CLI.`,
		RunE: func(cmd *cobra.Command, args []string) error { return runGenerate(cmd.Context(), &f) },
	}
	fl := cmd.Flags()
	fl.StringVarP(&f.env, "env", "e", "", "target environment (required)")
	fl.StringVarP(&f.cfgPath, "config", "c", "configs/datasources.yaml", "datasource config file")
	fl.StringVar(&f.out, "out", "testcases/generated", "directory for generated cases")
	fl.StringVar(&f.model, "model", "", "model passed to claude --model (default: the CLI's default)")
	fl.StringVar(&f.claudeBin, "claude-bin", "", "path of the claude executable (default $TP_CLAUDE_BIN or \"claude\" from PATH)")
	fl.DurationVar(&f.claudeTimeout, "claude-timeout", 5*time.Minute, "time limit for each claude call")
	fl.StringSliceVar(&f.passEnv, "pass-env", nil, "extra environment variable NAMES to pass to claude (auth/proxy), besides the built-in allowlist")
	fl.StringVar(&f.gitlabMR, "gitlab-mr", "", "GitLab merge request URL")
	fl.StringVar(&f.githubPR, "github-pr", "", "GitHub pull request URL")
	fl.StringVar(&f.diffFile, "diff-file", "", "read a unified diff from this file")
	fl.StringVar(&f.gitRange, "git-range", "", "local git range, e.g. origin/main...HEAD")
	fl.StringVar(&f.title, "title", "", "MR title (overrides detected)")
	fl.StringVar(&f.description, "description", "", "MR description (overrides detected)")
	fl.StringVar(&f.mrID, "mr-id", "", "MR number used in file names/tags (default detected, else \"local\")")
	fl.StringVar(&f.examples, "examples", "testcases", "directory of hand-written cases used as style examples")
	fl.IntVar(&f.maxCases, "max-cases", 5, "maximum number of cases to keep")
	fl.IntVar(&f.maxDiffKB, "max-diff-kb", 60, "diff budget sent to the model")
	fl.BoolVar(&f.dryRun, "dry-run", false, "print generated cases instead of writing files")
	fl.BoolVar(&f.run, "run", false, "run the generated cases right away (needs reachable datasources)")
	fl.IntVarP(&f.jobs, "jobs", "j", 1, "parallel cases when using --run")
	fl.BoolVar(&f.strict, "strict", false, "exit non-zero if any generated case was rejected")
	fl.StringVar(&f.junit, "junit", "", "with --run: write JUnit XML here")
	fl.StringVar(&f.jsonOut, "json", "", "with --run: write JSON report here")
	fl.StringVar(&f.htmlOut, "html", "", "with --run: write HTML report here")
	_ = cmd.MarkFlagRequired("env")
	return cmd
}

func runGenerate(parent context.Context, f *genFlags) error {
	ctx, stop := signal.NotifyContext(parent, os.Interrupt)
	defer stop()

	bin := firstNonEmpty(f.claudeBin, os.Getenv("TP_CLAUDE_BIN"), "claude")
	if _, err := exec.LookPath(bin); err != nil {
		return fmt.Errorf("claude CLI %q not found: install Claude Code and log in (or set --claude-bin / TP_CLAUDE_BIN): %w", bin, err)
	}
	env, err := config.Load(f.cfgPath, f.env)
	if err != nil {
		return err
	}
	mr, err := collectMR(ctx, f)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "generating test cases for MR %s (%d bytes of diff) with the claude CLI...\n", mr.ID, len(mr.Diff))

	res, err := generate.Run(ctx, generate.Options{
		Env: env, MR: mr, MaxCases: f.maxCases, MaxDiffBytes: f.maxDiffKB * 1024,
		Examples: generate.LoadExamples(f.examples, 2),
		Backend:  &generate.CLI{Bin: bin, Model: f.model, Timeout: f.claudeTimeout, PassEnv: f.passEnv},
	})
	if err != nil {
		return err
	}
	if res.Note != "" {
		fmt.Fprintf(os.Stderr, "note: %s\n", res.Note)
	}
	for _, r := range res.Rejected {
		fmt.Fprintf(os.Stderr, "REJECTED %s (after %d attempt(s)):\n", r.Filename, res.Attempts)
		for _, e := range r.Errors {
			fmt.Fprintf(os.Stderr, "  - %s\n", e)
		}
	}
	if len(res.NotCovered) > 0 {
		fmt.Fprintln(os.Stderr, "NOT COVERED (decide whether to test these by hand or add a datasource that allows cleanup):")
		for _, n := range res.NotCovered {
			fmt.Fprintf(os.Stderr, "  - %s\n", n)
		}
	}
	if len(res.Cases) == 0 {
		if res.SkippedReason != "" {
			fmt.Printf("no test cases generated: %s\n", res.SkippedReason)
		} else {
			fmt.Println("no test cases generated")
		}
		if len(res.Rejected) > 0 {
			return fmt.Errorf("%d generated case(s) rejected and none accepted", len(res.Rejected))
		}
		return nil
	}

	if f.dryRun {
		for _, c := range res.Cases {
			fmt.Printf("--- %s  (%s)\n%s\n", c.Filename, c.Rationale, c.YAML)
		}
		return strictErr(f, res)
	}
	removeStale(f.out, mr.ID)
	paths, err := generate.WriteFiles(f.out, res.Cases)
	if err != nil {
		return err
	}
	for i, p := range paths {
		fmt.Printf("wrote %s  — %s\n", p, res.Cases[i].Rationale)
	}

	if f.run {
		mrTag := "mr-" + sanitizeID(mr.ID)
		reports, err := suite.Run(ctx, suite.Options{
			ConfigPath: f.cfgPath, Env: f.env, Paths: []string{f.out}, Tags: []string{mrTag}, Jobs: f.jobs,
			OnResult: func(r *report.CaseReport) { report.PrintCase(os.Stdout, r) },
		})
		if err != nil {
			return err
		}
		report.PrintSummary(os.Stdout, reports)
		if err := writeReports(reports, f.junit, f.jsonOut, f.htmlOut); err != nil {
			return err
		}
		if report.Summarize(reports).Failed > 0 {
			os.Exit(1)
		}
	}
	return strictErr(f, res)
}

func strictErr(f *genFlags, res *generate.Result) error {
	if f.strict && len(res.Rejected) > 0 {
		return fmt.Errorf("%d generated case(s) rejected (--strict)", len(res.Rejected))
	}
	return nil
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

func sanitizeID(id string) string {
	return strings.Trim(strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-' {
			return r
		}
		if r >= 'A' && r <= 'Z' {
			return r + 32
		}
		return '-'
	}, id), "-.")
}

// removeStale deletes cases previously generated for the same MR so a re-run on
// an updated MR does not leave outdated cases behind. Only files carrying our
// header are touched.
func removeStale(dir, mrID string) {
	files, _ := filepath.Glob(filepath.Join(dir, "mr-"+sanitizeID(mrID)+"-*.yaml"))
	for _, p := range files {
		if b, err := os.ReadFile(p); err == nil && strings.HasPrefix(string(b), "# GENERATED from merge request") {
			_ = os.Remove(p)
		}
	}
}

// collectMR picks the diff source and fills id/title/description, using CI
// environment variables when running inside GitLab or GitHub pipelines.
func collectMR(ctx context.Context, f *genFlags) (*generate.MR, error) {
	var mr *generate.MR
	switch {
	case f.gitlabMR != "":
		m, err := generate.FromGitLab(ctx, f.gitlabMR, os.Getenv("GITLAB_TOKEN"))
		if err != nil {
			return nil, err
		}
		mr = m
	case f.githubPR != "":
		api := firstNonEmpty(os.Getenv("GITHUB_API_URL"), "https://api.github.com")
		m, err := generate.FromGitHub(ctx, api, f.githubPR, os.Getenv("GITHUB_TOKEN"))
		if err != nil {
			return nil, err
		}
		mr = m
	case f.diffFile != "":
		d, err := generate.FromFile(f.diffFile)
		if err != nil {
			return nil, err
		}
		mr = &generate.MR{Diff: d}
	default:
		mr = &generate.MR{}
		rng, ci := f.gitRange, detectCI()
		if rng == "" {
			rng = ci.rng
		}
		if rng == "" {
			rng = defaultRange(ctx)
		}
		if rng == "" {
			return nil, fmt.Errorf("no diff source: use --git-range, --diff-file, --gitlab-mr or --github-pr (no origin/main, origin/master, main or master to compare against)")
		}
		d, err := generate.FromGitRange(ctx, ".", rng)
		if err != nil {
			return nil, err
		}
		mr.Diff, mr.ID, mr.Title, mr.Description = d, ci.id, ci.title, ci.description
	}
	if f.mrID != "" {
		mr.ID = f.mrID
	}
	if f.title != "" {
		mr.Title = f.title
	}
	if f.description != "" {
		mr.Description = f.description
	}
	if mr.ID == "" {
		mr.ID = "local"
	}
	return mr, nil
}

// defaultRange compares the current branch with the first existing mainline ref.
func defaultRange(ctx context.Context) string {
	for _, ref := range []string{"origin/main", "origin/master", "main", "master"} {
		if exec.CommandContext(ctx, "git", "rev-parse", "--verify", "--quiet", ref+"^{commit}").Run() == nil {
			return ref + "...HEAD"
		}
	}
	return ""
}

type ciInfo struct{ rng, id, title, description string }

func detectCI() ciInfo {
	if base := os.Getenv("CI_MERGE_REQUEST_DIFF_BASE_SHA"); base != "" { // GitLab MR pipeline
		return ciInfo{rng: base + "...HEAD", id: os.Getenv("CI_MERGE_REQUEST_IID"),
			title: os.Getenv("CI_MERGE_REQUEST_TITLE"), description: os.Getenv("CI_MERGE_REQUEST_DESCRIPTION")}
	}
	if os.Getenv("GITHUB_EVENT_NAME") == "pull_request" { // GitHub Actions
		if b, err := os.ReadFile(os.Getenv("GITHUB_EVENT_PATH")); err == nil {
			var ev struct {
				Number      int `json:"number"`
				PullRequest struct {
					Title string               `json:"title"`
					Body  string               `json:"body"`
					Base  struct{ Sha string } `json:"base"`
				} `json:"pull_request"`
			}
			if json.Unmarshal(b, &ev) == nil && ev.PullRequest.Base.Sha != "" {
				return ciInfo{rng: ev.PullRequest.Base.Sha + "...HEAD", id: fmt.Sprint(ev.Number),
					title: ev.PullRequest.Title, description: ev.PullRequest.Body}
			}
		}
	}
	return ciInfo{}
}
