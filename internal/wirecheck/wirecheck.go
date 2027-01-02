// Package wirecheck is the round-trip check shared by the two wire error
// codecs, ipc and internal/isolate. Each used to be tested against its own
// hand-written list of sentinels, so a sentinel missing from both the codec and
// the list was never noticed. The list here is held to testdata/public_api.txt.
// Only tests import it; it is not part of the public gusset API.
package wirecheck

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/gusset"
)

// exported is every Err variable of package gusset by name.
var exported = map[string]error{
	"ErrBadArg":             gusset.ErrBadArg,
	"ErrBufferBudget":       gusset.ErrBufferBudget,
	"ErrBufferBusy":         gusset.ErrBufferBusy,
	"ErrBufferInFlight":     gusset.ErrBufferInFlight,
	"ErrBufferSealed":       gusset.ErrBufferSealed,
	"ErrClosed":             gusset.ErrClosed,
	"ErrGeneric":            gusset.ErrGeneric,
	"ErrInputTooLarge":      gusset.ErrInputTooLarge,
	"ErrNilBuffer":          gusset.ErrNilBuffer,
	"ErrNilContext":         gusset.ErrNilContext,
	"ErrNilHandle":          gusset.ErrNilHandle,
	"ErrOpcodeNotAllowed":   gusset.ErrOpcodeNotAllowed,
	"ErrPanic":              gusset.ErrPanic,
	"ErrPoisoned":           gusset.ErrPoisoned,
	"ErrShutdown":           gusset.ErrShutdown,
	"ErrShutdownIncomplete": gusset.ErrShutdownIncomplete,
	"ErrTicketBusy":         gusset.ErrTicketBusy,
	"ErrTooManyUncollected": gusset.ErrTooManyUncollected,
	"ErrUnknownTicket":      gusset.ErrUnknownTicket,
}

// Sentinels fails t unless hop, a trip through a codec and its frames, keeps
// what errors.Is reports for every sentinel named in the public_api.txt at
// apiFile and for the two context errors, alone and next to a *gusset.Error.
func Sentinels(t *testing.T, apiFile string, hop func(*testing.T, error) error) {
	t.Helper()
	raw, err := os.ReadFile(apiFile)
	if err != nil {
		t.Fatal(err)
	}
	var listed []string
	for line := range strings.Lines(string(raw)) {
		if name, ok := strings.CutPrefix(strings.TrimSpace(line), "var "); ok && strings.HasPrefix(name, "Err") {
			listed = append(listed, strings.Fields(name)[0])
		}
	}
	slices.Sort(listed)
	if known := slices.Sorted(maps.Keys(exported)); !slices.Equal(listed, known) {
		t.Fatalf("%s lists %v, wirecheck knows %v; add the new sentinel here and to both codecs", apiFile, listed, known)
	}

	all := maps.Clone(exported)
	all["context.Canceled"] = context.Canceled
	all["context.DeadlineExceeded"] = context.DeadlineExceeded
	same := func(t *testing.T, sent error) {
		t.Helper()
		got := hop(t, sent)
		for name, s := range all {
			if want := errors.Is(sent, s); errors.Is(got, s) != want {
				t.Errorf("errors.Is(%v, %s) = %v after the hop, want %v", got, name, !want, want)
			}
		}
	}
	for name, s := range all {
		t.Run(name, func(t *testing.T) {
			same(t, fmt.Errorf("worker: %w", s))
			if _, ok := s.(*gusset.Error); ok {
				return // the wire carries one *gusset.Error, not two
			}
			engine := &gusset.Error{Code: gusset.ErrGeneric.Code, DomainCode: 7, Msg: "engine"}
			same(t, fmt.Errorf("%w: %w", s, engine))
		})
	}
	t.Run("joined", func(t *testing.T) {
		same(t, errors.Join(gusset.ErrShutdown, gusset.ErrInputTooLarge, context.Canceled))
	})
}

// HostOnly fails t unless hostOnly names exactly the exported Err variables
// declared in the package in the working directory. These are not in
// public_api.txt. The host raises them itself, so no codec carries them; a new
// one has to be judged, not left out by default.
func HostOnly(t *testing.T, hostOnly ...string) {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var declared []string
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.VAR {
				continue
			}
			for _, spec := range gen.Specs {
				for _, id := range spec.(*ast.ValueSpec).Names {
					if strings.HasPrefix(id.Name, "Err") {
						declared = append(declared, id.Name)
					}
				}
			}
		}
	}
	slices.Sort(declared)
	slices.Sort(hostOnly)
	if !slices.Equal(declared, hostOnly) {
		t.Errorf("package declares %v, the test lists %v as host-only; carry a new sentinel across the wire or list it", declared, hostOnly)
	}
}
