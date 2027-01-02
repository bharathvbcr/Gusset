package ci_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var (
	releaseManifestAdoptionTag = regexp.MustCompile(`(?m)^gusset_core = \{.* git = .*tag = "v([^"]+)"`)
	releaseManifestSecSup      = regexp.MustCompile("(?m)^\\| *`v([^`]+)` *\\| *:white_check_mark: *\\|")
	releaseManifestSecUnsup    = regexp.MustCompile("(?m)^\\| *`< *v([^`]+)` *\\| *:x: *\\|")
	releaseManifestChangelog   = regexp.MustCompile(`(?m)^## \[([0-9][^\]]*)\]`)
)

// TestReleasePinsMatchPublishedTag verifies that user-facing release pins on
// main (install.sh, docs/adoption.md, SECURITY.md, CHANGELOG.md, and
// .release-please-manifest.json) agree on the same published release tag and
// that install.sh's GUSSET_DEFAULT_REF resolves to GUSSET_DEFAULT_COMMIT.
func TestReleasePinsMatchPublishedTag(t *testing.T) {
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	read := func(rel string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(repoRoot, rel))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		return string(b)
	}

	installText := read("install.sh")
	refMatch := defaultRefLine.FindStringSubmatch(installText)
	if refMatch == nil {
		t.Fatal("install.sh missing GUSSET_DEFAULT_REF")
	}
	ref := refMatch[1]
	ver := strings.TrimPrefix(ref, "v")
	if ver == ref {
		t.Fatalf("install.sh GUSSET_DEFAULT_REF %q must start with 'v'", ref)
	}

	commitRe := regexp.MustCompile(`(?m)^GUSSET_DEFAULT_COMMIT="([0-9a-f]{40})"$`)
	commitMatch := commitRe.FindStringSubmatch(installText)
	if commitMatch == nil {
		t.Fatal("install.sh missing 40-hex GUSSET_DEFAULT_COMMIT")
	}
	baked := commitMatch[1]

	// Cross-check docs/adoption.md, SECURITY.md, CHANGELOG.md, and .release-please-manifest.json.
	if m := releaseManifestAdoptionTag.FindStringSubmatch(read("docs/adoption.md")); m == nil || m[1] != ver {
		t.Errorf("docs/adoption.md gusset_core tag mismatch: got %v, want %q", m, ver)
	}
	secText := read("SECURITY.md")
	if m := releaseManifestSecSup.FindStringSubmatch(secText); m == nil || m[1] != ver {
		t.Errorf("SECURITY.md supported row mismatch: got %v, want %q", m, ver)
	}
	if m := releaseManifestSecUnsup.FindStringSubmatch(secText); m == nil || m[1] != ver {
		t.Errorf("SECURITY.md unsupported row mismatch: got %v, want %q", m, ver)
	}
	if m := releaseManifestChangelog.FindStringSubmatch(read("CHANGELOG.md")); m == nil || m[1] != ver {
		t.Errorf("CHANGELOG.md newest release heading mismatch: got %v, want %q", m, ver)
	}

	var manifest map[string]string
	if err := json.Unmarshal([]byte(read(".release-please-manifest.json")), &manifest); err != nil {
		t.Fatalf("parse .release-please-manifest.json: %v", err)
	}
	if got := manifest["."]; got != ver {
		t.Errorf(".release-please-manifest.json [\".\"] = %q, want %q", got, ver)
	}

	// Verify the tag actually exists (locally, or on origin in a shallow CI checkout)
	// and resolves to GUSSET_DEFAULT_COMMIT.
	tagged := ""
	localTag := false
	cmd := exec.Command("git", "rev-parse", "-q", "--verify", "refs/tags/"+ref+"^{commit}")
	cmd.Dir = repoRoot
	if out, err := cmd.Output(); err == nil {
		tagged = strings.TrimSpace(string(out))
		localTag = tagged != ""
	}
	if tagged == "" {
		lsCmd := exec.Command("git", "ls-remote", "--tags", "origin", "refs/tags/"+ref, "refs/tags/"+ref+"^{}")
		lsCmd.Dir = repoRoot
		lsCmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
		out, err := lsCmd.CombinedOutput()
		if err != nil {
			t.Fatalf("tag %s not in local checkout and origin could not be queried: %v\n%s", ref, err, out)
		}
		var peeled, direct string
		for _, line := range strings.Split(string(out), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			if fields[1] == "refs/tags/"+ref+"^{}" {
				peeled = fields[0]
			} else if fields[1] == "refs/tags/"+ref {
				direct = fields[0]
			}
		}
		if peeled != "" {
			tagged = peeled
		} else {
			tagged = direct
		}
	}
	if tagged == "" {
		t.Fatalf("install.sh pins unpublished tag %s (exists neither locally nor on origin)", ref)
	}
	if tagged != baked {
		t.Fatalf("install.sh GUSSET_DEFAULT_COMMIT=%s does not match tag %s (%s)", baked, ref, tagged)
	}

	// When the tag is present locally, pipe the real install.sh into bash against
	// this local checkout with shimmed cargo/go/make to prove a default stdin
	// install clones the pinned tag and verifies the baked commit without error.
	if localTag {
		f := installFixture{
			repo:   repoRoot,
			ref:    ref,
			tagged: baked,
			moved:  baked,
			script: []byte(installText),
		}
		out, built, err := f.run(t)
		if err != nil || !built {
			t.Fatalf("piped install.sh against local repo failed for %s (%s) (err=%v, built=%v):\n%s", ref, baked, err, built, out)
		}
		if !strings.Contains(out, "Cloned commit "+baked) {
			t.Errorf("piped install.sh output did not report cloned commit %s:\n%s", baked, out)
		}
	}
}
