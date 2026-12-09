package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDetectCIGitLab(t *testing.T) {
	t.Setenv("CI_MERGE_REQUEST_DIFF_BASE_SHA", "abc123")
	t.Setenv("CI_MERGE_REQUEST_IID", "17")
	t.Setenv("CI_MERGE_REQUEST_TITLE", "T")
	t.Setenv("CI_MERGE_REQUEST_DESCRIPTION", "D")
	got := detectCI()
	if got.rng != "abc123...HEAD" || got.id != "17" || got.title != "T" || got.description != "D" {
		t.Fatalf("%+v", got)
	}
}

func TestDetectCIGitHub(t *testing.T) {
	ev := filepath.Join(t.TempDir(), "event.json")
	_ = os.WriteFile(ev, []byte(`{"number":9,"pull_request":{"title":"PT","body":"PB","base":{"sha":"def456"}}}`), 0o600)
	t.Setenv("GITHUB_EVENT_NAME", "pull_request")
	t.Setenv("GITHUB_EVENT_PATH", ev)
	got := detectCI()
	if got.rng != "def456...HEAD" || got.id != "9" || got.title != "PT" || got.description != "PB" {
		t.Fatalf("%+v", got)
	}
	t.Setenv("GITHUB_EVENT_NAME", "push")
	if detectCI().rng != "" {
		t.Fatal("non-PR events must not be detected")
	}
}

func TestRemoveStaleOnlyTouchesOwnGeneratedFiles(t *testing.T) {
	dir := t.TempDir()
	write := func(n, c string) { _ = os.WriteFile(filepath.Join(dir, n), []byte(c), 0o644) }
	write("mr-5-a.yaml", "# GENERATED from merge request 5 by `runner generate`.\nname: a\n")
	write("mr-5-handwritten.yaml", "name: mine\n")
	write("mr-6-a.yaml", "# GENERATED from merge request 6 by `runner generate`.\nname: a\n")
	removeStale(dir, "5")
	exists := func(n string) bool { _, err := os.Stat(filepath.Join(dir, n)); return err == nil }
	if exists("mr-5-a.yaml") || !exists("mr-5-handwritten.yaml") || !exists("mr-6-a.yaml") {
		t.Fatal("removeStale deleted the wrong files")
	}
}

func TestSanitizeID(t *testing.T) {
	if got := sanitizeID("../Feat/42 x"); got != "feat-42-x" {
		t.Fatalf("%q", got)
	}
}
