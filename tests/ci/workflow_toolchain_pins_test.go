package ci_test

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset/tools/ci/versionsenv"
)

// Toolchain pin parity and freshness rules.
//
// AGENTS.md requires Rust nightly to be "pinned by date, bumped monthly", and
// both nightly.yml and matrix.yml declare RUST_NIGHTLY (which bench/r14/run.sh
// also extracts from matrix.yml with sed). Similarly, tools/ci/versions.env
// pins GOLANG_ALPINE_IMAGE by digest with GOLANG_ALPINE_DATE, and workflows
// either source $GOLANG_ALPINE_IMAGE or pin the same digest with a trailing
// date comment. Like the rules in workflow_images_test.go and
// workflow_supplychain_test.go, these are pure functions over lines with an
// injected clock so the exact same code runs over the real workflows and over
// planted violations.

const (
	// rustNightlyFloorDate is the supported Rust floor release date
	// (DECISIONS.md): nightly pins must not predate the supported Rust floor.
	rustNightlyFloorDate = "2026-11-12"
	// maxPinAgeDays enforces the AGENTS.md monthly bump policy with a 15-day
	// grace window.
	maxPinAgeDays = 45
)

var (
	rustNightlyValueRe = regexp.MustCompile(`^nightly-(\d{4}-\d{2}-\d{2})$`)
	rustBetaValueRe    = regexp.MustCompile(`^beta-(\d{4}-\d{2}-\d{2})$`)
	trailingDateRe     = regexp.MustCompile(`(?:^|[\s,])(\d{4}-\d{2}-\d{2})$`)
	rustNightlyFloor   = mustParseDate(rustNightlyFloorDate)
)

func mustParseDate(s string) time.Time {
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		panic("invalid constant date " + s + ": " + err.Error())
	}
	return t
}

func utcDay(t time.Time) time.Time {
	u := t.UTC()
	return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
}

type nightlyPin struct {
	file  string
	line  int
	value string
}

// datedEnvPins returns every top-level `env:` entry for envKey in lines
// (with exact two-space indentation, matching bench/r14/run.sh's sed pattern).
func datedEnvPins(file string, lines []string, envKey string) []nightlyPin {
	var out []nightlyPin
	topEnv := false
	prefix := "  " + envKey + ":"
	for i, l := range lines {
		if l != "" && l[0] != ' ' && l[0] != '#' {
			topEnv = strings.TrimRight(l, " \t") == "env:"
			continue
		}
		if !topEnv {
			continue
		}
		if after, ok := strings.CutPrefix(l, prefix); ok {
			val := strings.TrimSpace(after)
			out = append(out, nightlyPin{file: file, line: i + 1, value: val})
		}
	}
	return out
}

// rustNightlyPins returns every top-level `env:` `RUST_NIGHTLY:` entry in lines
// (with exact two-space indentation, matching bench/r14/run.sh's sed pattern).
func rustNightlyPins(file string, lines []string) []nightlyPin {
	return datedEnvPins(file, lines, "RUST_NIGHTLY")
}

// rustBetaPins returns every top-level `env:` `RUST_BETA:` entry in lines.
func rustBetaPins(file string, lines []string) []nightlyPin {
	return datedEnvPins(file, lines, "RUST_BETA")
}

// rustNightlyPinViolations checks that nightly.yml and matrix.yml both pin
// RUST_NIGHTLY to the same valid `nightly-YYYY-MM-DD` date, on or after the
// Rust 1.100 floor (2026-11-12), and at most maxPinAgeDays old relative to now.
func rustNightlyPinViolations(all map[string][]string, now time.Time) []string {
	var out []string
	nowDay := utcDay(now)

	var names []string
	for name := range all {
		names = append(names, name)
	}
	sort.Strings(names)

	foundByFile := map[string][]nightlyPin{}
	var allPins []nightlyPin
	for _, name := range names {
		pins := rustNightlyPins(name, all[name])
		if len(pins) > 0 {
			foundByFile[name] = pins
			allPins = append(allPins, pins...)
		}
	}

	for _, req := range []string{"matrix.yml", "nightly.yml"} {
		pins := foundByFile[req]
		if len(pins) == 0 {
			out = append(out, req+": missing top-level env entry `  RUST_NIGHTLY: nightly-YYYY-MM-DD`")
		} else if len(pins) > 1 {
			out = append(out, fmt.Sprintf("%s:%d: duplicate top-level RUST_NIGHTLY entry", req, pins[1].line))
		}
	}

	distinct := map[string]string{} // value -> first file:line
	for _, p := range allPins {
		loc := p.file + ":" + strconv.Itoa(p.line)
		if _, ok := distinct[p.value]; !ok {
			distinct[p.value] = loc
		}
		m := rustNightlyValueRe.FindStringSubmatch(p.value)
		if m == nil {
			out = append(out, fmt.Sprintf("%s: RUST_NIGHTLY=%q must match nightly-YYYY-MM-DD", loc, p.value))
			continue
		}
		pinDate, err := time.Parse("2006-01-02", m[1])
		if err != nil {
			out = append(out, fmt.Sprintf("%s: RUST_NIGHTLY=%q has invalid date: %v", loc, p.value, err))
			continue
		}
		if pinDate.Before(rustNightlyFloor) {
			out = append(out, fmt.Sprintf("%s: RUST_NIGHTLY=%q predates the Rust floor (%s)", loc, p.value, rustNightlyFloorDate))
		}
		ageDays := int(nowDay.Sub(pinDate).Hours() / 24)
		if ageDays > maxPinAgeDays {
			out = append(out, fmt.Sprintf("%s: RUST_NIGHTLY=%q is %d days old (max %d days per AGENTS.md monthly bump policy)", loc, p.value, ageDays, maxPinAgeDays))
		}
	}

	if len(distinct) > 1 {
		var parts []string
		for val, loc := range distinct {
			parts = append(parts, loc+"="+val)
		}
		sort.Strings(parts)
		out = append(out, "RUST_NIGHTLY pins drifted across workflows: "+strings.Join(parts, "; "))
	}

	return out
}

// rustBetaPinViolations checks that matrix.yml pins RUST_BETA to a valid
// `beta-YYYY-MM-DD` date, on or after the Rust 1.100 floor (2026-11-12), and at
// most maxPinAgeDays old relative to now.
func rustBetaPinViolations(all map[string][]string, now time.Time) []string {
	var out []string
	nowDay := utcDay(now)

	var names []string
	for name := range all {
		names = append(names, name)
	}
	sort.Strings(names)

	foundByFile := map[string][]nightlyPin{}
	var allPins []nightlyPin
	for _, name := range names {
		pins := rustBetaPins(name, all[name])
		if len(pins) > 0 {
			foundByFile[name] = pins
			allPins = append(allPins, pins...)
		}
	}

	for _, req := range []string{"matrix.yml"} {
		pins := foundByFile[req]
		if len(pins) == 0 {
			out = append(out, req+": missing top-level env entry `  RUST_BETA: beta-YYYY-MM-DD`")
		} else if len(pins) > 1 {
			out = append(out, fmt.Sprintf("%s:%d: duplicate top-level RUST_BETA entry", req, pins[1].line))
		}
	}

	distinct := map[string]string{} // value -> first file:line
	for _, p := range allPins {
		loc := p.file + ":" + strconv.Itoa(p.line)
		if _, ok := distinct[p.value]; !ok {
			distinct[p.value] = loc
		}
		m := rustBetaValueRe.FindStringSubmatch(p.value)
		if m == nil {
			out = append(out, fmt.Sprintf("%s: RUST_BETA=%q must match beta-YYYY-MM-DD", loc, p.value))
			continue
		}
		pinDate, err := time.Parse("2006-01-02", m[1])
		if err != nil {
			out = append(out, fmt.Sprintf("%s: RUST_BETA=%q has invalid date: %v", loc, p.value, err))
			continue
		}
		if pinDate.Before(rustNightlyFloor) {
			out = append(out, fmt.Sprintf("%s: RUST_BETA=%q predates the Rust floor (%s)", loc, p.value, rustNightlyFloorDate))
		}
		ageDays := int(nowDay.Sub(pinDate).Hours() / 24)
		if ageDays > maxPinAgeDays {
			out = append(out, fmt.Sprintf("%s: RUST_BETA=%q is %d days old (max %d days per AGENTS.md monthly bump policy)", loc, p.value, ageDays, maxPinAgeDays))
		}
	}

	if len(distinct) > 1 {
		var parts []string
		for val, loc := range distinct {
			parts = append(parts, loc+"="+val)
		}
		sort.Strings(parts)
		out = append(out, "RUST_BETA pins drifted across workflows: "+strings.Join(parts, "; "))
	}

	return out
}

// versionsEnvAlpinePinViolations checks that GOLANG_ALPINE_IMAGE in
// tools/ci/versions.env matches GO_VERSION's major.minor with a full sha256
// digest, and that GOLANG_ALPINE_DATE is a valid YYYY-MM-DD date, not in the
// future and at most maxPinAgeDays old relative to now.
func versionsEnvAlpinePinViolations(pins versionsenv.ToolchainPins, now time.Time) []string {
	var out []string
	nowDay := utcDay(now)

	wantPrefix, err := pins.GolangAlpinePrefix()
	if err != nil {
		out = append(out, fmt.Sprintf("%s: %v", versionsenv.RelPath, err))
	} else {
		if !strings.HasPrefix(pins.GolangAlpineImage, wantPrefix) {
			out = append(out, fmt.Sprintf("%s: GOLANG_ALPINE_IMAGE=%q does not match GO_VERSION=%s (want prefix %q)", versionsenv.RelPath, pins.GolangAlpineImage, pins.GoVersion, wantPrefix))
		}
		if !versionsenv.IsDigestPinned(pins.GolangAlpineImage) {
			out = append(out, fmt.Sprintf("%s: GOLANG_ALPINE_IMAGE=%q must be pinned by a full sha256 digest", versionsenv.RelPath, pins.GolangAlpineImage))
		}
	}

	pinDate, err := time.Parse("2006-01-02", strings.TrimSpace(pins.GolangAlpineDate))
	if err != nil {
		out = append(out, fmt.Sprintf("%s: GOLANG_ALPINE_DATE=%q must be a valid YYYY-MM-DD date: %v", versionsenv.RelPath, pins.GolangAlpineDate, err))
	} else {
		ageDays := int(nowDay.Sub(pinDate).Hours() / 24)
		if ageDays < -1 { // one day of slack for a pin dated east of UTC
			out = append(out, fmt.Sprintf("%s: GOLANG_ALPINE_DATE=%s is in the future, so it would never go stale", versionsenv.RelPath, pins.GolangAlpineDate))
		}
		if ageDays > maxPinAgeDays {
			out = append(out, fmt.Sprintf("%s: GOLANG_ALPINE_DATE=%s is %d days old (max %d days)", versionsenv.RelPath, pins.GolangAlpineDate, ageDays, maxPinAgeDays))
		}
	}
	return out
}

// containerPinDateViolations checks every Alpine Go container pin across
// workflows against tools/ci/versions.env:
//   - $GOLANG_ALPINE_IMAGE references are counted as verified through
//     versions.env (whose Go minor parity and date freshness are checked by
//     versionsEnvAlpinePinViolations);
//   - literal golang:*-alpine references must match GOLANG_ALPINE_IMAGE (and
//     therefore GO_VERSION's major.minor) and carry a valid trailing YYYY-MM-DD
//     date in their comment at most maxPinAgeDays old relative to now.
func containerPinDateViolations(all map[string][]string, pins versionsenv.ToolchainPins, now time.Time) ([]string, int) {
	var out []string
	checked := 0
	nowDay := utcDay(now)

	wantPrefix, prefixErr := pins.GolangAlpinePrefix()

	var names []string
	for name := range all {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		for _, u := range containerImages(all[name]) {
			loc := name + ":" + strconv.Itoa(u.n)
			if u.ref == "$GOLANG_ALPINE_IMAGE" || u.ref == "${GOLANG_ALPINE_IMAGE}" {
				checked++
				continue
			}
			if !strings.HasPrefix(u.ref, "golang:") || !strings.Contains(u.ref, "-alpine") {
				continue
			}
			checked++
			if prefixErr == nil && !strings.HasPrefix(u.ref, wantPrefix) {
				out = append(out, fmt.Sprintf("%s: Alpine Go image %q does not match GO_VERSION=%s (want prefix %q)", loc, u.ref, pins.GoVersion, wantPrefix))
			}
			if u.ref != pins.GolangAlpineImage {
				out = append(out, fmt.Sprintf("%s: Alpine Go image %q drifted from %s GOLANG_ALPINE_IMAGE=%q", loc, u.ref, versionsenv.RelPath, pins.GolangAlpineImage))
			}
			m := trailingDateRe.FindStringSubmatch(strings.TrimSpace(u.comment))
			if m == nil {
				out = append(out, fmt.Sprintf("%s: Alpine Go pin comment %q must end with a YYYY-MM-DD date", loc, u.comment))
				continue
			}
			pinDate, err := time.Parse("2006-01-02", m[1])
			if err != nil {
				out = append(out, fmt.Sprintf("%s: Alpine Go pin comment %q has invalid date %q", loc, u.comment, m[1]))
				continue
			}
			ageDays := int(nowDay.Sub(pinDate).Hours() / 24)
			if ageDays > maxPinAgeDays {
				out = append(out, fmt.Sprintf("%s: Alpine Go pin date %s is %d days old (max %d days)", loc, m[1], ageDays, maxPinAgeDays))
			}
		}
	}

	return out, checked
}

func TestToolchainPinsAreConsistentAndFresh(t *testing.T) {
	wfs := workflows(t)
	now := time.Now().UTC()
	pins, err := versionsenv.LoadFromRoot(moduleRoot(t))
	if err != nil {
		t.Fatalf("loading %s: %v", versionsenv.RelPath, err)
	}

	for _, v := range rustNightlyPinViolations(wfs, now) {
		t.Error(v)
	}

	for _, v := range rustBetaPinViolations(wfs, now) {
		t.Error(v)
	}

	for _, v := range versionsEnvAlpinePinViolations(pins, now) {
		t.Error(v)
	}

	violations, checked := containerPinDateViolations(wfs, pins, now)
	for _, v := range violations {
		t.Error(v)
	}
	// The musl jobs pin the Alpine Go image via $GOLANG_ALPINE_IMAGE or
	// verbatim digest. Failing when fewer than 2 are seen prevents a broken
	// matcher from passing vacuously.
	if checked < 2 {
		t.Errorf("checked %d Alpine Go container pins, want at least 2 (r14-musl and musl)", checked)
	}
}

func TestPlantedToolchainPinViolationsAreCaught(t *testing.T) {
	const digest = "sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1"
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	basePins := versionsenv.ToolchainPins{
		GoVersion:         "1.27.5",
		GoToolchain:       "go1.27.5",
		RustRelease:       "1.101.0",
		RustFloor:         "1.100.0",
		RustSkew:          "1.97",
		GolangAlpineImage: "golang:1.27-alpine@" + digest,
		GolangAlpineDate:  "2026-12-14",
	}

	nightlyWF := func(pin string) []string {
		return []string{
			"name: Nightly",
			"env:",
			"  RUST_NIGHTLY: " + pin,
			"jobs:",
		}
	}
	matrixWFWithBeta := func(pin, betaPin, containerComment string) []string {
		lines := []string{
			"name: Matrix",
			"env:",
			"  RUST_NIGHTLY: " + pin,
		}
		if betaPin != "" {
			lines = append(lines, "  RUST_BETA: "+betaPin)
		}
		return append(lines,
			"jobs:",
			"  r14-musl:",
			"    container: golang:1.27-alpine@"+digest+containerComment,
			"  musl:",
			"    container: golang:1.27-alpine@"+digest+containerComment,
		)
	}
	matrixWF := func(pin, containerComment string) []string {
		return matrixWFWithBeta(pin, "beta-2026-12-14", containerComment)
	}

	// Compliant baseline: today's pins and exact 45-day boundary (2026-10-30
	// is 45 days before 2026-12-14 for container; for RUST_NIGHTLY test with
	// now=2026-12-27 and pin=2026-11-12 which is both >= floor and 45 days old).
	compliant := map[string][]string{
		"nightly.yml": nightlyWF("nightly-2026-12-14"),
		"matrix.yml":  matrixWF("nightly-2026-12-14", " # golang:1.27-alpine, Go 1.27.5, Alpine 3.25.0, 2026-12-14"),
	}
	if v := rustNightlyPinViolations(compliant, now); len(v) != 0 {
		t.Errorf("compliant RUST_NIGHTLY flagged: %v", v)
	}
	if v := rustBetaPinViolations(compliant, now); len(v) != 0 {
		t.Errorf("compliant RUST_BETA flagged: %v", v)
	}
	if v := versionsEnvAlpinePinViolations(basePins, now); len(v) != 0 {
		t.Errorf("compliant versions.env Alpine pins flagged: %v", v)
	}
	if v, n := containerPinDateViolations(compliant, basePins, now); len(v) != 0 || n != 2 {
		t.Errorf("compliant container pins flagged: violations=%v checked=%d", v, n)
	}

	boundaryNow := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC) // 45 days after 2026-11-12
	boundaryPins := basePins
	boundaryPins.GolangAlpineDate = "2026-11-12"
	boundary := map[string][]string{
		"nightly.yml": nightlyWF("nightly-2026-11-12"),
		"matrix.yml":  matrixWFWithBeta("nightly-2026-11-12", "beta-2026-11-12", " # golang:1.27-alpine, Go 1.27.5, Alpine 3.25.0, 2026-11-12"),
	}
	if v := rustNightlyPinViolations(boundary, boundaryNow); len(v) != 0 {
		t.Errorf("45-day boundary RUST_NIGHTLY flagged: %v", v)
	}
	if v := rustBetaPinViolations(boundary, boundaryNow); len(v) != 0 {
		t.Errorf("45-day boundary RUST_BETA flagged: %v", v)
	}
	if v := versionsEnvAlpinePinViolations(boundaryPins, boundaryNow); len(v) != 0 {
		t.Errorf("45-day boundary versions.env Alpine pin flagged: %v", v)
	}
	if v, _ := containerPinDateViolations(boundary, boundaryPins, boundaryNow); len(v) != 0 {
		t.Errorf("45-day boundary container pin flagged: %v", v)
	}

	nightlyCases := []struct {
		name string
		wfs  map[string][]string
		at   time.Time
		want string
	}{
		{
			name: "drifted pins across workflows",
			wfs: map[string][]string{
				"nightly.yml": nightlyWF("nightly-2026-12-14"),
				"matrix.yml":  matrixWF("nightly-2026-12-01", " # c, 2026-12-14"),
			},
			at:   now,
			want: "drifted",
		},
		{
			name: "missing RUST_NIGHTLY in matrix.yml",
			wfs: map[string][]string{
				"nightly.yml": nightlyWF("nightly-2026-12-14"),
				"matrix.yml":  {"name: Matrix", "jobs:"},
			},
			at:   now,
			want: "missing top-level env entry",
		},
		{
			name: "bad format unpinned nightly",
			wfs: map[string][]string{
				"nightly.yml": nightlyWF("nightly"),
				"matrix.yml":  matrixWF("nightly", " # c, 2026-12-14"),
			},
			at:   now,
			want: "must match nightly-YYYY-MM-DD",
		},
		{
			name: "invalid calendar date",
			wfs: map[string][]string{
				"nightly.yml": nightlyWF("nightly-2026-13-01"),
				"matrix.yml":  matrixWF("nightly-2026-13-01", " # c, 2026-12-14"),
			},
			at:   now,
			want: "invalid date",
		},
		{
			name: "pre-floor pin within 45 days",
			wfs: map[string][]string{
				"nightly.yml": nightlyWF("nightly-2026-11-11"),
				"matrix.yml":  matrixWF("nightly-2026-11-11", " # c, 2026-11-11"),
			},
			at:   time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC),
			want: "predates the Rust floor",
		},
		{
			name: "stale pin older than 45 days",
			wfs: map[string][]string{
				"nightly.yml": nightlyWF("nightly-2026-11-12"),
				"matrix.yml":  matrixWF("nightly-2026-11-12", " # c, 2026-11-12"),
			},
			at:   time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC), // 46 days after 2026-11-12
			want: "46 days old",
		},
	}
	for _, tc := range nightlyCases {
		got := rustNightlyPinViolations(tc.wfs, tc.at)
		if len(got) == 0 {
			t.Errorf("%s: planted violation was not caught", tc.name)
			continue
		}
		if !strings.Contains(strings.Join(got, "\n"), tc.want) {
			t.Errorf("%s: violations %v did not mention %q", tc.name, got, tc.want)
		}
	}

	betaCases := []struct {
		name string
		wfs  map[string][]string
		at   time.Time
		want string
	}{
		{
			name: "missing RUST_BETA in matrix.yml",
			wfs: map[string][]string{
				"matrix.yml": matrixWFWithBeta("nightly-2026-12-14", "", " # c, 2026-12-14"),
			},
			at:   now,
			want: "missing top-level env entry",
		},
		{
			name: "bad format unpinned beta",
			wfs: map[string][]string{
				"matrix.yml": matrixWFWithBeta("nightly-2026-12-14", "beta", " # c, 2026-12-14"),
			},
			at:   now,
			want: "must match beta-YYYY-MM-DD",
		},
		{
			name: "invalid calendar date for RUST_BETA",
			wfs: map[string][]string{
				"matrix.yml": matrixWFWithBeta("nightly-2026-12-14", "beta-2026-13-01", " # c, 2026-12-14"),
			},
			at:   now,
			want: "invalid date",
		},
		{
			name: "pre-floor RUST_BETA pin within 45 days",
			wfs: map[string][]string{
				"matrix.yml": matrixWFWithBeta("nightly-2026-11-12", "beta-2026-11-11", " # c, 2026-11-12"),
			},
			at:   time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC),
			want: "predates the Rust floor",
		},
		{
			name: "stale RUST_BETA pin older than 45 days",
			wfs: map[string][]string{
				"matrix.yml": matrixWFWithBeta("nightly-2026-12-14", "beta-2026-11-12", " # c, 2026-12-14"),
			},
			at:   time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC), // 46 days after 2026-11-12
			want: "46 days old",
		},
	}
	for _, tc := range betaCases {
		got := rustBetaPinViolations(tc.wfs, tc.at)
		if len(got) == 0 {
			t.Errorf("%s: planted violation was not caught", tc.name)
			continue
		}
		if !strings.Contains(strings.Join(got, "\n"), tc.want) {
			t.Errorf("%s: violations %v did not mention %q", tc.name, got, tc.want)
		}
	}

	containerCases := []struct {
		name    string
		comment string
		at      time.Time
		want    string
	}{
		{
			name:    "missing trailing date",
			comment: " # golang:1.27-alpine, Go 1.27.5, Alpine 3.25.0",
			at:      now,
			want:    "must end with a YYYY-MM-DD date",
		},
		{
			name:    "invalid trailing date",
			comment: " # golang:1.27-alpine, Go 1.27.5, 2026-02-30",
			at:      now,
			want:    "invalid date",
		},
		{
			name:    "stale container pin older than 45 days",
			comment: " # golang:1.27-alpine, Go 1.27.3, Alpine 3.24.3, 2026-10-24",
			at:      now, // 51 days after 2026-10-24
			want:    "51 days old",
		},
	}
	for _, tc := range containerCases {
		wfs := map[string][]string{
			"matrix.yml": matrixWF("nightly-2026-12-14", tc.comment),
		}
		got, _ := containerPinDateViolations(wfs, basePins, tc.at)
		if len(got) == 0 {
			t.Errorf("%s: planted violation was not caught", tc.name)
			continue
		}
		if !strings.Contains(strings.Join(got, "\n"), tc.want) {
			t.Errorf("%s: violations %v did not mention %q", tc.name, got, tc.want)
		}
	}

	versionsEnvCases := []struct {
		name   string
		mutate func(versionsenv.ToolchainPins) versionsenv.ToolchainPins
		at     time.Time
		want   string
	}{
		{
			name: "GOLANG_ALPINE_IMAGE Go minor drifted from GO_VERSION",
			mutate: func(p versionsenv.ToolchainPins) versionsenv.ToolchainPins {
				p.GoVersion = "1.28.0"
				return p
			},
			at:   now,
			want: `does not match GO_VERSION=1.28.0 (want prefix "golang:1.28-alpine@")`,
		},
		{
			name: "GOLANG_ALPINE_IMAGE missing sha256 digest",
			mutate: func(p versionsenv.ToolchainPins) versionsenv.ToolchainPins {
				p.GolangAlpineImage = "golang:1.27-alpine"
				return p
			},
			at:   now,
			want: "must be pinned by a full sha256 digest",
		},
		{
			name: "GOLANG_ALPINE_DATE invalid",
			mutate: func(p versionsenv.ToolchainPins) versionsenv.ToolchainPins {
				p.GolangAlpineDate = "2026-02-30"
				return p
			},
			at:   now,
			want: "must be a valid YYYY-MM-DD date",
		},
		{
			name: "GOLANG_ALPINE_DATE stale older than 45 days",
			mutate: func(p versionsenv.ToolchainPins) versionsenv.ToolchainPins {
				p.GolangAlpineDate = "2026-10-24"
				return p
			},
			at:   now, // 51 days after 2026-10-24
			want: "51 days old",
		},
		{
			name: "GOLANG_ALPINE_DATE in the future never goes stale",
			mutate: func(p versionsenv.ToolchainPins) versionsenv.ToolchainPins {
				p.GolangAlpineDate = "2027-12-14"
				return p
			},
			at:   now,
			want: "is in the future",
		},
	}
	for _, tc := range versionsEnvCases {
		got := versionsEnvAlpinePinViolations(tc.mutate(basePins), tc.at)
		if len(got) == 0 {
			t.Errorf("%s: planted violation was not caught", tc.name)
			continue
		}
		if !strings.Contains(strings.Join(got, "\n"), tc.want) {
			t.Errorf("%s: violations %v did not mention %q", tc.name, got, tc.want)
		}
	}

	// Workflow literal image drifting from versions.env GO_VERSION / GOLANG_ALPINE_IMAGE.
	driftedPins := basePins
	driftedPins.GoVersion = "1.28.0"
	driftedPins.GolangAlpineImage = "golang:1.28-alpine@" + digest
	if got, _ := containerPinDateViolations(compliant, driftedPins, now); len(got) == 0 || !strings.Contains(strings.Join(got, "\n"), "does not match GO_VERSION=1.28.0") {
		t.Errorf("workflow Alpine Go minor drift was not caught: %v", got)
	}

	// Workflow referencing $GOLANG_ALPINE_IMAGE counts as checked.
	varWFs := map[string][]string{
		"matrix.yml": {
			"jobs:",
			"  r14-musl:",
			"    steps:",
			"      - run: |",
			"          . tools/ci/versions.env",
			`          docker run --rm "$GOLANG_ALPINE_IMAGE" true`,
			"  musl:",
			"    steps:",
			"      - run: |",
			"          . tools/ci/versions.env",
			`          docker run --rm "$GOLANG_ALPINE_IMAGE" true`,
		},
	}
	if v, n := containerPinDateViolations(varWFs, basePins, now); len(v) != 0 || n != 2 {
		t.Errorf("$GOLANG_ALPINE_IMAGE workflow pins: violations=%v checked=%d, want 0 violations and 2 checked", v, n)
	}
}

// versionsEnvSourceViolations reports a step that sources tools/ci/versions.env
// where that cannot work: before the job checked the repository out, from
// another working directory, or in a shell that has no `.` builtin.
func versionsEnvSourceViolations(name string, lines []string) ([]string, int) {
	var out []string
	checked := 0
	for _, job := range splitJobs(lines) {
		jobLines := strings.Split(job, "\n")
		loc := name + ": " + strings.TrimSpace(jobLines[0])
		checkedOut := false
		for _, step := range workflowSteps(jobLines) {
			sources := false
			for _, ll := range logicalLines(strings.Split(stepRunBody(step), "\n")) {
				sources = sources || versionsEnvSource.MatchString(ll.text)
			}
			for i, l := range step {
				key := strings.TrimSpace(l)
				if i == 0 {
					key = strings.TrimSpace(strings.TrimPrefix(key, "- "))
				} else if indentOf(l) != 8 {
					continue
				}
				if strings.HasPrefix(key, "uses: actions/checkout@") {
					checkedOut = true
				}
				if !sources {
					continue
				}
				if strings.HasPrefix(key, "working-directory:") {
					out = append(out, loc+" sources versions.env from another "+key)
				}
				if v, ok := strings.CutPrefix(key, "shell:"); ok {
					if f := strings.Fields(unquote(strings.TrimSpace(v))); len(f) == 0 || (f[0] != "bash" && f[0] != "sh") {
						out = append(out, loc+" sources versions.env under "+key)
					}
				}
			}
			if sources {
				checked++
				if !checkedOut {
					out = append(out, loc+" sources versions.env before actions/checkout")
				}
			}
		}
	}
	return out, checked
}

func TestVersionsEnvIsSourcedOnlyWhereItExists(t *testing.T) {
	checked := 0
	for name, lines := range workflows(t) {
		v, n := versionsEnvSourceViolations(name, lines)
		checked += n
		for _, p := range v {
			t.Error(p)
		}
		for i, l := range lines {
			// A defaults block or a Windows runner changes the shell of every step.
			if k := strings.TrimSpace(l); n > 0 && (k == "defaults:" || strings.HasPrefix(k, "runs-on:") && strings.Contains(k, "windows")) {
				t.Errorf("%s:%d: %q changes the default shell of a workflow that sources versions.env", name, i+1, k)
			}
		}
	}
	if checked < 3 {
		t.Errorf("found %d steps that source versions.env, want at least the 3 musl jobs", checked)
	}

	const checkout = "      - uses: actions/checkout@0\n"
	const run = "        run: |\n          . tools/ci/versions.env\n"
	for _, tc := range []struct{ name, steps, want string }{
		{"checked out", checkout + "      - name: x\n" + run, ""},
		{"explicit bash", checkout + "      - name: x\n        shell: bash -e {0}\n" + run, ""},
		{"no checkout", "      - name: x\n" + run, "before actions/checkout"},
		{"checkout afterwards", "      - name: x\n" + run + checkout, "before actions/checkout"},
		{"checkout in another job", checkout + "  other:\n    steps:\n      - name: x\n" + run, "before actions/checkout"},
		{"pwsh", checkout + "      - name: x\n        shell: pwsh\n" + run, "shell: pwsh"},
		{"other directory", checkout + "      - name: x\n        working-directory: fuzz\n" + run, "working-directory: fuzz"},
	} {
		v, n := versionsEnvSourceViolations("x.yml", strings.Split("jobs:\n  a:\n    steps:\n"+tc.steps, "\n"))
		got := strings.Join(v, "\n")
		if n != 1 || (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: checked %d steps, violations %q, want %q", tc.name, n, got, tc.want)
		}
	}
}
