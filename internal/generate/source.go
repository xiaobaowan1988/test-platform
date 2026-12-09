// Package generate turns a merge request into runnable test cases: it collects
// the MR diff, asks an LLM for DSL cases, and only keeps what passes the
// deterministic validator (the diff is untrusted input).
package generate

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// MR is everything the generator knows about a change.
type MR struct {
	ID          string // used in file names and tags ("123", or "local")
	Title       string
	Description string
	Diff        string // unified diff
}

var httpClient = &http.Client{Timeout: 60 * time.Second}

// FromGitRange runs `git diff <rangeSpec>` in dir (e.g. "origin/main...HEAD").
func FromGitRange(ctx context.Context, dir, rangeSpec string) (string, error) {
	if strings.HasPrefix(rangeSpec, "-") {
		return "", fmt.Errorf("invalid git range %q", rangeSpec)
	}
	cmd := exec.CommandContext(ctx, "git", "diff", "--no-color", "--no-ext-diff", rangeSpec, "--")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return "", fmt.Errorf("git diff %s: %s", rangeSpec, strings.TrimSpace(string(ee.Stderr)))
		}
		return "", err
	}
	return string(out), nil
}

func FromFile(path string) (string, error) {
	b, err := os.ReadFile(path)
	return string(b), err
}

var gitlabMR = regexp.MustCompile(`^(.+?)/-/merge_requests/(\d+)`)

// FromGitLab fetches an MR via the GitLab API. mrURL looks like
// https://gitlab.example.com/group/project/-/merge_requests/12 . The token is
// only ever sent to that URL's host.
func FromGitLab(ctx context.Context, mrURL, token string) (*MR, error) {
	u, err := url.Parse(mrURL)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("bad merge request url %q", mrURL)
	}
	m := gitlabMR.FindStringSubmatch(strings.TrimPrefix(u.Path, "/"))
	if m == nil {
		return nil, fmt.Errorf("not a GitLab merge request url: %q", mrURL)
	}
	api := fmt.Sprintf("%s://%s/api/v4/projects/%s/merge_requests/%s", u.Scheme, u.Host, url.PathEscape(m[1]), m[2])
	var info struct {
		Title       string `json:"title"`
		Description string `json:"description"`
	}
	if err := getJSON(ctx, api, map[string]string{"PRIVATE-TOKEN": token}, &info); err != nil {
		return nil, err
	}
	var changes struct {
		Changes []struct {
			OldPath string `json:"old_path"`
			NewPath string `json:"new_path"`
			Diff    string `json:"diff"`
		} `json:"changes"`
	}
	if err := getJSON(ctx, api+"/changes", map[string]string{"PRIVATE-TOKEN": token}, &changes); err != nil {
		return nil, err
	}
	var b strings.Builder
	for _, c := range changes.Changes {
		fmt.Fprintf(&b, "diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n%s\n", c.OldPath, c.NewPath, c.OldPath, c.NewPath, strings.TrimRight(c.Diff, "\n"))
	}
	return &MR{ID: m[2], Title: info.Title, Description: info.Description, Diff: b.String()}, nil
}

var githubPR = regexp.MustCompile(`^([^/]+)/([^/]+)/pull/(\d+)`)

// FromGitHub fetches a pull request. apiBase is "https://api.github.com" (or a
// GitHub Enterprise /api/v3 root); prURL is https://github.com/o/r/pull/N.
func FromGitHub(ctx context.Context, apiBase, prURL, token string) (*MR, error) {
	u, err := url.Parse(prURL)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("bad pull request url %q", prURL)
	}
	m := githubPR.FindStringSubmatch(strings.TrimPrefix(u.Path, "/"))
	if m == nil {
		return nil, fmt.Errorf("not a GitHub pull request url: %q", prURL)
	}
	api := fmt.Sprintf("%s/repos/%s/%s/pulls/%s", strings.TrimRight(apiBase, "/"), m[1], m[2], m[3])
	auth := map[string]string{"Authorization": "Bearer " + token, "X-GitHub-Api-Version": "2022-11-28"}
	var info struct {
		Title string `json:"title"`
		Body  string `json:"body"`
	}
	if err := getJSON(ctx, api, auth, &info); err != nil {
		return nil, err
	}
	diffHdr := map[string]string{"Authorization": auth["Authorization"], "Accept": "application/vnd.github.v3.diff"}
	diff, err := getText(ctx, api, diffHdr)
	if err != nil {
		return nil, err
	}
	return &MR{ID: m[3], Title: info.Title, Description: info.Body, Diff: diff}, nil
}

func do(ctx context.Context, rawURL string, hdr map[string]string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", rawURL, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range hdr {
		if v != "" && v != "Bearer " {
			req.Header.Set(k, v)
		}
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("GET %s: %d %.200s", rawURL, resp.StatusCode, b)
	}
	return b, nil
}

func getJSON(ctx context.Context, u string, hdr map[string]string, v any) error {
	b, err := do(ctx, u, hdr)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func getText(ctx context.Context, u string, hdr map[string]string) (string, error) {
	b, err := do(ctx, u, hdr)
	return string(b), err
}
