package ci_test

import (
	"regexp"
	"strings"
	"testing"
)

var releasePleaseActionUse = regexp.MustCompile(`^\s*(?:- )?uses:\s*googleapis/release-please-action@[0-9a-f]{40}\s+#\s*v(\d+)`)

// releasePleaseWorkflowViolations verifies that release-please.yml:
//   - serializes pushes to main with a workflow-level concurrency group and
//     cancel-in-progress: false so back-to-back merges never race or drop updates;
//   - does not silently fall back to github.token (which lacks PR creation
//     permission when GitHub Actions PR creation is disabled) and validates
//     RELEASE_PLEASE_TOKEN before invoking the action;
//   - pins a Node.js 24-compatible (v5+) release of googleapis/release-please-action.
func releasePleaseWorkflowViolations(lines []string) []string {
	text := strings.Join(lines, "\n")
	var out []string

	if !strings.Contains(text, "concurrency:\n") {
		out = append(out, "release-please.yml: missing top-level concurrency block")
	}
	if !strings.Contains(text, "group: release-please-${{ github.ref }}") {
		out = append(out, "release-please.yml: missing concurrency group `release-please-${{ github.ref }}`")
	}
	if !strings.Contains(text, "cancel-in-progress: false") {
		out = append(out, "release-please.yml: concurrency must set `cancel-in-progress: false`")
	}
	if strings.Contains(text, "|| github.token") {
		out = append(out, "release-please.yml: must not fall back to github.token")
	}
	if !strings.Contains(text, "token: ${{ secrets.RELEASE_PLEASE_TOKEN }}") {
		out = append(out, "release-please.yml: must pass `token: ${{ secrets.RELEASE_PLEASE_TOKEN }}`")
	}
	if !strings.Contains(text, "core.setFailed(") || !strings.Contains(text, "process.env.RELEASE_PLEASE_TOKEN") {
		out = append(out, "release-please.yml: must fail fast with an actionable message when RELEASE_PLEASE_TOKEN is unset")
	}

	foundAction := false
	for _, l := range lines {
		m := releasePleaseActionUse.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		foundAction = true
		if m[1] < "5" && len(m[1]) == 1 {
			out = append(out, "release-please.yml: googleapis/release-please-action must pin a Node.js 24-compatible v5+ release, got v"+m[1])
		}
	}
	if !foundAction {
		out = append(out, "release-please.yml: missing SHA-pinned googleapis/release-please-action step")
	}
	return out
}

func TestReleasePleaseWorkflowHardening(t *testing.T) {
	lines, ok := workflows(t)["release-please.yml"]
	if !ok {
		t.Fatal("release-please.yml not found")
	}
	for _, v := range releasePleaseWorkflowViolations(lines) {
		t.Error(v)
	}
}
