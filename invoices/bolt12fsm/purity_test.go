package bolt12fsm

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestPuritySubset enforces the package rules of doc.go on the core's
// non-test source: only the imports the protofsm form needs (so no runtime,
// I/O, time or randomness), none of the constructs outside the subset, and
// no way for a transition to reach the world: the environment is a struct
// of plain values whose only method is Name, so a transition can read it
// but cannot call out through it. A violation fails go test.
func TestPuritySubset(t *testing.T) {
	t.Parallel()

	files, err := filepath.Glob("*.go")
	require.NoError(t, err)

	fset := token.NewFileSet()

	var problems []string
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}

		f, err := parser.ParseFile(fset, name, nil, 0)
		require.NoError(t, err)

		problems = append(problems, purityProblems(fset, f)...)
	}

	require.Empty(t, problems)
}

// TestPuritySubsetCatches shows that the checker reports code outside the
// subset, so TestPuritySubset can fail, and that it accepts what the
// protofsm form needs.
func TestPuritySubsetCatches(t *testing.T) {
	t.Parallel()

	src := `package bolt12fsm

import (
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/protofsm"
)

var clock = time.Now

var ErrFine = errors.New("fine")

var errNotSentinel = fmt.Errorf("x")

func generic[T any](v T) T { return v }

func bad(m map[int]int, c chan int, v any) {
	go func() {}()
	defer func() {}()
	select {}
	c <- 1
	<-c
	fmt.Println(m)
	panic(m)
}

func fine(ev Event, _ Environment) (*Transition, error) {
	switch ev.(type) {
	}
	_, _ = ev.(Restart)
	_ = fn.Some(protofsm.EmittedEvent[Event, Effect]{})

	return nil, ErrFine
}

type Environment struct {
	Hash  [32]byte
	Store func() RowLookedUp
	Rows  []RowLookedUp
	Ref   *Holding
}

func (e Environment) Name() string { return fmt.Sprintf("%x", e.Hash) }

func (e Environment) Lookup() RowLookedUp { return RowLookedUp{} }

type Effect interface{ effectSealed() }

type Shortcut interface{ Do() }

func (s *NoSet) ProcessEvent(ev Event, env Environment) (*Transition,
	error) {

	_ = env.Hash

	return nil, nil
}

func (s *Holding) ProcessEvent(ev Event, _ Environment) (*Transition,
	error) {

	return nil, nil
}

func init() {}
`

	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "bad.go", src, 0)
	require.NoError(t, err)

	got := strings.Join(purityProblems(fset, f), "\n")
	for _, want := range []string{
		`import "os"`, `import "time"`, "package-level var clock",
		"package-level var errNotSentinel", "map type",
		"channel type", "type parameters", "go statement", "defer",
		"function literal", "the any interface", "select",
		"channel send", "channel receive", "fmt.Println", "panic",
		"init function", "Environment field Store",
		"Environment field Rows", "Environment field Ref",
		"method Lookup of Environment",
		"interface Shortcut",
	} {
		require.Contains(t, got, want)
	}

	for _, fine := range []string{
		"errors", "fn/v2", "protofsm", "ErrFine", "type switch",
		"type assertion", "the error interface", "fine",
		"interface Effect",
	} {
		require.NotContains(t, got, fine)
	}

	// Reading the environment is fine, and Name is its one method.
	require.NotContains(t, got, "ProcessEvent")
	require.NotContains(t, got, "Environment field Hash")
	require.NotContains(t, got, "method Name")
}

// allowedImports are the only imports of the core: protofsm and its option
// type for the transitions, errors for the sentinel errors, and fmt for the
// String methods of the states.
var allowedImports = map[string]bool{
	`"errors"`: true,
	`"fmt"`:    true,
	`"github.com/lightningnetwork/lnd/fn/v2"`:    true,
	`"github.com/lightningnetwork/lnd/protofsm"`: true,
}

// allowedFmt are the fmt functions the core may call: they format values and
// do no I/O.
var allowedFmt = map[string]bool{
	"Sprintf": true,
	"Sprint":  true,
	"Errorf":  true,
}

// purityProblems returns a description of every construct of f outside the
// subset of doc.go.
//
//nolint:cyclop,gocognit,gocyclo // One case per excluded construct.
func purityProblems(fset *token.FileSet, f *ast.File) []string {
	var problems []string

	report := func(n ast.Node, msg string) {
		problems = append(problems,
			fset.Position(n.Pos()).String()+": "+msg)
	}

	for _, imp := range f.Imports {
		if !allowedImports[imp.Path.Value] {
			report(imp, "import "+imp.Path.Value)
		}
	}

	// declTypes holds the signature of every function declaration and
	// interface method, the places a function type may appear.
	var declTypes []*ast.FuncType

	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.GenDecl:
			if d.Tok == token.TYPE {
				problems = append(problems,
					typeProblems(fset, d)...)
			}
			if d.Tok != token.VAR {
				continue
			}

			for _, spec := range d.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok || isSentinelError(vs) {
					continue
				}

				for _, name := range vs.Names {
					if name.Name == "_" {
						continue
					}
					report(d, "package-level var "+
						name.Name)
				}
			}

		case *ast.FuncDecl:
			declTypes = append(declTypes, d.Type)

			if isEnvironmentMethod(d) && d.Name.Name != "Name" {
				report(d, "method "+d.Name.Name+
					" of Environment")
			}

			if d.Name.Name == "init" && d.Recv == nil {
				report(d, "init function")
			}

			if d.Type.TypeParams != nil {
				report(d, "type parameters")
			}
		}
	}

	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.GoStmt:
			report(n, "go statement")

		case *ast.DeferStmt:
			report(n, "defer")

		case *ast.SelectStmt:
			report(n, "select")

		case *ast.SendStmt:
			report(n, "channel send")

		case *ast.ChanType:
			report(n, "channel type")

		case *ast.MapType:
			report(n, "map type")

		// A method of an interface is a signature, not a value.
		case *ast.InterfaceType:
			for _, m := range n.Methods.List {
				ft, ok := m.Type.(*ast.FuncType)
				if ok {
					declTypes = append(declTypes, ft)
				}
			}

		case *ast.FuncLit:
			report(n, "function literal")

			return false

		case *ast.FuncType:
			if !containsFuncType(declTypes, n) {
				report(n, "function-typed value")
			}

		case *ast.Ident:
			if n.Name == "any" {
				report(n, "the any interface")
			}

		case *ast.TypeSpec:
			if n.TypeParams != nil {
				report(n, "generic type")
			}

		case *ast.CallExpr:
			id, ok := n.Fun.(*ast.Ident)
			if ok && (id.Name == "panic" || id.Name == "recover") {
				report(n, id.Name)
			}

			sel, ok := n.Fun.(*ast.SelectorExpr)
			if !ok {
				break
			}
			pkg, ok := sel.X.(*ast.Ident)
			if ok && pkg.Name == "fmt" &&
				!allowedFmt[sel.Sel.Name] {

				report(n, "fmt."+sel.Sel.Name)
			}

		case *ast.UnaryExpr:
			if n.Op == token.ARROW {
				report(n, "channel receive")
			}
		}

		return true
	})

	return problems
}

// sealedSets are the only interfaces the core declares: the sealed sets of
// its events and of its effects.
var sealedSets = map[string]bool{"Event": true, "Effect": true}

// typeProblems reports a type declaration outside the subset: an interface
// other than a sealed set, and an Environment that is not protofsm's own,
// which has no method a state could call.
func typeProblems(fset *token.FileSet, d *ast.GenDecl) []string {
	var problems []string
	for _, spec := range d.Specs {
		ts, ok := spec.(*ast.TypeSpec)
		if !ok {
			continue
		}

		pos := fset.Position(ts.Pos()).String()
		if _, ok := ts.Type.(*ast.InterfaceType); ok &&
			!sealedSets[ts.Name.Name] {

			problems = append(problems, pos+": interface "+
				ts.Name.Name)
		}

		if ts.Name.Name != "Environment" {
			continue
		}
		st, ok := ts.Type.(*ast.StructType)
		if ts.Assign.IsValid() || !ok {
			problems = append(problems, pos+": an Environment "+
				"that is not a struct of values")

			continue
		}
		for _, field := range st.Fields.List {
			if isValueType(field.Type) {
				continue
			}
			for _, name := range field.Names {
				problems = append(problems, pos+
					": Environment field "+name.Name+
					" is not a plain value")
			}
		}
	}

	return problems
}

// isValueType reports whether a field type of the Environment is a plain
// value: a named type or an array of one. Function, channel, map, interface,
// pointer and slice types, and types of other packages, could reach or share
// state outside the transition, so they are not.
func isValueType(t ast.Expr) bool {
	switch t := t.(type) {
	case *ast.Ident:
		return true

	case *ast.ArrayType:
		return t.Len != nil && isValueType(t.Elt)

	default:
		return false
	}
}

// isEnvironmentMethod reports whether d is a method of the Environment.
func isEnvironmentMethod(d *ast.FuncDecl) bool {
	if d.Recv == nil || len(d.Recv.List) != 1 {
		return false
	}

	recv := d.Recv.List[0].Type
	if star, ok := recv.(*ast.StarExpr); ok {
		recv = star.X
	}
	id, ok := recv.(*ast.Ident)

	return ok && id.Name == "Environment"
}

// containsFuncType reports whether ft is one of the declared signatures.
func containsFuncType(decls []*ast.FuncType, ft *ast.FuncType) bool {
	for _, d := range decls {
		if d == ft {
			return true
		}
	}

	return false
}

// isSentinelError reports whether vs declares exported errors made with
// errors.New, the one kind of package-level variable the core has.
func isSentinelError(vs *ast.ValueSpec) bool {
	if len(vs.Names) != len(vs.Values) {
		return false
	}

	for i, v := range vs.Values {
		if !strings.HasPrefix(vs.Names[i].Name, "Err") {
			return false
		}

		call, ok := v.(*ast.CallExpr)
		if !ok {
			return false
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return false
		}
		pkg, ok := sel.X.(*ast.Ident)
		if !ok || pkg.Name != "errors" || sel.Sel.Name != "New" {
			return false
		}
	}

	return true
}
