package lessonturn

import (
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// TestLessonTurnFilesHaveOnlyToolFreeDependencies enforces the boundary that
// makes the lesson turn unable to act: its files import no board, repository,
// Kubernetes, GitHub or git package, and can write no file.
func TestLessonTurnFilesHaveOnlyToolFreeDependencies(t *testing.T) {
	allowed := map[string]map[string]bool{
		"contract.go": {},
		"model.go": {
			"bytes": true, "context": true, "encoding/json": true, "errors": true,
			"fmt": true, "io": true, "net/http": true, "strings": true, "time": true,
		},
		"candidate.go": {
			"bytes": true, "encoding/json": true, "fmt": true, "io": true,
			"strings": true, "unicode": true, "unicode/utf8": true,
			"github.com/agentarchdev/agentarch/internal/credscan": true,
			"github.com/agentarchdev/agentarch/internal/lesson":   true,
		},
		"turn.go": {
			"context": true, "errors": true, "fmt": true, "log/slog": true,
			"strings": true, "time": true, "unicode": true,
			"github.com/agentarchdev/agentarch/internal/credscan": true,
			"github.com/agentarchdev/agentarch/internal/litellm":  true,
		},
	}
	for file, allow := range allowed {
		t.Run(file, func(t *testing.T) {
			parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.ImportsOnly)
			if err != nil {
				t.Fatalf("parse %s: %v", file, err)
			}
			for _, spec := range parsed.Imports {
				path := strings.Trim(spec.Path.Value, `"`)
				if !allow[path] {
					t.Fatalf("%s imports %q, outside the tool-free allow-list", file, path)
				}
				for _, forbidden := range []string{
					"internal/board", "internal/factory", "internal/prread",
					"internal/rejection", "internal/runmeta", "internal/gitcred",
					"github.com/google/go-github", "k8s.io", "os/exec",
				} {
					if strings.Contains(path, forbidden) {
						t.Fatalf("%s imports forbidden dependency %q", file, path)
					}
				}
			}
		})
	}
}

func TestTurnActivityStructCarriesOnlyModelKeysClockAndLogger(t *testing.T) {
	typ := reflect.TypeOf(Turn{})
	if typ.NumField() != 4 {
		t.Fatalf("Turn has %d fields, want exactly model, keys, clock and logger", typ.NumField())
	}
	allowedFields := map[string]bool{
		"Model": true, "Keys": true, "Now": true, "Logger": true,
	}
	for i := 0; i < typ.NumField(); i++ {
		name := typ.Field(i).Name
		if !allowedFields[name] {
			t.Fatalf("Turn field %q is outside the model/key/clock/logger boundary", name)
		}
	}

	parsed, err := parser.ParseFile(token.NewFileSet(), "turn.go", nil, 0)
	if err != nil {
		t.Fatalf("parse turn.go: %v", err)
	}
	var methods []string
	for _, decl := range parsed.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv == nil {
			continue
		}
		methods = append(methods, fn.Name.Name)
	}
	sort.Strings(methods)
	if strings.Join(methods, ",") != "LessonTurn,now,pricedSpend" {
		t.Fatalf("Turn methods = %v, want only LessonTurn, the spend helper and the clock helper", methods)
	}
}
