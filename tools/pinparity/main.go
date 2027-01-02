// Command pinparity fails when a Go module, Cargo manifest, or CI workflow
// stops naming the exact Go, Rust, and Alpine container toolchains pinned in
// tools/ci/versions.env.
//
// It checks:
//   - every tracked go.mod declares `go <GO_VERSION>` (bench/seed/esc is exempt
//     by name: it reproduces a Go 1.24.7 column, DECISIONS.md 2026-11-16 and
//     2026-12-19), and any `toolchain` directive matches `GO_TOOLCHAIN`;
//   - every tracked Cargo.toml declares `rust-version` matching `RUST_FLOOR`
//     (or `rust-version.workspace = true` for workspace members), with a
//     by-name exemption for bench/r14/engine_b/Cargo.toml at `RUST_SKEW`;
//   - rust-toolchain.toml, if one exists, names `RUST_RELEASE` (the repository
//     has none on purpose: the nightly, skew and floor CI legs select their
//     toolchain with `rustup default`, which a rust-toolchain.toml would
//     override);
//   - every toolchain a workflow names (go-version, toolchain,
//     rust-toolchain, --default-toolchain, cargo +X, rustup toolchain
//     install/default, rustup target add --toolchain, RUSTUP_TOOLCHAIN,
//     GOTOOLCHAIN, golang:*-alpine images) is on an allow list derived from
//     tools/ci/versions.env: GO_VERSION, GO_TOOLCHAIN, RUST_RELEASE, exact
//     RUST_FLOOR, RUST_SKEW, GOLANG_ALPINE_IMAGE (or $GOLANG_ALPINE_IMAGE in
//     a step that sources tools/ci/versions.env), or a dated RUST_NIGHTLY/RUST_BETA the
//     same workflow defines. Anything else fails, so a new spelling of "float"
//     (including a two-part floor pin) is refused rather than missed; an exempt
//     module/manifest the listing did not return, and workflows that name no
//     toolchain at all, fail too;
//   - optionally, a release-train manifest's gusset pin is within the lag
//     limit of a sibling checkout (and may override GO_VERSION/GO_TOOLCHAIN/
//     RUST_RELEASE when passed via -manifest).
package main

import (
	"encoding/json/v2"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/bharathvbcr/gusset/tools/ci/versionsenv"
)

const defaultMaxLag = 50

// goLineExempt names the modules allowed to keep their own go line, with the
// line they must keep. A module listed here that moves is also a failure, so
// the exemption cannot quietly widen.
var goLineExempt = map[string]string{
	"bench/seed/esc/go.mod": "1.24",
}

// cargoMSRVExempt names the Cargo.toml manifests allowed to pin RUST_SKEW
// instead of RUST_FLOOR.
var cargoMSRVExempt = map[string]bool{
	"bench/r14/engine_b/Cargo.toml": true,
}

// datedChannelEnv are the workflow env variables that may hold a Rust
// toolchain, each with the dated form its value must have.
var datedChannelEnv = map[string]*regexp.Regexp{
	"RUST_NIGHTLY": regexp.MustCompile(`^nightly-\d{4}-\d{2}-\d{2}$`),
	"RUST_BETA":    regexp.MustCompile(`^beta-\d{4}-\d{2}-\d{2}$`),
}

// leadingEdgeWorkflow is the dedicated non-blocking workflow that tests
// upcoming Go release candidates and floating Rust beta/nightly channels.
// Scoped allow-list entries below apply only to this file so other workflows
// cannot accidentally float.
const leadingEdgeWorkflow = ".github/workflows/leading-edge.yml"

var (
	reGoReleaseCandidate   = regexp.MustCompile(`^\d+\.\d+\.\d+-rc\.\d+$`)
	leadingEdgeRustAllowed = map[string]bool{
		"${{ matrix.channel }}": true,
		"$RUST_CHANNEL":         true,
	}
)

var (
	reGoDirective               = regexp.MustCompile(`(?m)^go\s+(\S+)\s*$`)
	reToolchainDirective        = regexp.MustCompile(`(?m)^toolchain\s+(\S+)\s*$`)
	reRustChannel               = regexp.MustCompile(`(?m)^\s*channel\s*=\s*"([^"]+)"\s*$`)
	reCargoSection              = regexp.MustCompile(`^\s*\[+\s*([^\[\]]+?)\s*\]+\s*(?:#.*)?$`)
	reCargoRustVersion          = regexp.MustCompile(`^\s*rust-version\s*=\s*(?:"([^"]+)"|'([^']+)')\s*(?:#.*)?$`)
	reCargoRustVersionWorkspace = regexp.MustCompile(`^\s*rust-version(?:\.workspace\s*=\s*true|\s*=\s*\{\s*workspace\s*=\s*true\s*\})\s*(?:#.*)?$`)
	reGolangAlpineRef           = regexp.MustCompile(`\bgolang:[^\s"'` + "`" + `\\]*-alpine[^\s"'` + "`" + `\\]*`)
	reGolangAlpineVar           = regexp.MustCompile(`\$\{?GOLANG_ALPINE_IMAGE\}?\b`)
	reSourcesVersionsEnv        = regexp.MustCompile(`(?:^[ \t]*|[;&|]\s*)(?:\.|source)\s+\S*tools/ci/versions\.env\b`)

	// Every place a workflow names a toolchain. Each captured value must be on
	// the allow list (allowedRust, allowedGo, allowedGoToolchain): a value
	// that is not recognised fails, so a new spelling of "float" (beta, bare
	// nightly, '1.27', ^1.27, a matrix expression) is refused, not missed.
	reGoVersionField   = regexp.MustCompile(`(?m)^[ \t-]*go-version:[ \t]*(.*?)[ \t]*$`)
	reToolchainField   = regexp.MustCompile(`(?m)^[ \t-]*(?:rust-)?toolchain:[ \t]*(.*?)[ \t]*$`)
	reDefaultTC        = regexp.MustCompile(`--default-toolchain[ \t]+(\S+)`)
	reCargoPlus        = regexp.MustCompile(`\bcargo[ \t]+\+(\$\{\{[^}]*\}\}|\S+)`)
	reRustupTCEnv      = regexp.MustCompile(`\bRUSTUP_TOOLCHAIN[ \t]*[=:][ \t]*(\S+)`)
	reRustupInstall    = regexp.MustCompile(`\brustup[ \t]+(?:toolchain[ \t]+install|default|override[ \t]+set)[ \t]+(\S+)`)
	reRustupTargetAdd  = regexp.MustCompile(`\brustup[ \t]+target[ \t]+add(?:[ \t]+[^\n&|;]*?)?[ \t]+--toolchain(?:[ \t]+|=)(\S+)`)
	reGoToolchainEnv   = regexp.MustCompile(`\bGOTOOLCHAIN[ \t]*[=:][ \t]*(\S+)`)
	reDatedEnvDef      = regexp.MustCompile(`(?m)^[ \t]+(RUST_NIGHTLY|RUST_BETA):[ \t]*(\S+)[ \t]*$`)
	reDatedEnvInputDef = regexp.MustCompile(`(?m)^[ \t]+(RUST_NIGHTLY|RUST_BETA):[ \t]*\$\{\{\s*inputs\.([A-Za-z_][A-Za-z0-9_-]*)\s*\}\}[ \t]*$`)
	reGoRCEnvInputDef  = regexp.MustCompile(`(?m)^[ \t]+(GO_RC_VERSION):[ \t]*\$\{\{\s*inputs\.([A-Za-z_][A-Za-z0-9_-]*)\s*\}\}[ \t]*$`)
	reWorkflowCall     = regexp.MustCompile(`(?m)^[ \t]+workflow_call[ \t]*:`)
	reEnvExpr          = regexp.MustCompile(`^\$\{\{\s*env\.([A-Z_]+)\s*\}\}$`)
	reShellVar         = regexp.MustCompile(`^\$\{?([A-Z_]+)\}?$`)
	reYAMLComment      = regexp.MustCompile(`[ \t]+#.*$`)
	reTrailingPunct    = regexp.MustCompile("[`'\",;)]+$")
	reLeadingPunct     = regexp.MustCompile("^[`'\"(]+")
)

// toolchainValue strips what surrounds a toolchain in a workflow line: a YAML
// comment, quotes, and the backtick or comma that ends it in prose or a list.
func toolchainValue(raw string) string {
	v := reYAMLComment.ReplaceAllString(strings.TrimSpace(raw), "")
	v = reTrailingPunct.ReplaceAllString(v, "")
	return reLeadingPunct.ReplaceAllString(v, "")
}

// envRef returns the variable a value reads (`${{ env.X }}`, `$X`, `${X}`),
// or "" when the value is a literal.
func envRef(v string) string {
	if m := reEnvExpr.FindStringSubmatch(v); m != nil {
		return m[1]
	}
	if m := reShellVar.FindStringSubmatch(v); m != nil {
		return m[1]
	}
	return ""
}

type trainManifest struct {
	LagLimits struct {
		MaxCommits int `json:"max_commits"`
	} `json:"lag_limits"`
	Toolchains struct {
		Go          string `json:"go"`
		GoToolchain string `json:"go_toolchain"`
		Rust        string `json:"rust"`
	} `json:"toolchains"`
	Upstreams map[string]struct {
		Commit string `json:"commit"`
	} `json:"upstreams"`
}

type options struct {
	Root           string
	ManifestPath   string
	LocalWorkspace string
	MaxLag         int
	LagOverrides   map[string]int
}

func measureLocalCommitLag(repoDir, pinnedSHA string) (int, bool) {
	if _, err := os.Stat(filepath.Join(repoDir, ".git")); err != nil {
		return 0, false
	}
	out, err := exec.Command("git", "-C", repoDir, "rev-list", "--count", pinnedSHA+"..HEAD").Output()
	if err != nil {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return 0, false
	}
	return n, true
}

// trackedFilesByName lists git-tracked files matching name under root, falling
// back to WalkDir outside a git checkout (the tests' fixtures).
func trackedFilesByName(root, name string) ([]string, error) {
	out, err := exec.Command("git", "-C", root, "ls-files", "-z", "--", name, "**/"+name).Output()
	if err == nil {
		var files []string
		for _, p := range strings.Split(string(out), "\x00") {
			if p != "" {
				files = append(files, filepath.ToSlash(p))
			}
		}
		if len(files) > 0 {
			sort.Strings(files)
			return files, nil
		}
	}
	var files []string
	walkErr := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == ".git" || d.Name() == "target") {
			return filepath.SkipDir
		}
		if !d.IsDir() && d.Name() == name {
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			files = append(files, filepath.ToSlash(rel))
		}
		return nil
	})
	sort.Strings(files)
	return files, walkErr
}

// goModules lists the go.mod files git tracks under root, so a module added
// later is checked without editing this tool.
func goModules(root string) ([]string, error) {
	return trackedFilesByName(root, "go.mod")
}

// cargoManifests lists the Cargo.toml files git tracks under root.
func cargoManifests(root string) ([]string, error) {
	return trackedFilesByName(root, "Cargo.toml")
}

// cargoMSRV is what one Cargo.toml says about rust-version, in the two sections
// where Cargo reads it.
type cargoMSRV struct {
	hasPackage, isRoot bool
	pkg, workspacePkg  string // literal value, "" when absent
	inherits           bool   // [package] takes the workspace's value
}

func parseCargoMSRV(text string) cargoMSRV {
	var c cargoMSRV
	section := ""
	for _, line := range strings.Split(text, "\n") {
		if m := reCargoSection.FindStringSubmatch(line); m != nil {
			section = m[1]
			c.hasPackage = c.hasPackage || section == "package"
			c.isRoot = c.isRoot || section == "workspace" || strings.HasPrefix(section, "workspace.")
			continue
		}
		if section == "package" && reCargoRustVersionWorkspace.MatchString(line) {
			c.inherits = true
		}
		if m := reCargoRustVersion.FindStringSubmatch(line); m != nil {
			switch section {
			case "package":
				c.pkg = m[1] + m[2]
			case "workspace.package":
				c.workspacePkg = m[1] + m[2]
			}
		}
	}
	return c
}

func checkGussetParity(opts options) []string {
	var problems []string
	envPins, err := versionsenv.LoadFromRoot(opts.Root)
	if err != nil {
		return []string{err.Error()}
	}
	expectedGo := envPins.GoVersion
	expectedTC := envPins.GoToolchain
	expectedRust := envPins.RustRelease
	expectedRustFloor := envPins.RustFloor
	expectedRustSkew := envPins.RustSkew
	expectedAlpineImage := envPins.GolangAlpineImage
	maxLag := opts.MaxLag
	if maxLag <= 0 {
		maxLag = defaultMaxLag
	}

	var manifest *trainManifest
	manifestPath := opts.ManifestPath
	if manifestPath == "" && opts.LocalWorkspace != "" {
		manifestPath = filepath.Join(opts.LocalWorkspace, "DevCouncil", "release-train.json")
	}
	if manifestPath != "" {
		raw, err := os.ReadFile(manifestPath)
		switch {
		case err != nil && opts.ManifestPath != "":
			// A manifest named on the command line that cannot be read is a
			// failure, not "no manifest".
			problems = append(problems, fmt.Sprintf("cannot read manifest %s: %v", manifestPath, err))
		case err != nil:
			// The -local-workspace default is optional.
		default:
			var m trainManifest
			if err := json.Unmarshal(raw, &m); err != nil {
				problems = append(problems, fmt.Sprintf("failed to parse manifest %s: %v", manifestPath, err))
			} else {
				manifest = &m
				if m.Toolchains.Go != "" {
					expectedGo = m.Toolchains.Go
				}
				if m.Toolchains.GoToolchain != "" {
					expectedTC = m.Toolchains.GoToolchain
				}
				if m.Toolchains.Rust != "" {
					expectedRust = m.Toolchains.Rust
				}
				if opts.MaxLag <= 0 && m.LagLimits.MaxCommits > 0 {
					maxLag = m.LagLimits.MaxCommits
				}
			}
		}
	}

	if goMinor, err := versionsenv.MajorMinor(expectedGo); err != nil {
		problems = append(problems, fmt.Sprintf("%s: GO_VERSION %v", versionsenv.RelPath, err))
	} else {
		wantPrefix := "golang:" + goMinor + "-alpine@"
		if !strings.HasPrefix(expectedAlpineImage, wantPrefix) || !versionsenv.IsDigestPinned(expectedAlpineImage) {
			problems = append(problems, fmt.Sprintf("%s: GOLANG_ALPINE_IMAGE=%q must match %ssha256:<64 hex> for Go %s", versionsenv.RelPath, expectedAlpineImage, wantPrefix, expectedGo))
		}
	}

	mods, err := goModules(opts.Root)
	if err != nil {
		problems = append(problems, fmt.Sprintf("listing go.mod files: %v", err))
	}
	if !contains(mods, "go.mod") {
		problems = append(problems, "missing go.mod")
	}
	needsExplicitTC := expectedTC != "go"+expectedGo
	for _, rel := range mods {
		raw, err := os.ReadFile(filepath.Join(opts.Root, filepath.FromSlash(rel)))
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", rel, err))
			continue
		}
		text := string(raw)
		want := expectedGo
		exempt := false
		if line, ok := goLineExempt[rel]; ok {
			want, exempt = line, true
		}
		got := "(missing)"
		if m := reGoDirective.FindStringSubmatch(text); m != nil {
			got = m[1]
		}
		if got != want {
			if exempt {
				problems = append(problems, fmt.Sprintf("%s: declares go %s, but it is exempt only at go %s (DECISIONS.md 2026-11-16); moving it needs a DECISIONS row and an edit to goLineExempt", rel, got, want))
			} else {
				problems = append(problems, fmt.Sprintf("%s: declares go %s, expected go %s", rel, got, want))
			}
		}
		if exempt {
			continue
		}
		if m := reToolchainDirective.FindStringSubmatch(text); m == nil {
			if needsExplicitTC {
				problems = append(problems, fmt.Sprintf("%s: missing toolchain directive (expected toolchain %s)", rel, expectedTC))
			}
		} else if m[1] != expectedTC {
			problems = append(problems, fmt.Sprintf("%s: declares toolchain %s, expected toolchain %s", rel, m[1], expectedTC))
		}
	}

	// An exempt module the listing did not return means either the listing
	// missed nested modules (and so checked fewer than it reports) or the
	// module moved and the exemption now covers nothing. Both fail.
	for rel := range goLineExempt {
		if !contains(mods, rel) {
			problems = append(problems, fmt.Sprintf("%s: exempt module not found among the go.mod files listed; the listing missed it or it moved, and goLineExempt must follow", rel))
		}
	}

	cargos, err := cargoManifests(opts.Root)
	if err != nil {
		problems = append(problems, fmt.Sprintf("listing Cargo.toml files: %v", err))
	}
	if !contains(cargos, "Cargo.toml") {
		problems = append(problems, "missing Cargo.toml")
	}
	floorMinor, floorErr := versionsenv.MajorMinor(expectedRustFloor)
	if floorErr != nil {
		problems = append(problems, fmt.Sprintf("%s: RUST_FLOOR %v", versionsenv.RelPath, floorErr))
	}
	wantCargoMSRV := expectedRustFloor
	if floorErr == nil && strings.HasSuffix(expectedRustFloor, ".0") {
		wantCargoMSRV = floorMinor
	}
	for _, rel := range cargos {
		raw, err := os.ReadFile(filepath.Join(opts.Root, filepath.FromSlash(rel)))
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", rel, err))
			continue
		}
		c := parseCargoMSRV(string(raw))
		if cargoMSRVExempt[rel] {
			got := c.pkg
			if got == "" {
				got = "(missing)"
			}
			if got != expectedRustSkew {
				problems = append(problems, fmt.Sprintf("%s: declares rust-version = %q, but it is exempt only at RUST_SKEW=%q", rel, got, expectedRustSkew))
			}
			continue
		}
		for _, got := range []string{c.workspacePkg, c.pkg} {
			if got != "" && got != wantCargoMSRV && got != expectedRustFloor {
				problems = append(problems, fmt.Sprintf("%s: declares rust-version = %q, expected %q (from RUST_FLOOR=%s)", rel, got, wantCargoMSRV, expectedRustFloor))
			}
		}
		switch {
		case c.inherits && c.isRoot && c.workspacePkg == "":
			problems = append(problems, fmt.Sprintf("%s: declares rust-version.workspace = true, but standalone/root manifests must declare rust-version = %q", rel, wantCargoMSRV))
		case !c.inherits && c.pkg == "" && (c.hasPackage || c.workspacePkg == ""):
			problems = append(problems, fmt.Sprintf("%s: missing rust-version (expected %q or rust-version.workspace = true)", rel, wantCargoMSRV))
		}
	}
	for rel := range cargoMSRVExempt {
		if !contains(cargos, rel) {
			problems = append(problems, fmt.Sprintf("%s: exempt Cargo.toml not found among the Cargo.toml files listed; the listing missed it or it moved, and cargoMSRVExempt must follow", rel))
		}
	}

	rustTomlPath := filepath.Join(opts.Root, "rust-toolchain.toml")
	if raw, err := os.ReadFile(rustTomlPath); err == nil {
		got := "(missing)"
		if m := reRustChannel.FindStringSubmatch(string(raw)); m != nil {
			got = m[1]
		}
		if got != expectedRust {
			problems = append(problems, fmt.Sprintf("rust-toolchain.toml: channel is %q, expected %q", got, expectedRust))
		}
	} else if !os.IsNotExist(err) {
		problems = append(problems, fmt.Sprintf("rust-toolchain.toml: %v", err))
	}

	wfDir := filepath.Join(opts.Root, ".github", "workflows")
	entries, err := os.ReadDir(wfDir)
	if err != nil {
		problems = append(problems, fmt.Sprintf("cannot read %s: %v", wfDir, err))
	}
	wfTexts := map[string]string{}
	var wfRels []string
	for _, e := range entries {
		if e.IsDir() || (!strings.HasSuffix(e.Name(), ".yml") && !strings.HasSuffix(e.Name(), ".yaml")) {
			continue
		}
		rel := filepath.ToSlash(filepath.Join(".github", "workflows", e.Name()))
		raw, err := os.ReadFile(filepath.Join(wfDir, e.Name()))
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", rel, err))
			continue
		}
		wfTexts[rel] = string(raw)
		wfRels = append(wfRels, rel)
	}
	sort.Strings(wfRels)
	checked, pins := 0, 0
	for _, rel := range wfRels {
		checked++
		p, n := workflowPinProblems(rel, wfTexts[rel], wfTexts, expectedGo, expectedTC, expectedRust, expectedRustFloor, expectedRustSkew, expectedAlpineImage)
		problems = append(problems, p...)
		pins += n
	}
	if err == nil && checked == 0 {
		problems = append(problems, fmt.Sprintf("%s holds no workflow files; nothing was checked", wfDir))
	}
	if checked > 0 && pins == 0 {
		problems = append(problems, fmt.Sprintf("%s names no Go or Rust toolchain anywhere; the field patterns found nothing to check", wfDir))
	}

	if manifest != nil {
		if up, ok := manifest.Upstreams["gusset"]; ok && up.Commit != "" {
			var lag int
			var have bool
			if opts.LagOverrides != nil {
				lag, have = opts.LagOverrides["gusset"]
			} else if opts.LocalWorkspace != "" {
				lag, have = measureLocalCommitLag(filepath.Join(opts.LocalWorkspace, "gusset"), up.Commit)
			}
			if have && lag > maxLag {
				short := up.Commit
				if len(short) > 12 {
					short = short[:12]
				}
				problems = append(problems, fmt.Sprintf("upstream gusset pin %s lags HEAD by %d commits (limit: %d)", short, lag, maxLag))
			}
		}
	}

	return problems
}

type reusableCallerInput struct {
	callerRel string
	job       string
	value     string
	present   bool
}

// reusableCallerInputs returns the `with.<inputName>` value passed by every
// job across allWorkflows that calls `./<targetRel>`.
func reusableCallerInputs(allWorkflows map[string]string, targetRel, inputName string) []reusableCallerInput {
	wantUses := "./" + targetRel
	var rels []string
	for rel := range allWorkflows {
		rels = append(rels, rel)
	}
	sort.Strings(rels)

	var out []reusableCallerInput
	for _, rel := range rels {
		lines := strings.Split(allWorkflows[rel], "\n")
		inJobs := false
		var curJob string
		var curJobLines []string
		flush := func() {
			if curJob == "" {
				return
			}
			var usesVal string
			inWith := false
			withVal := ""
			withPresent := false
			for _, jl := range curJobLines {
				trimmed := strings.TrimSpace(jl)
				if trimmed == "" || strings.HasPrefix(trimmed, "#") {
					continue
				}
				indent := len(jl) - len(strings.TrimLeft(jl, " "))
				if indent == 4 {
					inWith = false
					if after, ok := strings.CutPrefix(trimmed, "uses:"); ok {
						usesVal = toolchainValue(after)
					} else if trimmed == "with:" {
						inWith = true
					}
					continue
				}
				if inWith && indent == 6 {
					prefix := inputName + ":"
					if after, ok := strings.CutPrefix(trimmed, prefix); ok {
						withVal = toolchainValue(after)
						withPresent = true
					}
				}
			}
			if usesVal == wantUses {
				out = append(out, reusableCallerInput{
					callerRel: rel,
					job:       curJob,
					value:     withVal,
					present:   withPresent,
				})
			}
		}

		for _, l := range lines {
			if l != "" && l[0] != ' ' && l[0] != '#' {
				if inJobs {
					flush()
					curJob = ""
					curJobLines = nil
				}
				inJobs = strings.TrimRight(l, " \t") == "jobs:"
				continue
			}
			if !inJobs {
				continue
			}
			if strings.HasPrefix(l, "  ") && !strings.HasPrefix(l, "   ") {
				t := strings.TrimSpace(l)
				if t != "" && !strings.HasPrefix(t, "#") && strings.HasSuffix(t, ":") {
					flush()
					curJob = strings.TrimSuffix(t, ":")
					curJobLines = nil
					continue
				}
			}
			if curJob != "" {
				curJobLines = append(curJobLines, l)
			}
		}
		if inJobs {
			flush()
		}
	}
	return out
}

// workflowPinProblems checks every toolchain one workflow names against the
// allow list and returns the problems and how many pins it looked at.
func workflowPinProblems(rel, text string, allWorkflows map[string]string, expectedGo, expectedTC, expectedRust, expectedRustFloor, expectedRustSkew, expectedAlpineImage string) ([]string, int) {
	var problems []string
	pins := 0

	defined := map[string]string{}
	for _, m := range reDatedEnvDef.FindAllStringSubmatch(text, -1) {
		v := toolchainValue(m[2])
		defined[m[1]] = v
		if !datedChannelEnv[m[1]].MatchString(v) {
			problems = append(problems, fmt.Sprintf("%s: %s is %q, which is not a dated toolchain (%s)", rel, m[1], v, datedChannelEnv[m[1]]))
		}
	}
	for _, m := range reDatedEnvInputDef.FindAllStringSubmatch(text, -1) {
		envName, inputName := m[1], m[2]
		if !reWorkflowCall.MatchString(text) {
			problems = append(problems, fmt.Sprintf("%s: %s references inputs.%s, but workflow has no workflow_call trigger", rel, envName, inputName))
			continue
		}
		callers := reusableCallerInputs(allWorkflows, rel, inputName)
		if len(callers) == 0 {
			problems = append(problems, fmt.Sprintf("%s: %s references inputs.%s, but no workflow calls ./%s", rel, envName, inputName, rel))
			continue
		}
		allValid := true
		for _, c := range callers {
			if !c.present || !datedChannelEnv[envName].MatchString(c.value) {
				allValid = false
				problems = append(problems, fmt.Sprintf("%s: caller %s (job %s) passes %s=%q to ./%s, which is not a dated toolchain (%s)", rel, c.callerRel, c.job, inputName, c.value, rel, datedChannelEnv[envName]))
			}
		}
		if allValid {
			defined[envName] = "inputs." + inputName
		}
	}
	seenGoRCInput := map[string]bool{}
	for _, m := range reGoRCEnvInputDef.FindAllStringSubmatch(text, -1) {
		envName, inputName := m[1], m[2]
		key := envName + "\x00" + inputName
		if seenGoRCInput[key] {
			continue
		}
		seenGoRCInput[key] = true
		if !reWorkflowCall.MatchString(text) {
			problems = append(problems, fmt.Sprintf("%s: %s references inputs.%s, but workflow has no workflow_call trigger", rel, envName, inputName))
			continue
		}
		callers := reusableCallerInputs(allWorkflows, rel, inputName)
		if len(callers) == 0 {
			problems = append(problems, fmt.Sprintf("%s: %s references inputs.%s, but no workflow calls ./%s", rel, envName, inputName, rel))
			continue
		}
		modeByCaller := map[string]string{}
		for _, mc := range reusableCallerInputs(allWorkflows, rel, "mode") {
			if mc.present {
				modeByCaller[mc.callerRel+"\x00"+mc.job] = mc.value
			}
		}
		allValid := true
		rcPins := map[string]string{}
		for _, c := range callers {
			mode := modeByCaller[c.callerRel+"\x00"+c.job]
			if !c.present {
				if mode == "rc" {
					allValid = false
					problems = append(problems, fmt.Sprintf("%s: caller %s (job %s) sets mode=rc but omits %s for ./%s", rel, c.callerRel, c.job, inputName, rel))
				}
				continue
			}
			if !reGoReleaseCandidate.MatchString(c.value) {
				allValid = false
				problems = append(problems, fmt.Sprintf("%s: caller %s (job %s) passes %s=%q to ./%s, which is not a Go release candidate (%s)", rel, c.callerRel, c.job, inputName, c.value, rel, reGoReleaseCandidate))
				continue
			}
			if _, seen := rcPins[c.value]; !seen {
				rcPins[c.value] = fmt.Sprintf("%s (job %s)", c.callerRel, c.job)
			}
		}
		if len(rcPins) == 0 && allValid {
			allValid = false
			problems = append(problems, fmt.Sprintf("%s: %s references inputs.%s, but no caller passes a pinned Go RC version to ./%s", rel, envName, inputName, rel))
		}
		if len(rcPins) > 1 {
			allValid = false
			var parts []string
			for v, where := range rcPins {
				parts = append(parts, fmt.Sprintf("%s=%q", where, v))
			}
			sort.Strings(parts)
			problems = append(problems, fmt.Sprintf("%s: callers of ./%s drifted on %s: %s", rel, rel, inputName, strings.Join(parts, "; ")))
		}
		if allValid {
			defined[envName] = "inputs." + inputName
		}
	}

	allowedRust := func(v string) bool {
		if v == expectedRust || v == expectedRustFloor || v == expectedRustSkew {
			return true
		}
		if rel == leadingEdgeWorkflow && leadingEdgeRustAllowed[v] {
			return true
		}
		if name := envRef(v); name != "" {
			_, ok := datedChannelEnv[name]
			_, def := defined[name]
			return ok && def
		}
		for _, re := range datedChannelEnv {
			if re.MatchString(v) {
				return true
			}
		}
		return false
	}
	rust := func(v string) {
		pins++
		if !allowedRust(v) {
			problems = append(problems, fmt.Sprintf("%s: Rust toolchain %s, expected %s (or another entry of the allow list in tools/pinparity)", rel, v, expectedRust))
		}
	}

	for _, m := range reToolchainField.FindAllStringSubmatch(text, -1) {
		rust(toolchainValue(m[1]))
	}
	for _, re := range []*regexp.Regexp{reDefaultTC, reCargoPlus, reRustupInstall, reRustupTargetAdd} {
		for _, m := range re.FindAllStringSubmatch(text, -1) {
			rust(toolchainValue(m[1]))
		}
	}
	for _, m := range reRustupTCEnv.FindAllStringSubmatch(text, -1) {
		pins++
		if v := toolchainValue(m[1]); v != expectedRust {
			problems = append(problems, fmt.Sprintf("%s: Rust toolchain %s, expected %s (RUSTUP_TOOLCHAIN)", rel, v, expectedRust))
		}
	}

	for _, m := range reGoVersionField.FindAllStringSubmatch(text, -1) {
		pins++
		v := toolchainValue(m[1])
		if v == expectedGo {
			continue
		}
		if rel == leadingEdgeWorkflow && reGoReleaseCandidate.MatchString(v) {
			continue
		}
		if name := envRef(v); name == "GO_RC_VERSION" {
			if _, def := defined[name]; def {
				continue
			}
		}
		problems = append(problems, fmt.Sprintf("%s: go-version %s, expected %s", rel, v, expectedGo))
	}
	for _, m := range reGoToolchainEnv.FindAllStringSubmatch(text, -1) {
		pins++
		if v := toolchainValue(m[1]); v != "local" && v != expectedTC {
			problems = append(problems, fmt.Sprintf("%s: GOTOOLCHAIN %s, expected local or %s", rel, v, expectedTC))
		}
	}

	// Each step is its own shell, so versions.env counts only for the step that
	// sources it, from the sourcing line on.
	sourcesVersions := false
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		code := reYAMLComment.ReplaceAllString(line, "")
		if strings.HasPrefix(line, "      - ") {
			sourcesVersions = false
		}
		if reSourcesVersionsEnv.MatchString(code) {
			sourcesVersions = true
		}
		for _, m := range reGolangAlpineRef.FindAllString(code, -1) {
			pins++
			v := toolchainValue(m)
			if v != expectedAlpineImage {
				problems = append(problems, fmt.Sprintf("%s: Alpine Go image %s, expected %s or $GOLANG_ALPINE_IMAGE", rel, v, expectedAlpineImage))
			}
		}
		for range reGolangAlpineVar.FindAllString(code, -1) {
			pins++
			if !sourcesVersions {
				problems = append(problems, fmt.Sprintf("%s: references $GOLANG_ALPINE_IMAGE without sourcing %s", rel, versionsenv.RelPath))
			}
		}
	}
	return problems, pins
}

func contains(list []string, s string) bool {
	return slices.Contains(list, s)
}

func main() {
	root := flag.String("root", ".", "repository root directory")
	manifest := flag.String("manifest", "", "optional path to active release-train.json manifest")
	localWorkspace := flag.String("local-workspace", "", "optional parent directory with sibling checkouts")
	maxLag := flag.Int("max-lag", 0, "optional override for max commit lag")
	flag.Parse()

	problems := checkGussetParity(options{
		Root:           *root,
		ManifestPath:   *manifest,
		LocalWorkspace: *localWorkspace,
		MaxLag:         *maxLag,
	})
	if len(problems) > 0 {
		for _, p := range problems {
			fmt.Fprintln(os.Stderr, "pinparity: FAIL:", p)
		}
		os.Exit(1)
	}
	fmt.Println("pinparity: OK (go.mod lines, Cargo.toml rust-version, CI workflow Go and Rust pins aligned)")
}
