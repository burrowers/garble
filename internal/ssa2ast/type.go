package ssa2ast

import (
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strconv"
	"strings"
)

// ErrUnwritableVarType reports a value that has to survive a block boundary but
// whose type the converted function-level declaration cannot write. A value of a
// named type is assignable only to its own type, to an unnamed type with an
// identical underlying type, or to an interface it implements, and an unexported
// type of another package can be written as none of the first two.
var ErrUnwritableVarType = errors.New("type cannot be written from another package, and no unnamed equivalent is assignable")

type TypeConverter struct {
	resolver ImportNameResolver
	// renameBinding gives the generated spelling of a function-scope binding.
	// The converted declaration keeps user parameter, result and type
	// parameter names, which can shadow a predeclared identifier that the
	// generated body references. nil leaves binding names unchanged.
	renameBinding func(string) string
}

func NewTypeConverted(resolver ImportNameResolver) *TypeConverter {
	return &TypeConverter{resolver: resolver}
}

func (tc *TypeConverter) bindingName(name string) string {
	if tc.renameBinding != nil {
		return tc.renameBinding(name)
	}
	return name
}

// canName reports whether Convert writes typ as the named type itself, rather
// than as a substitute such as its underlying type or an emulated interface for
// an unexported type of another package.
func (tc *TypeConverter) canName(typ types.Type) bool {
	switch typ := typ.(type) {
	case *types.Alias:
		// Predeclared aliases such as any keep the spelling of their
		// underlying type.
		obj := typ.Obj()
		if obj.Pkg() == nil {
			return false
		}
		if obj.Parent() != obj.Pkg().Scope() {
			return false
		}
		return tc.resolver(obj.Pkg()) == nil || token.IsExported(obj.Name())
	case *types.Named:
		obj := typ.Obj()
		if obj.Pkg() != nil && obj.Parent() != obj.Pkg().Scope() {
			return false
		}
		return tc.resolver(obj.Pkg()) == nil || token.IsExported(obj.Name())
	}
	return false
}

// aliasExpr writes an alias declared at package scope through its own name.
// A local alias or an alias of another package that is not exported has no
// name the converted file can use and returns a nil expression.
func (tc *TypeConverter) aliasExpr(alias *types.Alias) (ast.Expr, error) {
	obj := alias.Obj()
	if obj.Pkg() == nil || obj.Parent() != obj.Pkg().Scope() {
		return nil, nil
	}
	var namedExpr ast.Expr
	if pkgIdent := tc.resolver(obj.Pkg()); pkgIdent != nil {
		if !token.IsExported(obj.Name()) {
			return nil, nil
		}
		namedExpr = &ast.SelectorExpr{X: pkgIdent, Sel: ast.NewIdent(obj.Name())}
	} else {
		namedExpr = ast.NewIdent(obj.Name())
	}
	return tc.withTypeArgs(namedExpr, alias.TypeArgs())
}

// withTypeArgs applies the type arguments of a generic named type or alias to
// its name.
func (tc *TypeConverter) withTypeArgs(namedExpr ast.Expr, typeParams *types.TypeList) (ast.Expr, error) {
	if typeParams == nil || typeParams.Len() == 0 {
		return namedExpr, nil
	}
	if typeParams.Len() == 1 {
		typeParamExpr, err := tc.Convert(typeParams.At(0))
		if err != nil {
			return nil, err
		}
		return &ast.IndexExpr{X: namedExpr, Index: typeParamExpr}, nil
	}
	genericExpr := &ast.IndexListExpr{X: namedExpr}
	for i := range typeParams.Len() {
		typeArgs := typeParams.At(i)
		typeParamExpr, err := tc.Convert(typeArgs)
		if err != nil {
			return nil, err
		}
		genericExpr.Indices = append(genericExpr.Indices, typeParamExpr)
	}
	return genericExpr, nil
}

// VarUses reports how the values that share a cross-block declaration are used.
// One declaration has to keep every operation of the group, and the operations
// split into two kinds that a substitute type can only keep one of: a use that
// needs the value's method set, and a use that needs its own type or its
// underlying type. ConvertVar picks the substitute from this information
// instead of from the type alone.
//
// A group that needs both kinds has no substitute at all: the emulated
// interface of an unexported type has no length, elements or fields, and the
// underlying type has no method set. ConvertVar fails closed for that group
// rather than emitting a declaration only half of its uses typecheck against.
type VarUses struct {
	// MethodSet reports a use that needs the value's method set: a call of
	// one of its methods, a method value, or a conversion of the value to an
	// interface, which the underlying type would change the dynamic type of.
	MethodSet bool
	// Concrete reports a use that needs the value's own or underlying type:
	// len, cap, indexing, slicing, ranging, append, copy, field access,
	// comparisons, or passing the value where the underlying type is wanted.
	Concrete bool
	// Exact reports the subset of Concrete that cannot work on the emulated
	// interface at all, because it needs the value's exact type or its
	// structure rather than an operation an interface value also supports: a
	// typed argument or assignment, an ordered comparison, arithmetic, a
	// conversion, a boolean condition, a send, a return, or reading the
	// value's length, elements, fields or the range it spans. A group that
	// needs both the exact type and the method set has no writable
	// declaration: the underlying type has no methods, and the interface has
	// neither the exact type nor the structure.
	//
	// Exact is not set for comparing the value with another value of its own
	// type, which an interface value compares exactly, or with nil when the
	// value's own type is an interface. Comparing a non-interface nil-able
	// value with nil needs its exact type: an interface holding a typed nil is
	// not nil, so the emulated interface would silently change the result and
	// a group with both that comparison and the method set fails closed.
	Exact bool
	// GenericMethod reports a use that calls a method with type parameters of
	// its own. An interface method cannot declare them, so the emulated
	// interface cannot carry the call and the group fails closed.
	GenericMethod bool
}

// ConvertVar converts the type of a variable declared by the converted
// function body, rather than the type of an expression inside it.
//
// A cross-block variable holds every operation its SSA value supports, not
// only method calls, so the declaration has to keep the value assignable. A
// value of a named type is assignable to its own type, to an interface it
// implements, and to an unnamed type with an identical underlying type. The
// first is unavailable for a type of another package that is not exported, and
// the second keeps only the exported methods, which loses len, indexing,
// slicing, ranging, field access and argument passing. The third is the useful
// substitute where it exists: an unexported method cannot be called from
// another package anyway, and a value of the named type is assignable to an
// unnamed type with the same structure.
//
// Where none of the three can be written the conversion fails with an
// ErrUnwritableVarType error naming the type. A named basic type is the clearest
// example: every predeclared basic type is a named type too, so the value is not
// assignable to the underlying type that could be written for it. Emitting the
// substituted declaration anyway would leave a typecheck error in the generated
// source that no longer mentions the value's type.
func (tc *TypeConverter) ConvertVar(typ types.Type, uses VarUses) (ast.Expr, error) {
	declared, ok := tc.varType(typ, uses)
	if !ok {
		return nil, fmt.Errorf("type %s: %w", typ, ErrUnwritableVarType)
	}
	return tc.Convert(declared)
}

// varType reports the type to declare for a cross-block variable of typ, and
// whether the converted source can declare one at all. It tries the type
// itself first, then the substitutes that keep as much of the value as the
// generated file can express.
func (tc *TypeConverter) varType(typ types.Type, uses VarUses) (types.Type, bool) {
	candidates := []types.Type{typ}
	// SSA keeps no alias spelling for a register value, so a local variable
	// declared through an exported alias of a foreign unexported named type
	// reaches this function as the unexported right-hand side. The alias is
	// identical to it and the converted file can name it, so prefer it over
	// the substitutes below.
	if !tc.spellable(typ) {
		if alias := exportedAlias(typ); alias != nil && tc.spellable(alias) && types.AssignableTo(typ, alias) {
			return alias, true
		}
	}
	if named, ok := types.Unalias(typ).(*types.Named); ok {
		obj := named.Obj()
		switch {
		case tc.canName(typ):
			// Written as itself, which the candidate above already covers.
		case obj.Pkg() == nil || obj.Parent() != obj.Pkg().Scope():
			// A named type declared in a local (function or block) scope is
			// not part of the converted output, so Convert writes its
			// underlying type.
			candidates = append(candidates, named.Underlying())
		default:
			// An unexported type of another package. The interface of its
			// exported methods keeps the method calls, but only when the
			// value implements it, which a pointer-receiver method alone does
			// not. It also replaces every other operation the value supports,
			// so it is only the declaration of a group whose values are not
			// used for anything but their method set; a group used any other
			// way takes the underlying type, which is writable and
			// assignable, and keeps len, indexing, slicing, ranging, field
			// access and argument passing.
			//
			// A group whose values are used through the method set and also
			// through their exact type or structure is the one shape neither
			// substitute can serve: the interface has no exact type, length,
			// elements or fields, and the underlying type has no method set.
			// Emitting the interface anyway left a typecheck error in the
			// generated source on a variable name the user never wrote, so
			// this group fails closed with ErrUnwritableVarType like the
			// other shapes the file cannot express.
			if uses.GenericMethod {
				return nil, false
			}
			iface := exportedMethodInterface(named)
			if iface.NumMethods() > 0 {
				if uses.MethodSet && uses.Exact {
					return nil, false
				}
				if uses.MethodSet || !uses.Concrete {
					candidates = append(candidates, iface)
				}
			}
			candidates = append(candidates, named.Underlying())
		}
	}
	for _, candidate := range candidates {
		// Convert has to write the declared type as itself, and the value of
		// the SSA type has to stay assignable to it. Both fail together for
		// the shapes of this class that the type system does not let the
		// generated file express, such as a named basic type or a pointer to
		// an unexported struct of another package.
		if tc.spellable(candidate) && types.AssignableTo(typ, candidate) {
			return candidate, true
		}
	}
	return nil, false
}

// isGenericMethod reports whether method declares type parameters of its own.
// An interface method cannot declare them, so an emulated interface has to
// omit such a method.
func isGenericMethod(method *types.Func) bool {
	return method.Signature().TypeParams().Len() > 0
}

// exportedMethodInterface reports the interface of a named type's exported
// non-generic methods, which is empty when it has none.
func exportedMethodInterface(named *types.Named) *types.Interface {
	var methods []*types.Func
	for i := range named.NumMethods() {
		method := named.Method(i)
		if !token.IsExported(method.Name()) || isGenericMethod(method) {
			continue
		}
		// An interface method carries no receiver, and the assignability
		// check that consumes this interface needs one that does not.
		sig := method.Type().(*types.Signature)
		methods = append(methods, types.NewFunc(method.Pos(), method.Pkg(), method.Name(),
			types.NewSignatureType(nil, nil, nil, sig.Params(), sig.Results(), sig.Variadic())))
	}
	return types.NewInterfaceType(methods, nil).Complete()
}

// exportedAlias reports a package-level exported alias of the package that
// declares a named type reachable from typ, when the alias is identical to typ
// itself. SSA values carry the unaliased named type, so this recovers a
// writable spelling for a value whose source declaration used such an alias.
func exportedAlias(typ types.Type) types.Type {
	var pkgs []*types.Package
	seenPkg := make(map[*types.Package]bool)
	seenType := make(map[types.Type]bool)
	var walk func(types.Type)
	walk = func(t types.Type) {
		if t == nil || seenType[t] {
			return
		}
		seenType[t] = true
		if alias, ok := t.(*types.Alias); ok {
			for i := range alias.TypeArgs().Len() {
				walk(alias.TypeArgs().At(i))
			}
			walk(types.Unalias(alias))
			return
		}
		switch t := t.(type) {
		case *types.Named:
			if pkg := t.Obj().Pkg(); pkg != nil && !seenPkg[pkg] {
				seenPkg[pkg] = true
				pkgs = append(pkgs, pkg)
			}
			for i := range t.TypeArgs().Len() {
				walk(t.TypeArgs().At(i))
			}
		case *types.Pointer:
			walk(t.Elem())
		case *types.Slice:
			walk(t.Elem())
		case *types.Array:
			walk(t.Elem())
		case *types.Map:
			walk(t.Key())
			walk(t.Elem())
		case *types.Chan:
			walk(t.Elem())
		case *types.Tuple:
			for i := range t.Len() {
				walk(t.At(i).Type())
			}
		case *types.Signature:
			walk(t.Params())
			walk(t.Results())
		case *types.Struct:
			for i := range t.NumFields() {
				walk(t.Field(i).Type())
			}
		case *types.Interface:
			for i := range t.NumEmbeddeds() {
				walk(t.EmbeddedType(i))
			}
			for i := range t.NumExplicitMethods() {
				walk(t.ExplicitMethod(i).Type())
			}
		case *types.Union:
			for i := range t.Len() {
				walk(t.Term(i).Type())
			}
		}
	}
	walk(typ)
	slices.SortFunc(pkgs, func(a, b *types.Package) int {
		return strings.Compare(a.Path(), b.Path())
	})
	for _, pkg := range pkgs {
		scope := pkg.Scope()
		for _, name := range scope.Names() {
			tn, ok := scope.Lookup(name).(*types.TypeName)
			if !ok || !tn.IsAlias() || !tn.Exported() {
				continue
			}
			alias, ok := tn.Type().(*types.Alias)
			if !ok || alias.TypeParams().Len() != 0 {
				continue
			}
			if types.Identical(typ, alias) {
				return alias
			}
		}
	}
	return nil
}

// Writable reports whether Convert writes typ as itself when the converted file
// belongs to pkg, without substituting an underlying type or an emulated
// interface anywhere inside it. A caller that uses the result as a conversion
// target rather than as a declaration needs this check: an emulated interface is
// not assignable back to the type it emulates, so converting into it produces a
// value of the wrong type. Unlike spellable it answers from pkg rather than from
// the import resolver, so asking whether a candidate is usable does not add an
// import to the generated file.
func (tc *TypeConverter) Writable(pkg *types.Package, typ types.Type) bool {
	return spellableAs(typ, func(typ types.Type) bool {
		switch typ := typ.(type) {
		case *types.Alias:
			obj := typ.Obj()
			if obj.Pkg() == nil || obj.Parent() != obj.Pkg().Scope() {
				return false
			}
			return obj.Pkg() == pkg || token.IsExported(obj.Name())
		case *types.Named:
			obj := typ.Obj()
			if obj.Pkg() != nil && obj.Parent() != obj.Pkg().Scope() {
				return false
			}
			return obj.Pkg() == nil || obj.Pkg() == pkg || token.IsExported(obj.Name())
		}
		return false
	})
}

// writesExact checks the type written inside new. Convert expands local
// named types wherever they occur, but substituting an interface for a
// foreign type would change the allocation's element type.
func (tc *TypeConverter) writesExact(typ types.Type) bool {
	var expanding []*types.Named
	var checkName func(types.Type) bool
	checkName = func(t types.Type) bool {
		switch t := t.(type) {
		case *types.Alias:
			obj := t.Obj()
			if obj.Pkg() == nil || obj.Parent() != obj.Pkg().Scope() {
				return false
			}
			if !tc.canName(t) {
				return false
			}
			for i := range t.TypeArgs().Len() {
				if !spellableAs(t.TypeArgs().At(i), checkName) {
					return false
				}
			}
			return true
		case *types.Named:
			named := t
			obj := named.Obj()
			if obj.Pkg() != nil && obj.Parent() != obj.Pkg().Scope() {
				// A recursive local type has no finite anonymous spelling.
				if slices.Contains(expanding, named) {
					return false
				}
				expanding = append(expanding, named)
				ok := spellableAs(named.Underlying(), checkName)
				expanding = expanding[:len(expanding)-1]
				return ok
			}
			if !tc.canName(named) {
				return false
			}
			for i := range named.TypeArgs().Len() {
				if !spellableAs(named.TypeArgs().At(i), checkName) {
					return false
				}
			}
			return true
		}
		return false
	}
	return spellableAs(typ, checkName)
}

// spellable reports whether Convert writes typ as itself, without substituting
// an underlying type or an emulated interface anywhere inside it.
func (tc *TypeConverter) spellable(typ types.Type) bool {
	return spellableAs(typ, tc.canName)
}

func spellableAs(typ types.Type, canName func(types.Type) bool) bool {
	if alias, ok := typ.(*types.Alias); ok {
		if alias.Obj().Pkg() != nil {
			if canName(alias) {
				return true
			}
			// Convert expands a local or foreign unexported alias through
			// its right-hand side.
			return spellableAs(alias.Rhs(), canName)
		}
		typ = types.Unalias(alias)
	}
	switch typ := types.Unalias(typ).(type) {
	case *types.Basic:
		return true
	case *types.Named:
		return canName(typ)
	case *types.Array:
		return spellableAs(typ.Elem(), canName)
	case *types.Chan:
		return spellableAs(typ.Elem(), canName)
	case *types.Interface:
		for i := range typ.NumEmbeddeds() {
			if !spellableAs(typ.EmbeddedType(i), canName) {
				return false
			}
		}
		for i := range typ.NumExplicitMethods() {
			if !spellableAs(typ.ExplicitMethod(i).Type(), canName) {
				return false
			}
		}
		return true
	case *types.Map:
		return spellableAs(typ.Key(), canName) && spellableAs(typ.Elem(), canName)
	case *types.Pointer:
		return spellableAs(typ.Elem(), canName)
	case *types.Signature:
		if typeParams := typ.TypeParams(); typeParams != nil {
			for i := range typeParams.Len() {
				// Convert writes the underlying type of the constraint.
				if !spellableAs(typeParams.At(i).Constraint().Underlying(), canName) {
					return false
				}
			}
		}
		return spellableTupleAs(typ.Params(), canName) && spellableTupleAs(typ.Results(), canName)
	case *types.TypeParam:
		// Convert writes the type parameter's own name.
		return true
	case *types.Union:
		for i := range typ.Len() {
			if !spellableAs(typ.Term(i).Type(), canName) {
				return false
			}
		}
		return true
	case *types.Slice:
		return spellableAs(typ.Elem(), canName)
	case *types.Struct:
		for i := range typ.NumFields() {
			if !spellableAs(typ.Field(i).Type(), canName) {
				return false
			}
		}
		return true
	}
	return false
}

func spellableTupleAs(tuple *types.Tuple, canName func(types.Type) bool) bool {
	if tuple == nil {
		return true
	}
	for i := range tuple.Len() {
		if !spellableAs(tuple.At(i).Type(), canName) {
			return false
		}
	}
	return true
}

func (tc *TypeConverter) Convert(typ types.Type) (ast.Expr, error) {
	if alias, ok := typ.(*types.Alias); ok {
		namedExpr, err := tc.aliasExpr(alias)
		if err != nil || namedExpr != nil {
			return namedExpr, err
		}
		// A local or foreign unexported alias is not part of the converted
		// file, so it is written through its right-hand side. An exported
		// alias further down the chain is still writable there.
		return tc.Convert(alias.Rhs())
	}
	switch typ := types.Unalias(typ).(type) {
	case *types.Array:
		eltExpr, err := tc.Convert(typ.Elem())
		if err != nil {
			return nil, err
		}
		return &ast.ArrayType{
			Len: &ast.BasicLit{
				Kind:  token.INT,
				Value: strconv.FormatInt(typ.Len(), 10),
			},
			Elt: eltExpr,
		}, nil
	case *types.Basic:
		if typ.Kind() == types.UnsafePointer {
			unsafePkgIdent := tc.resolver(types.Unsafe)
			if unsafePkgIdent == nil {
				return nil, fmt.Errorf("cannot resolve unsafe package")
			}
			return &ast.SelectorExpr{X: unsafePkgIdent, Sel: ast.NewIdent("Pointer")}, nil
		}
		return ast.NewIdent(typ.Name()), nil
	case *types.Chan:
		chanValueExpr, err := tc.Convert(typ.Elem())
		if err != nil {
			return nil, err
		}
		chanExpr := &ast.ChanType{Value: chanValueExpr}
		switch typ.Dir() {
		case types.SendRecv:
			chanExpr.Dir = ast.SEND | ast.RECV
		case types.RecvOnly:
			chanExpr.Dir = ast.RECV
		case types.SendOnly:
			chanExpr.Dir = ast.SEND
		}
		return chanExpr, nil
	case *types.Interface:
		methods := &ast.FieldList{}
		hasComparable := false
		for i := range typ.NumEmbeddeds() {
			embeddedType := typ.EmbeddedType(i)
			if namedType, ok := embeddedType.(*types.Named); ok && namedType.String() == "comparable" {
				hasComparable = true
			}
			embeddedExpr, err := tc.Convert(embeddedType)
			if err != nil {
				return nil, err
			}
			methods.List = append(methods.List, &ast.Field{Type: embeddedExpr})
		}

		// Special case, handle "comparable" interface itself
		if !hasComparable && typ.IsComparable() {
			methods.List = append(methods.List, &ast.Field{Type: ast.NewIdent("comparable")})
		}
		for i := range typ.NumExplicitMethods() {
			method := typ.ExplicitMethod(i)
			methodSig, err := tc.Convert(method.Type())
			if err != nil {
				return nil, err
			}
			methods.List = append(methods.List, &ast.Field{
				Names: []*ast.Ident{ast.NewIdent(method.Name())},
				Type:  methodSig,
			})
		}
		return &ast.InterfaceType{Methods: methods}, nil
	case *types.Map:
		keyExpr, err := tc.Convert(typ.Key())
		if err != nil {
			return nil, err
		}
		valueExpr, err := tc.Convert(typ.Elem())
		if err != nil {
			return nil, err
		}
		return &ast.MapType{Key: keyExpr, Value: valueExpr}, nil
	case *types.Named:
		obj := typ.Obj()

		// A named type declared in a local (function or block) scope is not
		// part of the converted output, so reference its underlying type.
		if obj.Pkg() != nil && obj.Parent() != obj.Pkg().Scope() {
			return tc.Convert(typ.Underlying())
		}

		var namedExpr ast.Expr
		if pkgIdent := tc.resolver(obj.Pkg()); pkgIdent != nil {
			// reference to unexported named emulated through new interface with explicit declarated methods
			if !token.IsExported(obj.Name()) {
				return tc.Convert(exportedMethodInterface(typ))
			}
			namedExpr = &ast.SelectorExpr{X: pkgIdent, Sel: ast.NewIdent(obj.Name())}
		} else {
			namedExpr = ast.NewIdent(obj.Name())
		}

		return tc.withTypeArgs(namedExpr, typ.TypeArgs())
	case *types.Pointer:
		expr, err := tc.Convert(typ.Elem())
		if err != nil {
			return nil, err
		}
		return &ast.StarExpr{X: expr}, nil
	case *types.Signature:
		params, err := tc.convertTuple(typ.Params(), typ.Variadic())
		if err != nil {
			return nil, err
		}
		if params == nil {
			params = &ast.FieldList{}
		}
		results, err := tc.convertTuple(typ.Results(), false)
		if err != nil {
			return nil, err
		}
		funcSigExpr := &ast.FuncType{Params: params, Results: results}
		if typeParams := typ.TypeParams(); typeParams != nil {
			funcSigExpr.TypeParams = &ast.FieldList{}
			for i := range typeParams.Len() {
				typeParam := typeParams.At(i)
				resultExpr, err := tc.Convert(typeParam.Constraint().Underlying())
				if err != nil {
					return nil, err
				}
				f := &ast.Field{Type: resultExpr, Names: []*ast.Ident{ast.NewIdent(tc.bindingName(typeParam.Obj().Name()))}}
				funcSigExpr.TypeParams.List = append(funcSigExpr.TypeParams.List, f)
			}
		}
		return funcSigExpr, nil
	case *types.Slice:
		eltExpr, err := tc.Convert(typ.Elem())
		if err != nil {
			return nil, err
		}
		return &ast.ArrayType{Elt: eltExpr}, nil
	case *types.Struct:
		fieldList := &ast.FieldList{}
		for i := range typ.NumFields() {
			f := typ.Field(i)
			fieldExpr, err := tc.Convert(f.Type())
			if err != nil {
				return nil, err
			}
			field := &ast.Field{Type: fieldExpr}
			if !f.Anonymous() {
				field.Names = []*ast.Ident{ast.NewIdent(f.Name())}
			}
			if tag := typ.Tag(i); len(tag) > 0 {
				field.Tag = &ast.BasicLit{Kind: token.STRING, Value: fmt.Sprintf("%q", tag)}
			}
			fieldList.List = append(fieldList.List, field)
		}
		return &ast.StructType{Fields: fieldList}, nil
	case *types.TypeParam:
		return ast.NewIdent(tc.bindingName(typ.Obj().Name())), nil
	case *types.Union:
		var unionExpr ast.Expr
		for i := range typ.Len() {
			term := typ.Term(i)
			expr, err := tc.Convert(term.Type())
			if err != nil {
				return nil, err
			}
			if term.Tilde() {
				expr = &ast.UnaryExpr{Op: token.TILDE, X: expr}
			}
			if unionExpr == nil {
				unionExpr = expr
			} else {
				unionExpr = &ast.BinaryExpr{X: unionExpr, Op: token.OR, Y: expr}
			}
		}
		return unionExpr, nil
	default:
		return nil, fmt.Errorf("type %v: %w", typ, ErrUnsupported)
	}
}

// convertTuple converts function parameters or results, preserving their names.
func (tc *TypeConverter) convertTuple(tuple *types.Tuple, variadic bool) (*ast.FieldList, error) {
	if tuple == nil {
		return nil, nil
	}
	fields := &ast.FieldList{}
	for i := range tuple.Len() {
		v := tuple.At(i)
		typ := v.Type()
		ellipsis := variadic && i == tuple.Len()-1
		if ellipsis {
			typ = typ.(*types.Slice).Elem()
		}
		expr, err := tc.Convert(typ)
		if err != nil {
			return nil, err
		}
		if ellipsis {
			expr = &ast.Ellipsis{Elt: expr}
		}
		field := &ast.Field{Type: expr}
		if name := v.Name(); name != "" {
			field.Names = []*ast.Ident{ast.NewIdent(tc.bindingName(name))}
		}
		fields.List = append(fields.List, field)
	}
	return fields, nil
}
