// Package versionsenv parses tools/ci/versions.env so tools/pinparity and
// tests/ci read every Go, Rust, and Alpine container toolchain pin from one
// shared source of truth.
package versionsenv

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// RelPath is the repository-relative path to the central toolchain pin file.
const RelPath = "tools/ci/versions.env"

var (
	reVarLine = regexp.MustCompile(`^([A-Z][A-Z0-9_]*)=(.*)$`)
	reMajMin  = regexp.MustCompile(`^(\d+\.\d+)(?:\.\d+)?$`)
	reExact   = regexp.MustCompile(`^\d+\.\d+\.\d+$`)
	reDigest  = regexp.MustCompile(`^[^\s@]+@sha256:[0-9a-f]{64}$`)
)

// ToolchainPins holds the Go, Rust, and Alpine Go container pins declared in
// tools/ci/versions.env.
type ToolchainPins struct {
	GoVersion         string
	GoToolchain       string
	RustRelease       string
	RustFloor         string
	RustSkew          string
	GolangAlpineImage string
	GolangAlpineDate  string
}

// Parse reads KEY=VALUE assignments from a versions.env body, ignoring blank
// lines and comments. Matching single or double quotes around a value and
// trailing unquoted `# ...` comments are stripped.
func Parse(raw string) map[string]string {
	vars := make(map[string]string)
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		m := reVarLine.FindStringSubmatch(trimmed)
		if m == nil {
			continue
		}
		val := strings.TrimSpace(m[2])
		if len(val) >= 2 && (val[0] == '"' || val[0] == '\'') && val[len(val)-1] == val[0] {
			val = val[1 : len(val)-1]
		} else if before, _, ok := strings.Cut(val, " #"); ok {
			val = strings.TrimSpace(before)
		}
		vars[m[1]] = val
	}
	return vars
}

// LoadFile reads and parses a versions.env file from path.
func LoadFile(path string) (map[string]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(string(raw)), nil
}

// ParseToolchainPins parses raw versions.env content and validates that all
// required toolchain pins are present and exact. pinparity builds its allow
// list from them, so a floating value here would let every workflow float.
func ParseToolchainPins(raw string) (ToolchainPins, error) {
	vars := Parse(raw)
	required := []string{
		"GO_VERSION",
		"GO_TOOLCHAIN",
		"RUST_RELEASE",
		"RUST_FLOOR",
		"RUST_SKEW",
		"GOLANG_ALPINE_IMAGE",
		"GOLANG_ALPINE_DATE",
	}
	var missing []string
	for _, k := range required {
		if vars[k] == "" {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		return ToolchainPins{}, fmt.Errorf("%s missing required toolchain pins: %s", RelPath, strings.Join(missing, ", "))
	}
	pins := ToolchainPins{
		GoVersion:         vars["GO_VERSION"],
		GoToolchain:       vars["GO_TOOLCHAIN"],
		RustRelease:       vars["RUST_RELEASE"],
		RustFloor:         vars["RUST_FLOOR"],
		RustSkew:          vars["RUST_SKEW"],
		GolangAlpineImage: vars["GOLANG_ALPINE_IMAGE"],
		GolangAlpineDate:  vars["GOLANG_ALPINE_DATE"],
	}
	if err := pins.validate(); err != nil {
		return ToolchainPins{}, err
	}
	return pins, nil
}

// validate requires exact X.Y.Z releases that agree with each other. RUST_SKEW
// may be X.Y, but only below the floor, so it cannot readmit a two-part floor.
func (p ToolchainPins) validate() error {
	for _, v := range []struct{ name, value string }{
		{"GO_VERSION", p.GoVersion},
		{"RUST_RELEASE", p.RustRelease},
		{"RUST_FLOOR", p.RustFloor},
	} {
		if !reExact.MatchString(v.value) {
			return fmt.Errorf("%s: %s=%q must be an exact X.Y.Z release", RelPath, v.name, v.value)
		}
	}
	if p.GoToolchain != "go"+p.GoVersion {
		return fmt.Errorf("%s: GO_TOOLCHAIN=%q must be go%s, the GO_VERSION release", RelPath, p.GoToolchain, p.GoVersion)
	}
	skewMinor, err := MajorMinor(p.RustSkew)
	if err != nil {
		return fmt.Errorf("%s: RUST_SKEW: %w", RelPath, err)
	}
	floorMinor, err := p.RustFloorMajorMinor()
	if err != nil {
		return fmt.Errorf("%s: RUST_FLOOR: %w", RelPath, err)
	}
	if !versionLess(skewMinor, floorMinor) {
		return fmt.Errorf("%s: RUST_SKEW=%q must be an older minor than RUST_FLOOR=%s", RelPath, p.RustSkew, p.RustFloor)
	}
	if versionLess(p.RustRelease, p.RustFloor) {
		return fmt.Errorf("%s: RUST_FLOOR=%s is newer than RUST_RELEASE=%s", RelPath, p.RustFloor, p.RustRelease)
	}
	return nil
}

// versionLess compares two dotted versions with the same number of parts.
func versionLess(a, b string) bool {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := range min(len(as), len(bs)) {
		x, _ := strconv.Atoi(as[i])
		y, _ := strconv.Atoi(bs[i])
		if x != y {
			return x < y
		}
	}
	return false
}

// LoadFromRoot loads and validates ToolchainPins from <root>/tools/ci/versions.env.
func LoadFromRoot(root string) (ToolchainPins, error) {
	path := filepath.Join(root, filepath.FromSlash(RelPath))
	raw, err := os.ReadFile(path)
	if err != nil {
		return ToolchainPins{}, fmt.Errorf("cannot read %s: %w", RelPath, err)
	}
	return ParseToolchainPins(string(raw))
}

// MajorMinor returns the X.Y major.minor prefix of a two- or three-part version.
func MajorMinor(version string) (string, error) {
	m := reMajMin.FindStringSubmatch(version)
	if m == nil {
		return "", fmt.Errorf("invalid version %q (want X.Y or X.Y.Z)", version)
	}
	return m[1], nil
}

// GoMajorMinor returns the X.Y major.minor Go version derived from GoVersion.
func (p ToolchainPins) GoMajorMinor() (string, error) {
	return MajorMinor(p.GoVersion)
}

// RustFloorMajorMinor returns the X.Y major.minor Rust MSRV derived from RustFloor.
func (p ToolchainPins) RustFloorMajorMinor() (string, error) {
	return MajorMinor(p.RustFloor)
}

// GolangAlpinePrefix returns the expected "golang:<goMinor>-alpine@" prefix
// derived from GoVersion.
func (p ToolchainPins) GolangAlpinePrefix() (string, error) {
	minor, err := p.GoMajorMinor()
	if err != nil {
		return "", fmt.Errorf("GO_VERSION: %w", err)
	}
	return "golang:" + minor + "-alpine@", nil
}

// IsDigestPinned reports whether imageRef has a full sha256 digest suffix.
func IsDigestPinned(imageRef string) bool {
	return reDigest.MatchString(imageRef)
}
