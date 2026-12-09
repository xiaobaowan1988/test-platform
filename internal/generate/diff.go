package generate

import (
	"fmt"
	"path"
	"sort"
	"strings"
)

var noisyBase = map[string]bool{
	"go.sum": true, "package-lock.json": true, "yarn.lock": true, "pnpm-lock.yaml": true,
	"Cargo.lock": true, "poetry.lock": true, "composer.lock": true, "Gemfile.lock": true,
}

var noisyExt = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".ico": true, ".svg": true, ".pdf": true,
	".zip": true, ".gz": true, ".jar": true, ".woff": true, ".woff2": true, ".map": true, ".lock": true,
}

type fileDiff struct {
	path string
	text string
}

func splitDiff(diff string) []fileDiff {
	var out []fileDiff
	var cur *fileDiff
	for _, line := range strings.SplitAfter(diff, "\n") {
		if strings.HasPrefix(line, "diff --git ") {
			out = append(out, fileDiff{path: parsePath(line)})
			cur = &out[len(out)-1]
		}
		if cur != nil {
			cur.text += line
		}
	}
	return out
}

func parsePath(header string) string {
	// "diff --git a/x/y.go b/x/y.go" -> x/y.go (take the b/ side)
	if i := strings.LastIndex(header, " b/"); i >= 0 {
		return strings.TrimSpace(header[i+3:])
	}
	return strings.TrimSpace(strings.TrimPrefix(header, "diff --git "))
}

func isNoise(f fileDiff) bool {
	base := path.Base(f.path)
	if noisyBase[base] || noisyExt[strings.ToLower(path.Ext(base))] || strings.HasSuffix(base, ".min.js") {
		return true
	}
	for _, seg := range strings.Split(f.path, "/") {
		if seg == "vendor" || seg == "node_modules" || seg == "dist" {
			return true
		}
	}
	return strings.Contains(f.text, "\nBinary files ") || strings.Contains(f.text, "\nGIT binary patch")
}

func isTestFile(p string) bool {
	b := path.Base(p)
	return strings.HasSuffix(b, "_test.go") || strings.Contains(b, ".test.") || strings.Contains(b, ".spec.") ||
		strings.HasPrefix(b, "test_") || strings.Contains(p, "/testcases/") || strings.HasPrefix(p, "testcases/")
}

// PrepareDiff drops lockfiles/binaries/vendored code and fits the rest into
// maxBytes. Production code is kept before tests; whole files are dropped (and
// listed) rather than cut mid-hunk, except that a single oversized file is
// truncated. The returned note says what was left out.
func PrepareDiff(diff string, maxBytes int) (prepared string, note string) {
	files := splitDiff(diff)
	var kept, dropped []fileDiff
	for _, f := range files {
		if isNoise(f) {
			dropped = append(dropped, f)
			continue
		}
		kept = append(kept, f)
	}
	sort.SliceStable(kept, func(i, j int) bool { return !isTestFile(kept[i].path) && isTestFile(kept[j].path) })

	var b strings.Builder
	var omitted []string
	for _, f := range kept {
		switch {
		case b.Len()+len(f.text) <= maxBytes:
			b.WriteString(f.text)
		case b.Len() == 0: // first file alone is too big: truncate it
			b.WriteString(f.text[:maxBytes])
			b.WriteString("\n... [file diff truncated]\n")
			omitted = append(omitted, f.path+" (truncated)")
		default:
			omitted = append(omitted, f.path)
		}
	}
	var notes []string
	if len(dropped) > 0 {
		var ps []string
		for _, f := range dropped {
			ps = append(ps, f.path)
		}
		notes = append(notes, fmt.Sprintf("ignored non-source files: %s", strings.Join(ps, ", ")))
	}
	if len(omitted) > 0 {
		notes = append(notes, fmt.Sprintf("omitted because of size limit: %s", strings.Join(omitted, ", ")))
	}
	return b.String(), strings.Join(notes, "; ")
}
