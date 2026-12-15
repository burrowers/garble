package ssa2ast

import (
	"bytes"
	"go/ast"
	"go/format"
	"go/token"
	"go/types"
	"testing"

	"github.com/go-quicktest/qt"
)

const typesSrc = `package main

import (
	"io"
	"time"
)

type localNamed bool

type embedStruct struct {
	int
}

type genericStruct[K comparable, V int64 | float64] struct {
	int
}

type exampleStruct struct {
	embedStruct

	// *types.Array
	array  [3]int
	array2 [0]int

	// *types.Basic
	bool              // anonymous
	string     string "test:\"tag\""
	int        int
	int8       int8
	int16      int16
	int32      int32
	int64      int64
	uint       uint
	uint8      uint8
	uint16     uint16
	uint32     uint32
	uint64     uint64
	uintptr    uintptr
	byte       byte
	rune       rune
	float32    float32
	float64    float64
	complex64  complex64
	complex128 complex128

	// *types.Chan
	chanSendRecv chan struct{}
	chanRecv     <-chan struct{}
	chanSend     chan<- struct{}

	// *types.Interface
	interface1 interface{}
	interface2 interface{ io.Reader }
	interface3 interface{ Dummy(int) bool }
	interface4 interface {
		io.Reader
		io.ByteReader
		Dummy(int) bool
	}

	// *types.Map
	strMap map[string]string

	// *types.Named
	localNamed    localNamed
	importedNamed time.Month

	// *types.Pointer
	pointer1 *string
	pointer2 **string

	// *types.Signature
	func1 func(int, int) int
	func2 func(a int, b int, varargs ...struct{ string }) (res int)

	// *types.Slice
	slice1 []int
	slice2 [][]int

	// generics
	generic genericStruct[genericStruct[genericStruct[bool, int64], int64], int64]
}
`

func TestTypeToExpr(t *testing.T) {
	f, _, info, _ := mustParseAndTypeCheckFile(typesSrc)
	name, structAst := findStruct(f, "exampleStruct")
	obj := info.Defs[name]
	fc := &TypeConverter{resolver: defaultImportNameResolver}
	convAst, err := fc.Convert(obj.Type().Underlying())
	qt.Assert(t, qt.IsNil(err))

	structConvAst := convAst.(*ast.StructType)
	qt.Assert(t, qt.CmpEquals(structConvAst, structAst, astCmpOpt))
}

func TestConvertLocalType(t *testing.T) {
	_, _, info, _ := mustParseAndTypeCheckFile(`package main

func f() {
	if true {
		type local struct{ X int }
		var _ local
	}
}
`)

	var localType *types.Named
	for _, obj := range info.Defs {
		if tn, ok := obj.(*types.TypeName); ok && tn.Name() == "local" {
			localType = tn.Type().(*types.Named)
		}
	}
	if localType == nil {
		t.Fatal("local type not found")
	}

	fc := &TypeConverter{resolver: defaultImportNameResolver}
	convAst, err := fc.Convert(localType)
	qt.Assert(t, qt.IsNil(err))

	// Local (function/block-scoped) types are inlined to their underlying
	// type, since the name is not emitted in the converted output.
	structAst, ok := convAst.(*ast.StructType)
	if !ok {
		t.Fatalf("Convert(local type) = %T, want *ast.StructType (inlined)", convAst)
	}
	qt.Assert(t, qt.Equals(len(structAst.Fields.List), 1))
	qt.Assert(t, qt.Equals(structAst.Fields.List[0].Names[0].Name, "X"))
}

func TestWritesExact(t *testing.T) {
	other := types.NewPackage("example.com/other", "other")
	newNamed := func(name string, underlying types.Type, scope *types.Scope) *types.Named {
		obj := types.NewTypeName(token.NoPos, other, name, nil)
		scope.Insert(obj)
		return types.NewNamed(obj, underlying, nil)
	}
	basicRank := newNamed("rank", types.Typ[types.Int], other.Scope())
	blob := newNamed("blob", types.NewSlice(types.Typ[types.Uint8]), other.Scope())
	cell := newNamed("cell", types.NewStruct([]*types.Var{
		types.NewVar(token.NoPos, other, "N", types.Typ[types.Int]),
	}, nil), other.Scope())
	exported := newNamed("Exported", types.NewSlice(basicRank), other.Scope())
	// A named type declared in a function or block scope is written as its
	// underlying type, so it is only as exact as that underlying type.
	localScope := types.NewScope(other.Scope(), token.NoPos, token.NoPos, "func")
	localSlice := newNamed("local", types.NewSlice(types.Typ[types.Int]), localScope)
	localRankSlice := newNamed("localRank", types.NewSlice(basicRank), localScope)
	recursive := newNamed("recursive", nil, localScope)
	recursive.SetUnderlying(types.NewSlice(recursive))
	box := newNamed("Box", types.NewStruct(nil, nil), other.Scope())
	box.SetTypeParams([]*types.TypeParam{types.NewTypeParam(types.NewTypeName(token.NoPos, other, "T", nil), types.Universe.Lookup("any").Type())})
	rankBox, err := types.Instantiate(nil, box, []types.Type{basicRank}, true)
	qt.Assert(t, qt.IsNil(err))

	tc := &TypeConverter{resolver: defaultImportNameResolver}
	for _, test := range []struct {
		name string
		typ  types.Type
		want bool
	}{
		{"basic", types.Typ[types.Int], true},
		{"exported named slice of an unexported element", exported, true},
		{"slice", types.NewSlice(types.Typ[types.Int]), true},
		{"array of an unexported basic type", types.NewArray(basicRank, 2), false},
		{"slice of an unexported basic type", types.NewSlice(basicRank), false},
		{"unexported named basic type", basicRank, false},
		{"unexported named slice type", blob, false},
		{"struct with an unexported field type", types.NewStruct([]*types.Var{
			types.NewVar(token.NoPos, other, "L", basicRank),
		}, nil), false},
		{"unexported named struct of writable fields", cell, false},
		{"local named slice", localSlice, true},
		{"recursive local slice", recursive, false},
		{"exported type with unexported argument", rankBox, false},
		{"array of local slices", types.NewArray(localSlice, 2), true},
		{"array of local slices of a foreign rank", types.NewArray(localRankSlice, 2), false},
		{"local named slice of an unexported element", localRankSlice, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			qt.Assert(t, qt.Equals(tc.writesExact(test.typ), test.want))
		})
	}
}

func TestConvertVar(t *testing.T) {
	other := types.NewPackage("example.com/other", "other")
	newNamed := func(name string, underlying types.Type) *types.Named {
		obj := types.NewTypeName(token.NoPos, other, name, nil)
		other.Scope().Insert(obj)
		return types.NewNamed(obj, underlying, nil)
	}

	byteSlice := types.NewSlice(types.Typ[types.Uint8])
	blob := newNamed("blob", byteSlice)
	cell := newNamed("cell", types.NewStruct([]*types.Var{
		types.NewVar(token.NoPos, other, "N", types.Typ[types.Int]),
	}, nil))
	// holds has a field of a type that cannot be written either, so its whole
	// underlying type cannot be written.
	holds := newNamed("holds", types.NewStruct([]*types.Var{
		types.NewVar(token.NoPos, other, "B", blob),
	}, nil))
	methoded := newNamed("methoded", byteSlice)
	methoded.AddMethod(types.NewFunc(token.NoPos, other, "Size", types.NewSignatureType(
		types.NewVar(token.NoPos, other, "", types.NewPointer(methoded)),
		nil, nil, nil,
		types.NewTuple(types.NewVar(token.NoPos, other, "", types.Typ[types.Int])),
		false,
	)))
	// valueMethoded implements its interface with a value receiver, so its
	// methods are in the method set of the value that crosses the blocks.
	valueMethoded := newNamed("valueMethoded", byteSlice)
	valueMethoded.AddMethod(types.NewFunc(token.NoPos, other, "Size", types.NewSignatureType(
		types.NewVar(token.NoPos, other, "", valueMethoded),
		nil, nil, nil,
		types.NewTuple(types.NewVar(token.NoPos, other, "", types.Typ[types.Int])),
		false,
	)))
	genericMethoded := newNamed("genericMethoded", byteSlice)
	genericMethoded.AddMethod(types.NewFunc(token.NoPos, other, "Size", types.NewSignatureType(
		types.NewVar(token.NoPos, other, "", genericMethoded),
		nil, nil, nil,
		types.NewTuple(types.NewVar(token.NoPos, other, "", types.Typ[types.Int])),
		false,
	)))
	typeParam := types.NewTypeParam(types.NewTypeName(token.NoPos, other, "T", nil), types.Universe.Lookup("any").Type())
	genericMethoded.AddMethod(types.NewFunc(token.NoPos, other, "Echo", types.NewSignatureType(
		types.NewVar(token.NoPos, other, "", genericMethoded),
		nil, []*types.TypeParam{typeParam},
		types.NewTuple(types.NewVar(token.NoPos, other, "v", typeParam)),
		types.NewTuple(types.NewVar(token.NoPos, other, "", typeParam)),
		false,
	)))
	exported := newNamed("Exported", byteSlice)
	basicRank := newNamed("rank", types.Typ[types.Int])
	ptrCell := types.NewPointer(cell)
	rankSlice := types.NewSlice(basicRank)

	tc := &TypeConverter{resolver: defaultImportNameResolver}
	for _, test := range []struct {
		name    string
		typ     types.Type
		uses    VarUses
		want    string
		wantErr bool
	}{
		{"unexported slice without methods", blob, VarUses{}, "[]uint8", false},
		// A method with its own type parameters cannot be part of an interface,
		// so the emulated interface omits it when the value only calls the
		// ordinary methods.
		{"unexported type with a generic method", genericMethoded, VarUses{MethodSet: true}, "interface {\n\tSize() int\n}", false},
		// Calling the generic method has no writable declaration: no interface
		// can declare the method, and the underlying type has no methods.
		{"generic method called", genericMethoded, VarUses{MethodSet: true, GenericMethod: true}, "", true},
		{"unexported struct of writable fields", cell, VarUses{}, "struct {\n\tN int\n}", false},
		{"unexported type with a value-receiver method", valueMethoded, VarUses{}, "interface {\n\tSize() int\n}", false},
		{"unexported type with a pointer-receiver method", methoded, VarUses{}, "[]uint8", false},
		{"unexported struct holding an unexported type", holds, VarUses{}, "", true},
		{"unexported basic type", basicRank, VarUses{}, "", true},
		{"pointer to an unexported struct", ptrCell, VarUses{}, "", true},
		{"slice of an unexported basic type", rankSlice, VarUses{}, "", true},
		{"exported type", exported, VarUses{}, "other.Exported", false},
		// A value-receiver method set forces the emulated interface only when a
		// use needs it. A group used only for len, indexing, slicing, ranging or
		// argument passing keeps the underlying type, which is the declaration
		// those operations typecheck against.
		{"value-receiver method used concretely", valueMethoded, VarUses{Concrete: true}, "[]uint8", false},
		{"value-receiver method used only for its method set", valueMethoded, VarUses{MethodSet: true}, "interface {\n	Size() int\n}", false},
		// A concrete use that an interface value also supports, such as a
		// comparison, does not stop the interface from keeping the method set.
		{"value-receiver method with a use an interface supports", valueMethoded, VarUses{MethodSet: true, Concrete: true}, "interface {\n	Size() int\n}", false},
		// A use of the value's structure cannot work on the interface, and the
		// underlying type has no method set, so no declaration serves the group
		// and the conversion has to fail closed instead of emitting one that
		// only half of the uses typecheck against.
		{"value-receiver method set and structure", valueMethoded, VarUses{MethodSet: true, Concrete: true, Structural: true}, "", true},
		{"slice without methods used concretely", blob, VarUses{Concrete: true}, "[]uint8", false},
		{"slice without methods used for its structure", blob, VarUses{Concrete: true, Structural: true}, "[]uint8", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			expr, err := tc.ConvertVar(test.typ, test.uses)
			if test.wantErr {
				qt.Assert(t, qt.ErrorIs(err, ErrUnwritableVarType))
				qt.Assert(t, qt.IsNil(expr))
				return
			}
			qt.Assert(t, qt.IsNil(err))
			qt.Assert(t, qt.Equals(exprString(t, expr), test.want))
		})
	}

	expr, err := tc.Convert(genericMethoded)
	qt.Assert(t, qt.IsNil(err))
	qt.Assert(t, qt.Equals(exprString(t, expr), "interface {\n\tSize() int\n}"))
}

func exprString(t *testing.T, expr ast.Expr) string {
	t.Helper()
	var buf bytes.Buffer
	qt.Assert(t, qt.IsNil(format.Node(&buf, token.NewFileSet(), expr)))
	return buf.String()
}

func TestConvertLocalGenericType(t *testing.T) {
	_, _, info, _ := mustParseAndTypeCheckFile(`package main

func f() {
	type pair[T any] struct{ a, b T }
	var p pair[int]
	_ = p
}
`)

	var pairType *types.Named
	for _, obj := range info.Defs {
		if v, ok := obj.(*types.Var); ok && v.Name() == "p" {
			pairType = v.Type().(*types.Named)
		}
	}
	if pairType == nil {
		t.Fatal("pair type not found")
	}

	fc := &TypeConverter{resolver: defaultImportNameResolver}
	convAst, err := fc.Convert(pairType)
	qt.Assert(t, qt.IsNil(err))

	// The instantiated type's type arguments must be substituted into the
	// inlined underlying type; the generic type parameter T is out of scope.
	structAst, ok := convAst.(*ast.StructType)
	if !ok {
		t.Fatalf("Convert(pair[int]) = %T, want *ast.StructType (inlined)", convAst)
	}
	qt.Assert(t, qt.Equals(len(structAst.Fields.List), 2))
	for _, f := range structAst.Fields.List {
		qt.Assert(t, qt.Equals(f.Type.(*ast.Ident).Name, "int"))
	}
}
