package ssa2ast

import (
	"errors"
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/tools/go/ssa"
	ah "mvdan.cc/garble/internal/asthelper"
)

var (
	ErrUnsupported = errors.New("unsupported")

	MarkerInstr = &ssa.Panic{}
)

type NameType int

type ImportNameResolver func(pkg *types.Package) *ast.Ident

type ConverterConfig struct {
	// ImportNameResolver function to get the actual import name.
	// Because converting works at function level, only the caller knows actual name of the import.
	ImportNameResolver ImportNameResolver

	// NamePrefix prefix added to all new local variables. Must be reasonably unique
	NamePrefix string

	// SsaValueRemap is used to replace ssa.Value with the specified ssa.Expr.
	// Note: Replacing ssa.Expr does not guarantee the correctness of the generated code.
	// When using it, strictly adhere to the value types.
	SsaValueRemap map[ssa.Value]ast.Expr

	// MarkerInstrCallback is called every time a MarkerInstr instruction is encountered.
	// Callback result is inserted into ast as is
	MarkerInstrCallback func(vars map[string]types.Type) []ast.Stmt
}

func DefaultConfig() *ConverterConfig {
	return &ConverterConfig{
		ImportNameResolver: defaultImportNameResolver,
		NamePrefix:         "_s2a_",
	}
}

func defaultImportNameResolver(pkg *types.Package) *ast.Ident {
	if pkg == nil || pkg.Name() == "main" {
		return nil
	}
	return ast.NewIdent(pkg.Name())
}

type funcConverter struct {
	importNameResolver ImportNameResolver
	tc                 *TypeConverter
	// pkg is the package the converted file belongs to, or nil when it is not
	// known. It decides whether a name of that package can be written without
	// the import resolver; see TypeConverter.Writable.
	pkg                 *types.Package
	namePrefix          string
	valueNameMap        map[ssa.Value]string
	ssaValueRemap       map[ssa.Value]ast.Expr
	namedResultAllocs   map[*ssa.Alloc]string
	markerInstrCallback func(map[string]types.Type) []ast.Stmt
	// preStmts holds the declarations of constants quoted for the current
	// block; see constOperand.
	preStmts []ast.Stmt
	// constVars caches the quoted form of a constant within one block, so the
	// same constant is not declared twice in the same scope.
	constVars map[*ssa.Const]string
	// hiddenFields maps a value that selects an embedded field the converted
	// package cannot name to its enclosing struct value.
	// Go promotes exported fields and methods through such a field, so a
	// later selector on one of them is written on the enclosing value.
	hiddenFields         map[ssa.Value]ssa.Value
	promotedAcrossBlocks map[ssa.Value]bool
	// structParamAllocs maps an allocation of a struct-core type parameter
	// to the struct type that stands for it in the generated source. Go
	// rejects field selectors on a type parameter and on a pointer to one, so
	// the allocation is written as the core struct instead and converted back
	// to the type parameter at its loads and whole-value stores.
	structParamAllocs map[*ssa.Alloc]*types.Struct
	nextTemp          int
	// bindingNames maps a declared function-scope name that would shadow a
	// predeclared identifier or package-level declaration referenced by the
	// generated body to a fresh name. The generated file is type checked
	// before obfuscation, so the user scope keeps those names.
	bindingNames map[string]string
	nextBinding  int
}

func Convert(ssaFunc *ssa.Function, cfg *ConverterConfig) (*ast.FuncDecl, error) {
	fc := newFuncConverter(cfg)
	if ssaFunc.Pkg != nil {
		fc.pkg = ssaFunc.Pkg.Pkg
	}
	return fc.convert(ssaFunc)
}

func newFuncConverter(cfg *ConverterConfig) *funcConverter {
	fc := &funcConverter{
		importNameResolver:   cfg.ImportNameResolver,
		namePrefix:           cfg.NamePrefix,
		valueNameMap:         make(map[ssa.Value]string),
		hiddenFields:         make(map[ssa.Value]ssa.Value),
		promotedAcrossBlocks: make(map[ssa.Value]bool),
		structParamAllocs:    make(map[*ssa.Alloc]*types.Struct),
		bindingNames:         make(map[string]string),
		ssaValueRemap:        cfg.SsaValueRemap,
		markerInstrCallback:  cfg.MarkerInstrCallback,
	}
	fc.tc = &TypeConverter{resolver: cfg.ImportNameResolver, renameBinding: fc.bindingName}
	return fc
}

// bindingName returns the spelling of a function-scope binding in the
// generated source. Parameters, named results, receivers, type parameters,
// closure parameters and free variables keep their user names, and the
// generated file is type checked before obfuscation, so a name matching a
// predeclared identifier or a package-level declaration would capture the
// converter's own reference to it. Such a binding gets a fresh name that the
// caller's identifier scan keeps disjoint from user and generated names.
func (fc *funcConverter) bindingName(name string) string {
	if name == "" || name == "_" {
		return name
	}
	if renamed, ok := fc.bindingNames[name]; ok {
		return renamed
	}
	if types.Universe.Lookup(name) == nil && (fc.pkg == nil || fc.pkg.Scope().Lookup(name) == nil) {
		return name
	}
	for {
		renamed := fmt.Sprintf("%sdecl%d", fc.namePrefix, fc.nextBinding)
		fc.nextBinding++
		if fc.pkg != nil && fc.pkg.Scope().Lookup(renamed) != nil {
			continue
		}
		fc.bindingNames[name] = renamed
		return renamed
	}
}

func (fc *funcConverter) getVarName(val ssa.Value) string {
	if name, ok := fc.valueNameMap[val]; ok {
		return name
	}

	name := fc.namePrefix + strconv.Itoa(len(fc.valueNameMap))
	fc.valueNameMap[val] = name
	return name
}

// freeVarName returns the name a closure writes a free variable under. go/ssa
// names ordinary captured variables after their source declarations, but
// range-over-func lowering also captures synthetic cells: the loop's jump
// state is named jump$N and an explicit return spills its result into an
// unnamed cell. Neither name is a Go identifier that a closure parameter can
// declare, so such variables get a generated name, which the converted body
// uses for its references too.
func (fc *funcConverter) freeVarName(freeVar *ssa.FreeVar) string {
	if name := freeVar.Name(); token.IsIdentifier(name) {
		return fc.bindingName(name)
	}
	return fc.getVarName(freeVar)
}

func (fc *funcConverter) convertSignatureToFuncDecl(name string, signature *types.Signature) (*ast.FuncDecl, error) {
	funcTypeDecl, err := fc.tc.Convert(signature)
	if err != nil {
		return nil, err
	}
	funcDecl := &ast.FuncDecl{Name: ast.NewIdent(name), Type: funcTypeDecl.(*ast.FuncType)}
	if recv := signature.Recv(); recv != nil {
		recvTypeExpr, err := fc.tc.Convert(recv.Type())
		if err != nil {
			return nil, err
		}
		setReceiverPos(recvTypeExpr, recv.Pos())
		f := &ast.Field{Type: recvTypeExpr}
		if recvName := recv.Name(); recvName != "" {
			f.Names = []*ast.Ident{ast.NewIdent(fc.bindingName(recvName))}
		}
		funcDecl.Recv = &ast.FieldList{List: []*ast.Field{f}}
	}
	return funcDecl, nil
}

// setReceiverPos gives the generated receiver expression the original receiver
// position. go/types instantiates a generic receiver at the position of this
// expression and resolves the instance's file through it, so an expression
// without positions, including a pointer receiver's star, makes it look up a
// nil token file and panic.
func setReceiverPos(expr ast.Expr, pos token.Pos) {
	if !pos.IsValid() {
		return
	}
	switch expr := expr.(type) {
	case *ast.Ident:
		expr.NamePos = pos
	case *ast.StarExpr:
		expr.Star = pos
	case *ast.SelectorExpr:
		setReceiverPos(expr.X, pos)
		expr.Sel.NamePos = pos
	case *ast.IndexExpr:
		setReceiverPos(expr.X, pos)
		setReceiverPos(expr.Index, pos)
	case *ast.IndexListExpr:
		setReceiverPos(expr.X, pos)
		for _, index := range expr.Indices {
			setReceiverPos(index, pos)
		}
	case *ast.ParenExpr:
		expr.Lparen = pos
	}
}

// setStmtPos gives a generated statement the position of the SSA instruction it
// was built from. Those positions are what the source printer turns into
// reversible line markers; without them a converted function has no position
// anywhere, so runtime frames, panics and garble reverse all report line 1 of
// no file. Only the nodes which carry a statement's leading token are set, so
// the printed source keeps the original line of the instruction.
func setStmtPos(stmt ast.Stmt, pos token.Pos) {
	if stmt == nil || !pos.IsValid() {
		return
	}
	switch stmt := stmt.(type) {
	case *ast.AssignStmt:
		stmt.TokPos = pos
		if len(stmt.Lhs) > 0 {
			setExprPos(stmt.Lhs[0], pos)
		} else if len(stmt.Rhs) > 0 {
			setExprPos(stmt.Rhs[0], pos)
		}
	case *ast.ExprStmt:
		setExprPos(stmt.X, pos)
	case *ast.SendStmt:
		setExprPos(stmt.Chan, pos)
	case *ast.IncDecStmt:
		stmt.TokPos = pos
		setExprPos(stmt.X, pos)
	case *ast.ReturnStmt:
		stmt.Return = pos
	case *ast.BranchStmt:
		stmt.TokPos = pos
	case *ast.DeferStmt:
		stmt.Defer = pos
	case *ast.GoStmt:
		stmt.Go = pos
	case *ast.IfStmt:
		stmt.If = pos
	case *ast.RangeStmt:
		stmt.For = pos
	case *ast.LabeledStmt:
		setExprPos(stmt.Label, pos)
	case *ast.BlockStmt:
		stmt.Lbrace = pos
	}
}

// setExprPos sets the position of the leading token of expr.
func setExprPos(expr ast.Expr, pos token.Pos) bool {
	if expr == nil || !pos.IsValid() {
		return false
	}
	switch expr := expr.(type) {
	case *ast.Ident:
		expr.NamePos = pos
	case *ast.SelectorExpr:
		return setExprPos(expr.X, pos)
	case *ast.IndexExpr:
		return setExprPos(expr.X, pos)
	case *ast.IndexListExpr:
		return setExprPos(expr.X, pos)
	case *ast.SliceExpr:
		return setExprPos(expr.X, pos)
	case *ast.TypeAssertExpr:
		return setExprPos(expr.X, pos)
	case *ast.StarExpr:
		expr.Star = pos
	case *ast.UnaryExpr:
		expr.OpPos = pos
	case *ast.BinaryExpr:
		return setExprPos(expr.X, pos)
	case *ast.ParenExpr:
		expr.Lparen = pos
	case *ast.CallExpr:
		expr.Lparen = pos
	case *ast.CompositeLit:
		expr.Lbrace = pos
	case *ast.FuncLit:
		expr.Type.Func = pos
	default:
		return false
	}
	return true
}

func (fc *funcConverter) convertSignatureToFuncLit(signature *types.Signature) (*ast.FuncLit, error) {
	funcTypeDecl, err := fc.tc.Convert(signature)
	if err != nil {
		return nil, err
	}
	return &ast.FuncLit{Type: funcTypeDecl.(*ast.FuncType)}, nil
}

type AstBlock struct {
	Index   int
	HasRefs bool
	Body    []ast.Stmt
	Phi     []ast.Stmt
	Exit    ast.Stmt
}

type AstFunc struct {
	Vars   map[string]types.Type
	Blocks []*AstBlock
}

func isVoidType(typ types.Type) bool {
	tuple, ok := typ.(*types.Tuple)
	return ok && tuple.Len() == 0
}

func isStringType(typ types.Type) bool {
	typ = typ.Underlying()
	return types.Identical(typ, types.Typ[types.String]) || types.Identical(typ, types.Typ[types.UntypedString])
}

func getField(tp types.Type, index int) (*types.Var, error) {
	tp = types.Unalias(tp)
	if pt, ok := tp.(*types.Pointer); ok {
		tp = types.Unalias(pt.Elem())
	}
	if named, ok := tp.(*types.Named); ok {
		tp = named.Underlying()
	}
	if param, ok := tp.(*types.TypeParam); ok {
		if core := structCoreType(param); core != nil {
			tp = core
		}
	}
	if stp, ok := tp.(*types.Struct); ok {
		return stp.Field(index), nil
	}
	return nil, fmt.Errorf("field %d not found in %v", index, tp)
}

// structCoreType returns the struct type shared by every type in tp's type
// set, or nil when the types have no single struct core. It walks embedded
// interfaces like coreSliceType in internal/literals, because a shared
// constraint can have exponentially many paths from the root.
func structCoreType(tp *types.TypeParam) *types.Struct {
	iface, ok := tp.Constraint().Underlying().(*types.Interface)
	if !ok {
		return nil
	}
	var core *types.Struct
	consider := func(term types.Type) bool {
		st, ok := term.Underlying().(*types.Struct)
		if !ok || core != nil && !types.Identical(core, st) {
			return false
		}
		core = st
		return true
	}
	seen := make(map[*types.Interface]bool)
	var walk func(*types.Interface) bool
	walk = func(iface *types.Interface) bool {
		if seen[iface] {
			return true
		}
		seen[iface] = true
		for i := 0; i < iface.NumEmbeddeds(); i++ {
			switch embedded := iface.EmbeddedType(i).(type) {
			case *types.Union:
				for j := 0; j < embedded.Len(); j++ {
					if !consider(embedded.Term(j).Type()) {
						return false
					}
				}
			default:
				if embeddedIface, ok := embedded.Underlying().(*types.Interface); ok {
					if !walk(embeddedIface) {
						return false
					}
					continue
				}
				if !consider(embedded) {
					return false
				}
			}
		}
		return true
	}
	if !walk(iface) {
		return nil
	}
	return core
}

// structParamPointer reports whether typ is a pointer to a type parameter with
// a struct core, returning the type parameter.
func structParamPointer(typ types.Type) (*types.TypeParam, bool) {
	ptr, ok := typ.Underlying().(*types.Pointer)
	if !ok {
		return nil, false
	}
	param, ok := types.Unalias(ptr.Elem()).(*types.TypeParam)
	if !ok || structCoreType(param) == nil {
		return nil, false
	}
	return param, true
}

func (fc *funcConverter) structParamAlloc(val ssa.Value) *types.Struct {
	alloc, ok := val.(*ssa.Alloc)
	if !ok {
		return nil
	}
	return fc.structParamAllocs[alloc]
}

func (fc *funcConverter) isStructParamAlloc(val ssa.Value) bool {
	return fc.structParamAlloc(val) != nil
}

// materializeStructParamPtr returns a *T pointer with the represented value.
// A composite literal returned by address has no other observer of its
// allocation, so copying the core struct into a fresh T preserves behavior.
func (fc *funcConverter) materializeStructParamPtr(alloc *ssa.Alloc) (ast.Expr, []ast.Stmt, error) {
	baseExpr, err := fc.convertSsaValue(alloc)
	if err != nil {
		return nil, nil, err
	}
	elemType := alloc.Type().Underlying().(*types.Pointer).Elem()
	elemExpr, err := fc.tc.Convert(elemType)
	if err != nil {
		return nil, nil, err
	}
	castExpr, err := fc.castCallExpr(elemType, &ast.StarExpr{X: baseExpr})
	if err != nil {
		return nil, nil, err
	}
	name := fmt.Sprintf("%sptr%d", fc.namePrefix, fc.nextTemp)
	fc.nextTemp++
	stmts := []ast.Stmt{
		&ast.AssignStmt{
			Lhs: []ast.Expr{ast.NewIdent(name)},
			Tok: token.DEFINE,
			Rhs: []ast.Expr{ah.CallExprByName("new", elemExpr)},
		},
		ah.AssignStmt(&ast.StarExpr{X: ast.NewIdent(name)}, castExpr),
	}
	return ast.NewIdent(name), stmts, nil
}

func (fc *funcConverter) structParamAllocUses(alloc *ssa.Alloc) bool {
	refs := alloc.Referrers()
	if refs == nil {
		return true
	}
	for _, ref := range *refs {
		switch ref := ref.(type) {
		case *ssa.DebugRef:
		case *ssa.FieldAddr:
			if ref.X != alloc {
				return false
			}
		case *ssa.Field:
			if ref.X != alloc {
				return false
			}
		case *ssa.UnOp:
			if ref.Op != token.MUL || ref.X != alloc {
				return false
			}
		case *ssa.Return:
		case *ssa.Store:
			if ref.Addr != alloc {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func (fc *funcConverter) structParamCoreWritable(core *types.Struct) bool {
	for i := range core.NumFields() {
		field := core.Field(i)
		if !field.Exported() && field.Pkg() != nil && field.Pkg() != fc.pkg {
			return false
		}
	}
	return fc.tc.writesExact(core)
}

// indexStructParamAllocs runs before emitting any block. An allocation of a
// struct-core type parameter is represented as its core struct, which works
// only while the allocation's uses are field accesses, loads, whole-value
// stores and a returned pointer.
func (fc *funcConverter) indexStructParamAllocs(fn *ssa.Function) {
	for _, block := range fn.Blocks {
		for _, instr := range block.Instrs {
			alloc, ok := instr.(*ssa.Alloc)
			if !ok {
				continue
			}
			if _, namedResult := fc.namedResultAllocs[alloc]; namedResult {
				continue
			}
			param, ok := structParamPointer(alloc.Type())
			if !ok {
				continue
			}
			core := structCoreType(param)
			if !fc.structParamCoreWritable(core) || !fc.structParamAllocUses(alloc) {
				continue
			}
			fc.structParamAllocs[alloc] = core
		}
	}
}

// indexPromotedFields runs before emitting any block. Splitting can put
// a selector before its receiver in block order, and the promoted selector
// now uses the enclosing value in place of its immediate SSA operand.
func (fc *funcConverter) indexPromotedFields(fn *ssa.Function) {
	for _, block := range fn.Blocks {
		for _, inst := range block.Instrs {
			switch v := inst.(type) {
			case *ssa.Field:
				fc.indexEmbeddedField(v, v.X, v.Field)
			case *ssa.FieldAddr:
				fc.indexEmbeddedField(v, v.X, v.Field)
			}
		}
	}
	// A temporary that was local to the block of an embedded field load
	// may now be needed in the block of the final field or method access.
	for v, base := range fc.hiddenFields {
		if v.Parent() != fn {
			continue
		}
		for fc.hiddenFields[base] != nil {
			base = fc.hiddenFields[base]
		}
		fc.hiddenFields[v] = base
		if def, ok := base.(ssa.Instruction); ok && v.Referrers() != nil {
			for _, ref := range *v.Referrers() {
				if ref.Block() != def.Block() {
					fc.promotedAcrossBlocks[base] = true
				}
			}
		}
	}
}

func (fc *funcConverter) indexEmbeddedField(v, x ssa.Value, index int) {
	if _, ok := structParamPointer(x.Type()); ok && fc.structParamAlloc(x) == nil {
		return
	}
	field, err := getField(x.Type(), index)
	if err != nil || !field.Embedded() || field.Exported() || field.Pkg() == fc.pkg {
		return
	}
	fc.hideEmbeddedPath(v, x)
}

func (fc *funcConverter) hideEmbeddedPath(v, x ssa.Value) {
	fc.hiddenFields[v] = x
	// Loads and the implicit assertion for a bound interface method
	// are intermediate steps of the same promoted selector.
	if refs := v.Referrers(); refs != nil {
		for _, ref := range *refs {
			switch ref := ref.(type) {
			case *ssa.UnOp:
				if ref.Op == token.MUL {
					fc.hideEmbeddedPath(ref, x)
				}
			case *ssa.TypeAssert:
				if !ref.CommaOk && types.Identical(ref.AssertedType, v.Type()) {
					fc.hideEmbeddedPath(ref, x)
				}
			}
		}
	}
}

// fieldBase skips inaccessible embedded fields in a promoted selector.
func (fc *funcConverter) fieldBase(val ssa.Value) (ast.Expr, error) {
	if base := fc.hiddenFields[val]; base != nil {
		val = base
	}
	return fc.convertSsaValue(val)
}

func (fc *funcConverter) castCallExpr(typ types.Type, valExpr ast.Expr) (*ast.CallExpr, error) {
	castExpr, err := fc.tc.Convert(typ)
	if err != nil {
		return nil, err
	}
	return ah.CallExpr(&ast.ParenExpr{X: castExpr}, valExpr), nil
}

func (fc *funcConverter) getLabelName(blockIdx int) *ast.Ident {
	return ast.NewIdent(fmt.Sprintf("%sl%d", fc.namePrefix, blockIdx))
}

func (fc *funcConverter) gotoStmt(blockIdx int) *ast.BranchStmt {
	return &ast.BranchStmt{
		Tok:   token.GOTO,
		Label: fc.getLabelName(blockIdx),
	}
}

func (fc *funcConverter) getAnonFunctionName(val *ssa.Function) (*ast.Ident, error) {
	parent := val.Parent()
	if parent == nil {
		return nil, nil
	}
	anonFuncIdx := slices.Index(parent.AnonFuncs, val)
	if anonFuncIdx < 0 {
		return nil, fmt.Errorf("anon func %q for call not found", val.Name())
	}
	return ast.NewIdent(fc.getAnonFuncName(anonFuncIdx)), nil
}

func functionPackage(val *ssa.Function) *types.Package {
	if val.Pkg != nil {
		return val.Pkg.Pkg
	}
	// Instantiated imported functions can have no SSA package.
	if obj := val.Object(); obj != nil {
		return obj.Pkg()
	}
	return nil
}

// convertFunction resolves a function reference and its type arguments.
// For direct calls, it also consumes the receiver argument of a method call.
// A nil call converts a function value without consuming arguments.
func (fc *funcConverter) convertFunction(val *ssa.Function, call *ssa.CallCommon) (ast.Expr, int, error) {
	anonFuncName, err := fc.getAnonFunctionName(val)
	if err != nil {
		return nil, 0, err
	}
	if anonFuncName != nil {
		return anonFuncName, 0, nil
	}
	thunkCall, err := fc.getThunkMethodCall(val)
	if err != nil || thunkCall != nil {
		return thunkCall, 0, err
	}

	name := ast.NewIdent(val.Name())
	var funcExpr ast.Expr = name
	argsOffset := 0
	if val.Signature.Recv() != nil {
		if call != nil {
			recvExpr, err := fc.fieldBase(call.Args[0])
			if err != nil {
				return nil, 0, err
			}
			funcExpr = ah.SelectExpr(recvExpr, name)
			argsOffset = 1
		}
	} else if pkg := functionPackage(val); pkg != nil {
		if pkgIdent := fc.importNameResolver(pkg); pkgIdent != nil {
			funcExpr = ah.SelectExpr(pkgIdent, name)
		}
	}
	if typeArgs := val.TypeArgs(); len(typeArgs) > 0 {
		// Generic functions and methods are called in a monomorphic view (e.g.
		// "someMethod[int string]"), so to get the original name, delete
		// everything starting from "[" inclusive.
		name.Name, _, _ = strings.Cut(name.Name, "[")
		if val.Signature.Recv() == nil {
			// For better readability of generated code and to avoid ambiguities,
			// we explicitly specify generic function types (e.g.
			// "someFunc[int, string](0, "str")").
			var err error
			funcExpr, err = fc.indexWithTypeArgs(funcExpr, typeArgs)
			if err != nil {
				return nil, 0, err
			}
		} else if call != nil {
			// Go 1.27 generic methods can instantiate their own type
			// parameters, so a selected method may need its type arguments
			// spelled too. They cannot always be inferred from the arguments
			// (for example when only the result mentions them).
			var err error
			funcExpr, err = fc.indexWithTypeArgs(funcExpr, methodTypeArgs(val))
			if err != nil {
				return nil, 0, err
			}
		}
	}
	return funcExpr, argsOffset, nil
}

// methodTypeArgs returns the method's own type arguments from an SSA method
// instantiation or wrapper. A direct call instantiation can list receiver type
// arguments before the method's own while a bound or thunk wrapper carries only
// the method's own arguments, so the suffix matching the declared method type
// parameters is the part a source selector has to spell.
func methodTypeArgs(val *ssa.Function) []types.Type {
	obj, ok := val.Object().(*types.Func)
	if !ok || obj == nil {
		return nil
	}
	sig, ok := obj.Type().Underlying().(*types.Signature)
	if !ok {
		return nil
	}
	params := sig.TypeParams()
	if params == nil || params.Len() == 0 {
		return nil
	}
	n := params.Len()
	typeArgs := val.TypeArgs()
	if len(typeArgs) < n {
		return nil
	}
	return typeArgs[len(typeArgs)-n:]
}

// indexWithTypeArgs wraps expr in an instantiation index with the converted
// type arguments, leaving it unchanged when there are none.
func (fc *funcConverter) indexWithTypeArgs(expr ast.Expr, typeArgs []types.Type) (ast.Expr, error) {
	if len(typeArgs) == 0 {
		return expr, nil
	}
	indexed := &ast.IndexListExpr{X: expr}
	for _, typArg := range typeArgs {
		typeExpr, err := fc.tc.Convert(typArg)
		if err != nil {
			return nil, err
		}
		indexed.Indices = append(indexed.Indices, typeExpr)
	}
	return indexed, nil
}

func (fc *funcConverter) convertCall(callCommon ssa.CallCommon) (*ast.CallExpr, error) {
	callExpr := &ast.CallExpr{}
	argsOffset := 0
	// A call's frame reports the opening parenthesis, so keep the original
	// call position there for the source printer's line markers.
	callExpr.Lparen = callCommon.Pos()

	if !callCommon.IsInvoke() {
		switch val := callCommon.Value.(type) {
		case *ssa.Function:
			var err error
			callExpr.Fun, argsOffset, err = fc.convertFunction(val, &callCommon)
			if err != nil {
				return nil, err
			}
		case *ssa.Builtin:
			name := val.Name()
			if _, ok := types.Unsafe.Scope().Lookup(name).(*types.Builtin); ok {
				unsafePkgIdent := fc.importNameResolver(types.Unsafe)
				if unsafePkgIdent == nil {
					return nil, fmt.Errorf("cannot resolve unsafe package")
				}
				callExpr.Fun = &ast.SelectorExpr{X: unsafePkgIdent, Sel: ast.NewIdent(name)}
			} else {
				callExpr.Fun = ast.NewIdent(name)
			}
		default:
			callFunExpr, err := fc.convertSsaValue(val)
			if err != nil {
				return nil, err
			}
			callExpr.Fun = callFunExpr
		}
	} else {
		recvExpr, err := fc.fieldBase(callCommon.Value)
		if err != nil {
			return nil, err
		}
		callExpr.Fun = ah.SelectExpr(recvExpr, ast.NewIdent(callCommon.Method.Name()))
	}

	convertArg := fc.convertAssignable
	if _, builtin := callCommon.Value.(*ssa.Builtin); builtin {
		// Built-ins can infer their result type from an argument. In
		// particular, append needs the slice type even for a nil slice.
		convertArg = fc.convertSsaValue
	}
	for _, arg := range callCommon.Args[argsOffset:] {
		argExpr, err := convertArg(arg)
		if err != nil {
			return nil, err
		}
		callExpr.Args = append(callExpr.Args, argExpr)
	}
	if callCommon.Signature().Variadic() {
		callExpr.Ellipsis = 1
	}
	// The compiler reports a call at the position of the callee expression,
	// so the callee needs the original position as well. A function literal
	// has no identifier of its own; setExprPos gives it its leading token.
	setExprPos(callExpr.Fun, callCommon.Pos())
	return callExpr, nil
}

func (fc *funcConverter) convertSsaValueNonExplicitNil(ssaValue ssa.Value) (ast.Expr, error) {
	return fc.ssaValue(ssaValue, false)
}

// convertAssignable lets the destination type a constant when an explicit
// conversion would substitute an incompatible type, such as interface{} for
// an unexported integer type from another package.
func (fc *funcConverter) convertAssignable(value ssa.Value) (ast.Expr, error) {
	val, ok := value.(*ssa.Const)
	if !ok || fc.tc.Writable(fc.pkg, value.Type()) {
		return fc.convertSsaValue(value)
	}
	if val.Value == nil {
		// ssaValue keeps the bare nil form and still writes a zero composite
		// literal or a fresh allocation where those are the only valid forms.
		return fc.ssaValue(value, false)
	}
	// Every constant other than nil has a basic underlying type, and Go
	// converts an untyped literal to the target type.
	return ah.ConstToAst(val.Value), nil
}

func (fc *funcConverter) convertSsaValue(ssaValue ssa.Value) (ast.Expr, error) {
	return fc.ssaValue(ssaValue, true)
}

func (fc *funcConverter) getThunkMethodCall(val *ssa.Function) (ast.Expr, error) {
	const thunkPrefix = "$thunk"
	if !strings.HasSuffix(val.Name(), thunkPrefix) {
		return nil, nil
	}
	thunkType, ok := val.Object().Type().Underlying().(*types.Signature)
	if !ok {
		return nil, fmt.Errorf("unsupported thunk type: %w", ErrUnsupported)
	}
	recvVar := thunkType.Recv()
	if recvVar == nil {
		return nil, fmt.Errorf("unsupported non method thunk: %w", ErrUnsupported)
	}

	thunkTypeAst, err := fc.tc.Convert(recvVar.Type())
	if err != nil {
		return nil, err
	}
	methodName := strings.TrimSuffix(val.Name(), thunkPrefix)
	methodName, _, _ = strings.Cut(methodName, "[")
	sel := ah.SelectExpr(&ast.ParenExpr{X: thunkTypeAst}, ast.NewIdent(methodName))
	return fc.indexWithTypeArgs(sel, methodTypeArgs(val))
}

func (fc *funcConverter) ssaValue(ssaValue ssa.Value, explicitNil bool) (expr ast.Expr, err error) {
	defer func() {
		if err == nil && len(fc.ssaValueRemap) > 0 {
			if newExpr, ok := fc.ssaValueRemap[ssaValue]; ok {
				expr = newExpr
			}
		}
	}()
	if _, ok := fc.hiddenFields[ssaValue]; ok {
		return nil, fmt.Errorf("value %v selects an inaccessible embedded field: %w", ssaValue, ErrUnsupported)
	}

	switch val := ssaValue.(type) {
	case *ssa.Builtin:
		return ast.NewIdent(val.Name()), nil
	case *ssa.Global:
		globalExpr := &ast.UnaryExpr{Op: token.AND}
		newName := ast.NewIdent(val.Name())
		if pkgIdent := fc.importNameResolver(val.Pkg.Pkg); pkgIdent != nil {
			globalExpr.X = ah.SelectExpr(pkgIdent, newName)
		} else {
			globalExpr.X = newName
		}
		return globalExpr, nil
	case *ssa.Function:
		expr, _, err := fc.convertFunction(val, nil)
		return expr, err
	case *ssa.Const:
		var constExpr ast.Expr
		if val.Value == nil {
			// A zero value of a struct or array type is written as its empty
			// composite literal. A nil conversion only type-checks for
			// pointer, interface, slice, map and channel types, so printing
			// an array zero value as nil did not compile.
			if fc.zeroCompositeType(val.Type()) {
				typExpr, err := fc.tc.Convert(val.Type())
				if err != nil {
					return nil, err
				}
				return &ast.CompositeLit{Type: typExpr}, nil
			}

			// A type parameter's type admits no nil conversion either, and its
			// constraint is not a type that could be written as a composite
			// literal. A fresh allocation of T type-checks for every type
			// parameter and produces the same zero value.
			if _, ok := types.Unalias(val.Type()).(*types.TypeParam); ok {
				typExpr, err := fc.tc.Convert(val.Type())
				if err != nil {
					return nil, err
				}
				return &ast.StarExpr{X: ah.CallExprByName("new", typExpr)}, nil
			}

			constExpr = ast.NewIdent("nil")
			if !explicitNil {
				return constExpr, nil
			}
		} else {
			constExpr = ah.ConstToAst(val.Value)
		}

		if basicType, ok := val.Type().(*types.Basic); ok {
			if basicType.Info()&(types.IsString|types.IsUntyped) != 0 {
				return constExpr, nil
			}
		}

		if val.Value != nil {
			if named, ok := types.Unalias(val.Type()).(*types.Named); ok && !fc.tc.Writable(fc.pkg, val.Type()) {
				obj := named.Obj()
				if obj.Pkg() != nil && obj.Pkg() != fc.pkg && obj.Parent() == obj.Pkg().Scope() && !obj.Exported() {
					expr, ok, err := fc.anchoredConstExpr(val.Type(), constExpr)
					if err != nil {
						return nil, err
					}
					if ok {
						return expr, nil
					}
					return nil, fmt.Errorf("constant of type %s: %w", val.Type(), ErrUnwritableVarType)
				}
			}
		}
		castExpr, err := fc.tc.Convert(val.Type())
		if err != nil {
			return nil, err
		}
		return ah.CallExpr(&ast.ParenExpr{X: castExpr}, constExpr), nil
	case *ssa.Parameter:
		return ast.NewIdent(fc.bindingName(val.Name())), nil
	case *ssa.FreeVar:
		return ast.NewIdent(fc.freeVarName(val)), nil
	default:
		return ast.NewIdent(fc.getVarName(val)), nil
	}
}

func (fc *funcConverter) tupleVarName(val ssa.Value, idx int) string {
	return fmt.Sprintf("%s_%d", fc.getVarName(val), idx)
}

func (fc *funcConverter) tupleVarNameAndType(reg ssa.Value, idx int) (name string, typ types.Type, hasRefs bool) {
	tupleType := reg.Type().(*types.Tuple)
	typ = tupleType.At(idx).Type()
	name = "_"

	refs := reg.Referrers()
	if refs == nil {
		return
	}

	for _, instr := range *refs {
		extractInstr, ok := instr.(*ssa.Extract)
		if ok && extractInstr.Index == idx {
			hasRefs = true
			name = fc.tupleVarName(reg, idx)
			return
		}
	}
	return
}

// declareTupleVar records a tuple element if subsequent instructions use it.
func (fc *funcConverter) declareTupleVar(vars map[string]types.Type, value ssa.Value, index int) (string, bool) {
	name, typ, hasRefs := fc.tupleVarNameAndType(value, index)
	if hasRefs {
		vars[name] = typ
	}
	return name, hasRefs
}

// commaOkAssign builds the two-value assignment of a comma-ok instruction,
// recording the tuple variables which later instructions reference.
func (fc *funcConverter) commaOkAssign(vars map[string]types.Type, instr ssa.Value, rhs ast.Expr) *ast.AssignStmt {
	valName, _ := fc.declareTupleVar(vars, instr, 0)
	okName, _ := fc.declareTupleVar(vars, instr, 1)
	return &ast.AssignStmt{
		Lhs: []ast.Expr{ast.NewIdent(valName), ast.NewIdent(okName)},
		Tok: token.ASSIGN,
		Rhs: []ast.Expr{rhs},
	}
}

func isNilValue(value ssa.Value) bool {
	constVal, ok := value.(*ssa.Const)
	return ok && constVal.Value == nil
}

// foldableConst returns val as a constant of a basic numeric type. The type
// checker of the generated source evaluates an operation on such a value
// exactly, so the same operation may be rejected there although the original
// program computes it at run time.
func foldableConst(val ssa.Value) (*ssa.Const, bool) {
	constVal, ok := val.(*ssa.Const)
	if !ok || constVal.Value == nil {
		return nil, false
	}
	basic, ok := constVal.Type().Underlying().(*types.Basic)
	if !ok || basic.Info()&(types.IsInteger|types.IsFloat) == 0 {
		return nil, false
	}
	if basic.Info()&types.IsUntyped != 0 {
		return nil, false
	}
	return constVal, true
}

// constInt returns the value of a constant integer.
func constInt(val ssa.Value) (int64, bool) {
	constVal, ok := val.(*ssa.Const)
	if !ok || constVal.Value == nil || constVal.Value.Kind() != constant.Int {
		return 0, false
	}
	return constant.Int64Val(constVal.Value)
}

// foldsExactly reports whether a binary operation on two constants is folded
// by the type checker, which rejects a result outside the operand type where
// the original program wraps at run time.
func foldsExactly(op token.Token) bool {
	switch op {
	case token.ADD, token.SUB, token.MUL, token.QUO, token.REM, token.SHL:
		return true
	}
	return false
}

// integerRange returns the inclusive bounds of an integer type. The
// platform-sized int and uint types use the narrower 32-bit range, so a value
// which only fits on a 64-bit target is quoted as well.
func integerRange(basic *types.Basic) (constant.Value, constant.Value) {
	switch basic.Kind() {
	case types.Int8:
		return constant.MakeInt64(-1 << 7), constant.MakeInt64(1<<7 - 1)
	case types.Int16:
		return constant.MakeInt64(-1 << 15), constant.MakeInt64(1<<15 - 1)
	case types.Int32:
		return constant.MakeInt64(-1 << 31), constant.MakeInt64(1<<31 - 1)
	case types.Int64:
		return constant.MakeInt64(-1 << 63), constant.MakeInt64(1<<63 - 1)
	case types.Int:
		return constant.MakeInt64(-1 << 31), constant.MakeInt64(1<<31 - 1)
	case types.Uint8:
		return constant.MakeInt64(0), constant.MakeInt64(1<<8 - 1)
	case types.Uint16:
		return constant.MakeInt64(0), constant.MakeInt64(1<<16 - 1)
	case types.Uint32:
		return constant.MakeInt64(0), constant.MakeUint64(1<<32 - 1)
	case types.Uint, types.Uintptr:
		return constant.MakeInt64(0), constant.MakeUint64(1<<32 - 1)
	case types.Uint64:
		return constant.MakeInt64(0), constant.MakeUint64(1<<64 - 1)
	}
	return constant.MakeInt64(0), constant.MakeInt64(0)
}

// conversionRejects reports whether converting a numeric constant with this
// value to typ is rejected by the type checker of the generated source,
// although the runtime conversion of the same value truncates, wraps or rounds
// it instead.
func conversionRejects(val constant.Value, to types.Type) bool {
	basic, ok := to.Underlying().(*types.Basic)
	if !ok || val == nil {
		return false
	}
	switch {
	case basic.Info()&types.IsFloat != 0:
		// Widening to float64 keeps the value of every integer and float32;
		// a float32 destination rounds a float again or overflows.
		return basic.Kind() != types.Float64
	case basic.Info()&types.IsInteger != 0:
		if val.Kind() == constant.Float {
			// A fractional value never reaches here in valid source, and an
			// integral one converts like the integer it is.
			val = constant.ToInt(val)
		}
		if val.Kind() != constant.Int {
			return false
		}
		low, high := integerRange(basic)
		return !constant.Compare(val, token.GEQ, low) || !constant.Compare(val, token.LEQ, high)
	}
	return false
}

// fixedLength returns the length of an array or a constant string, whose
// constant index and slice bounds the type checker checks. Slices and maps have
// no length that is known at compile time.
func fixedLength(val ssa.Value) (int64, bool) {
	if constVal, ok := val.(*ssa.Const); ok && constVal.Value != nil && constVal.Value.Kind() == constant.String {
		return int64(len(constant.StringVal(constVal.Value))), true
	}
	typ := val.Type()
	if ptr, ok := types.Unalias(typ).(*types.Pointer); ok {
		typ = ptr.Elem()
	}
	if array, ok := typ.Underlying().(*types.Array); ok {
		return array.Len(), true
	}
	return 0, false
}

// indexFolds reports whether the type checker rejects the constant index of an
// index expression, so the bounds check has to happen at run time.
func indexFolds(indexed, index ssa.Value) bool {
	i, ok := constInt(index)
	if !ok {
		return false
	}
	if i < 0 {
		return true
	}
	length, ok := fixedLength(indexed)
	return ok && i >= length
}

// sliceBoundsFold reports whether the type checker rejects the constant bounds
// of a slice expression, which has to be an out of range check at run time.
func sliceBoundsFold(instr *ssa.Slice) bool {
	bounds := []ssa.Value{instr.Low, instr.High, instr.Max}
	values := make([]int64, len(bounds))
	known := make([]bool, len(bounds))
	for i, bound := range bounds {
		if bound != nil {
			values[i], known[i] = constInt(bound)
		}
	}
	for i, value := range values {
		if known[i] && value < 0 {
			return true
		}
	}
	// The type checker rejects a decreasing order of constant bounds.
	low, high, max := values[0], values[1], values[2]
	if known[0] && known[1] && low > high {
		return true
	}
	if known[1] && known[2] && high > max {
		return true
	}
	if known[0] && known[2] && low > max {
		return true
	}
	if length, ok := fixedLength(instr.X); ok {
		for i, value := range values {
			if known[i] && value > length {
				return true
			}
		}
	}
	return false
}

// constOperand renders val, quoting a constant in a variable declared in the
// current block. The generated source is type checked again, and a constant
// expression whose exact value leaves the operand type is rejected there,
// although the original program wraps, truncates or bounds-checks at run time.
func (fc *funcConverter) constOperand(val ssa.Value) (ast.Expr, error) {
	constVal, ok := foldableConst(val)
	if !ok {
		return fc.convertSsaValueNonExplicitNil(val)
	}
	if name, ok := fc.constVars[constVal]; ok {
		return ast.NewIdent(name), nil
	}
	expr, err := fc.ssaValue(constVal, false)
	if err != nil {
		return nil, err
	}
	name := fc.getVarName(constVal)
	fc.constVars[constVal] = name
	fc.preStmts = append(fc.preStmts, ah.AssignDefineStmt(ast.NewIdent(name), expr))
	return ast.NewIdent(name), nil
}

// anchoredConstExpr writes a constant whose named type is not writable from
// the converted file, so converting it through TypeConverter would substitute
// the emulated interface of an unexported foreign type and change the
// constant's dynamic type or fail its typecheck. Go has no way to spell an
// unexported type name, but an exported alias identical to the type, or an
// exported constant of that exact type in the declaring package, carries the
// type into the generated expression: the constant's own value is combined
// with that type without changing it.
func (fc *funcConverter) anchoredConstExpr(typ types.Type, constExpr ast.Expr) (ast.Expr, bool, error) {
	if alias := exportedAlias(typ); alias != nil && fc.tc.Writable(fc.pkg, alias) {
		castExpr, err := fc.tc.Convert(alias)
		if err != nil {
			return nil, false, err
		}
		return ah.CallExpr(&ast.ParenExpr{X: castExpr}, constExpr), true, nil
	}
	named, ok := types.Unalias(typ).(*types.Named)
	if !ok {
		return nil, false, nil
	}
	obj := named.Obj()
	pkg := obj.Pkg()
	if pkg == nil || obj.Parent() != pkg.Scope() || pkg == fc.pkg {
		return nil, false, nil
	}
	basic, ok := typ.Underlying().(*types.Basic)
	if !ok {
		return nil, false, nil
	}
	for _, name := range pkg.Scope().Names() {
		c, ok := pkg.Scope().Lookup(name).(*types.Const)
		if !ok || !c.Exported() || !types.Identical(c.Type(), typ) {
			continue
		}
		pkgIdent := fc.tc.resolver(pkg)
		if pkgIdent == nil {
			return nil, false, nil
		}
		anchor := func() ast.Expr {
			return &ast.SelectorExpr{X: pkgIdent, Sel: ast.NewIdent(name)}
		}
		switch {
		case basic.Info()&types.IsBoolean != 0:
			// (anchor && !anchor) has the constant type and value false.
			zero := &ast.BinaryExpr{
				X:  anchor(),
				Op: token.LAND,
				Y:  &ast.UnaryExpr{Op: token.NOT, X: anchor()},
			}
			return &ast.BinaryExpr{X: zero, Op: token.LOR, Y: constExpr}, true, nil
		case basic.Info()&types.IsString != 0:
			// anchor[:0] has the constant type and value "".
			zero := &ast.SliceExpr{X: anchor(), High: &ast.BasicLit{Kind: token.INT, Value: "0"}}
			return &ast.BinaryExpr{X: zero, Op: token.ADD, Y: constExpr}, true, nil
		default:
			// anchor*0 has the constant type and value zero.
			zero := &ast.BinaryExpr{
				X:  anchor(),
				Op: token.MUL,
				Y:  &ast.BasicLit{Kind: token.INT, Value: "0"},
			}
			return &ast.BinaryExpr{X: zero, Op: token.ADD, Y: constExpr}, true, nil
		}
	}
	return nil, false, nil
}

// binOpOperands renders the operands of a binary operation. An operation on two
// constants would be a constant expression in the generated source, so both
// operands are quoted in variables to keep it a run-time operation.
func (fc *funcConverter) binOpOperands(instr *ssa.BinOp) (ast.Expr, ast.Expr, error) {
	_, xConst := foldableConst(instr.X)
	_, yConst := foldableConst(instr.Y)
	if xConst && yConst && foldsExactly(instr.Op) {
		xExpr, err := fc.constOperand(instr.X)
		if err != nil {
			return nil, nil, err
		}
		yExpr, err := fc.constOperand(instr.Y)
		if err != nil {
			return nil, nil, err
		}
		return xExpr, yExpr, nil
	}
	// A constant operand types from the other operand, so the generated source
	// must leave an untyped constant untyped instead of converting it to the
	// emulated interface of an unexported foreign named type.
	xExpr, err := fc.convertAssignable(instr.X)
	if err != nil {
		return nil, nil, err
	}
	// Handle special case: if nil == nil
	if isNilValue(instr.X) && isNilValue(instr.Y) {
		yExpr, err := fc.convertSsaValue(instr.Y)
		return xExpr, yExpr, err
	}
	yExpr, err := fc.convertAssignable(instr.Y)
	return xExpr, yExpr, err
}

// unOpOperand renders the operand of a unary operation, quoting a negated
// constant in a variable because negating the smallest value of a signed type
// is a run-time operation that a constant expression rejects.
func (fc *funcConverter) unOpOperand(instr *ssa.UnOp) (ast.Expr, error) {
	if instr.Op == token.SUB {
		if _, ok := foldableConst(instr.X); ok {
			return fc.constOperand(instr.X)
		}
	}
	return fc.convertSsaValue(instr.X)
}

// conversionOperand renders the operand of a conversion, quoting a constant
// whose value the destination type cannot hold.
func (fc *funcConverter) conversionOperand(val ssa.Value, typ types.Type) (ast.Expr, error) {
	if constVal, ok := foldableConst(val); ok && conversionRejects(constVal.Value, typ) {
		return fc.constOperand(val)
	}
	return fc.convertSsaValue(val)
}

// indexOperand renders the index of an index expression, quoting a constant
// index that the type checker rejects.
func (fc *funcConverter) indexOperand(indexed, index ssa.Value) (ast.Expr, error) {
	if indexFolds(indexed, index) {
		return fc.constOperand(index)
	}
	return fc.convertAssignable(index)
}

// derefTypeParamPointer dereferences a pointer operand whose element type is a
// type parameter before indexing or slicing it. Go allows p[i] and p[:] on a
// concrete pointer-to-array type as shorthand for (*p)[i] and (*p)[:], but not
// when the element type is a type parameter, even one with an array core type.
// go/ssa represents an addressable array value of type parameter A as an
// allocation of type *A, so the generated source has to spell the dereference.
func derefTypeParamPointer(expr ast.Expr, typ types.Type) ast.Expr {
	ptr, ok := typ.Underlying().(*types.Pointer)
	if !ok {
		return expr
	}
	if _, ok := types.Unalias(ptr.Elem()).(*types.TypeParam); !ok {
		return expr
	}
	return &ast.ParenExpr{X: &ast.StarExpr{X: expr}}
}

// sliceOperand renders a slice bound, quoting a constant bound that the type
// checker rejects.
func (fc *funcConverter) sliceOperand(instr *ssa.Slice, bound ssa.Value) (ast.Expr, error) {
	if bound != nil && sliceBoundsFold(instr) {
		return fc.constOperand(bound)
	}
	if bound == nil {
		return nil, nil
	}
	return fc.convertSsaValue(bound)
}

// zeroCompositeType reports whether a nil constant of typ is written as an
// empty composite literal rather than as nil. Struct and array types have a
// composite literal form, but a named type of another package which is not
// exported is emitted as an emulated interface, which does not.
func (fc *funcConverter) zeroCompositeType(typ types.Type) bool {
	switch typ.Underlying().(type) {
	case *types.Struct:
		return true
	case *types.Array:
		named, ok := types.Unalias(typ).(*types.Named)
		if !ok {
			return true
		}
		// A named type declared in a local scope is written as its
		// underlying type, so it keeps a composite literal form.
		if obj := named.Obj(); obj.Pkg() != nil && obj.Parent() != obj.Pkg().Scope() {
			return true
		}
		return fc.tc.canName(typ)
	}
	return false
}

// crossBlockVarUses reports, for every declared variable name, how the values
// assigned to it are used. A declaration is shared by all values of one type,
// so the information only decides the substitute for a group whose values are
// used consistently.
func (fc *funcConverter) crossBlockVarUses() map[string]VarUses {
	uses := make(map[string]VarUses, len(fc.valueNameMap))
	for val, name := range fc.valueNameMap {
		refs := val.Referrers()
		if refs == nil {
			continue
		}
		classified := false
		var valUses VarUses
		for _, ref := range *refs {
			switch classifyVarUse(ref, val) {
			case useMethodSet:
				valUses.MethodSet = true
				classified = true
			case useGenericMethod:
				valUses.MethodSet = true
				valUses.GenericMethod = true
				classified = true
			case useExact:
				valUses.Concrete = true
				valUses.Exact = true
				classified = true
			case useConcrete:
				valUses.Concrete = true
				classified = true
			}
		}
		if !classified {
			continue
		}
		// A value can share its name with the values of other blocks through a
		// phi, so the uses accumulate rather than replace each other.
		prev := uses[name]
		uses[name] = VarUses{
			MethodSet:     prev.MethodSet || valUses.MethodSet,
			Concrete:      prev.Concrete || valUses.Concrete,
			Exact:         prev.Exact || valUses.Exact,
			GenericMethod: prev.GenericMethod || valUses.GenericMethod,
		}
	}
	return uses
}

// varUseKind is how one instruction uses a cross-block value.
type varUseKind int

const (
	// useNone does not constrain the declaration, because the instruction only
	// moves the value to where its uses are collected again.
	useNone varUseKind = iota
	// useMethodSet needs the value's method set, which only the emulated
	// interface of an unexported type of another package keeps.
	useMethodSet
	// useGenericMethod calls a method with type parameters of its own, which no
	// interface method can declare.
	useGenericMethod
	// useExact needs the value's exact type or structure, which the emulated
	// interface replaces: a typed argument or assignment, an ordered
	// comparison, arithmetic, a conversion, a condition, a send, a return, its
	// length, elements, fields or the range it spans.
	useExact
	// useConcrete needs the value's own or underlying type in an operation an
	// interface value also supports, such as comparing it with a value of its
	// own type or with nil when its type is an interface.
	useConcrete
)

// classifyVarUse reports how ref uses val.
func classifyVarUse(ref ssa.Instruction, val ssa.Value) varUseKind {
	switch ref := ref.(type) {
	case *ssa.Phi:
		// The phi carries the uses of its own result; an edge value's only use
		// being the phi says nothing about what the value has to support.
		return useNone
	case *ssa.DebugRef:
		return useNone
	case *ssa.Call:
		return classifyCallUse(ref.Common(), val)
	case *ssa.Defer:
		return classifyCallUse(ref.Common(), val)
	case *ssa.Go:
		return classifyCallUse(ref.Common(), val)
	case *ssa.MakeInterface:
		// Converting the value to an interface of its methods is the same
		// restriction as calling one of them, and the underlying type would
		// additionally change the dynamic type the conversion stores.
		return useMethodSet
	case *ssa.ChangeInterface:
		return useMethodSet
	case *ssa.MakeClosure:
		// A bound method value captures the receiver, so it needs the same
		// method set as a call of the method. A generic method cannot live
		// in the emulated interface either.
		if fn, ok := ref.Fn.(*ssa.Function); ok {
			if method, ok := fn.Object().(*types.Func); ok && isGenericMethod(method) {
				return useGenericMethod
			}
		}
		return useMethodSet
	case *ssa.BinOp:
		// Equality an interface value supports compares the dynamic type and
		// value, which an emulated interface holding the original value does
		// too, so equality with another value of the same type stays concrete.
		// Comparing a nil-able non-interface value with nil needs the value's
		// exact type: an interface holding a typed nil is not nil, so the
		// emulated interface would silently change the result. A constant
		// operand other than nil is converted to the operand's named type,
		// which the emulated interface cannot convert to.
		if ref.Op == token.EQL || ref.Op == token.NEQ {
			other := ref.X
			if other == val {
				other = ref.Y
			}
			c, isConst := other.(*ssa.Const)
			if !isConst {
				return useConcrete
			}
			if c.IsNil() {
				if _, isIface := val.Type().Underlying().(*types.Interface); isIface {
					return useConcrete
				}
				return useExact
			}
		}
		return useExact
	case *ssa.Index, *ssa.IndexAddr, *ssa.Slice, *ssa.Range, *ssa.Lookup,
		*ssa.Field, *ssa.FieldAddr:
		// Reading an element, a field or a sub-slice, or ranging over the
		// value, needs its structure; an interface value has none.
		return useExact
	}
	// Typed arguments, assignments, conversions, arithmetic, conditions,
	// sends and returns all need the value's exact type, which the emulated
	// interface replaces.
	return useExact
}

// classifyCallUse reports whether a call, defer or go instruction uses val as
// the receiver of a method call. Only an interface method call carries
// CallCommon.Method; a call of a concrete method is a call of the method's
// *ssa.Function, which is recognisable by its receiver.
func classifyCallUse(call *ssa.CallCommon, val ssa.Value) varUseKind {
	if len(call.Args) > 0 && call.Args[0] == val {
		if call.Method != nil {
			return useMethodSet
		}
		if fn, ok := call.Value.(*ssa.Function); ok && fn.Signature.Recv() != nil {
			if method, ok := fn.Object().(*types.Func); ok && isGenericMethod(method) {
				return useGenericMethod
			}
			return useMethodSet
		}
	}
	// Passing the value as an argument, or to any builtin, needs its exact
	// type. The builtins that read the value's structure, like len and clear,
	// need it too, and the others do not accept the emulated interface or
	// print it differently from the original concrete value.
	return useExact
}

func (fc *funcConverter) convertBlock(astFunc *AstFunc, ssaBlock *ssa.BasicBlock, astBlock *AstBlock) error {
	astBlock.HasRefs = len(ssaBlock.Preds) != 0
	fc.preStmts = nil
	fc.constVars = make(map[*ssa.Const]string)

	defineTypedVar := func(r ssa.Value, typ types.Type, expr ast.Expr) ast.Stmt {
		if isVoidType(typ) {
			return &ast.ExprStmt{X: expr}
		}
		if tuple, ok := typ.(*types.Tuple); ok {
			assignStmt := &ast.AssignStmt{Tok: token.ASSIGN, Rhs: []ast.Expr{expr}}
			localTuple := true
			tmpVars := make(map[string]types.Type)

			for i := range tuple.Len() {
				name, typ, hasRefs := fc.tupleVarNameAndType(r, i)
				tmpVars[name] = typ
				if hasRefs {
					localTuple = false
				}
				assignStmt.Lhs = append(assignStmt.Lhs, ast.NewIdent(name))
			}

			if !localTuple {
				maps.Copy(astFunc.Vars, tmpVars)
			}

			return assignStmt
		}

		refs := r.Referrers()
		if refs == nil || len(*refs) == 0 {
			return ah.AssignStmt(ast.NewIdent("_"), expr)
		}

		localVar := !fc.promotedAcrossBlocks[r]
		for _, refInstr := range *refs {
			if _, ok := refInstr.(*ssa.Phi); ok || refInstr.Block() != ssaBlock {
				localVar = false
			}
		}

		newName := fc.getVarName(r)
		assignStmt := ah.AssignDefineStmt(ast.NewIdent(newName), expr)
		if !localVar {
			assignStmt.Tok = token.ASSIGN
			astFunc.Vars[newName] = typ
		}
		return assignStmt
	}
	defineVar := func(r ssa.Value, expr ast.Expr) ast.Stmt {
		return defineTypedVar(r, r.Type(), expr)
	}

	var operands [2]*ssa.Value
	for _, instr := range ssaBlock.Instrs[:len(ssaBlock.Instrs)-1] {
		if instr == MarkerInstr {
			if fc.markerInstrCallback == nil {
				panic("marker callback is nil")
			}
			astBlock.Body = append(astBlock.Body, nil)
			continue
		}

		if v, ok := instr.(ssa.Value); ok && fc.hiddenFields[v] != nil {
			continue
		}
		var stmt ast.Stmt
		switch instr := instr.(type) {
		case *ssa.Alloc:
			varType := instr.Type().Underlying().(*types.Pointer).Elem()
			_, structParam := fc.structParamAllocs[instr]
			if structParam {
				varType = fc.structParamAllocs[instr]
			}
			// The allocation's element type is the type of the variable that
			// stands for it, so it has to be written as itself. Convert would
			// otherwise substitute the emulated interface of an unexported
			// type of another package, and the generated file then either
			// fails its own typecheck or reports an unrelated error on a
			// variable the user never wrote.
			if !fc.tc.writesExact(varType) {
				return fmt.Errorf("variable %s: type %s: %w", fc.getVarName(instr), varType, ErrUnwritableVarType)
			}
			varExpr, err := fc.tc.Convert(varType)
			if err != nil {
				return err
			}
			if resultName, ok := fc.namedResultAllocs[instr]; ok {
				// Deferred calls must update the named result before it reaches the caller.
				stmt = defineVar(instr, &ast.UnaryExpr{Op: token.AND, X: ast.NewIdent(resultName)})
			} else if structParam {
				stmt = defineTypedVar(instr, types.NewPointer(varType), ah.CallExprByName("new", varExpr))
			} else {
				stmt = defineVar(instr, ah.CallExprByName("new", varExpr))
			}
		case *ssa.BinOp:
			xExpr, yExpr, err := fc.binOpOperands(instr)
			if err != nil {
				return err
			}

			stmt = defineVar(instr, &ast.BinaryExpr{
				X:  xExpr,
				Op: instr.Op,
				Y:  yExpr,
			})
		case *ssa.Call:
			callFunExpr, err := fc.convertCall(instr.Call)
			if err != nil {
				return err
			}
			stmt = defineVar(instr, callFunExpr)
		case *ssa.ChangeInterface, *ssa.ChangeType, *ssa.Convert, *ssa.MultiConvert, *ssa.MakeInterface, *ssa.SliceToArrayPointer:
			// All conversion instructions have one operand and produce a value.
			value := instr.(ssa.Value)
			operand := *instr.Operands(operands[:0])[0]
			operandExpr, err := fc.conversionOperand(operand, value.Type())
			if err != nil {
				return err
			}
			castExpr, err := fc.castCallExpr(value.Type(), operandExpr)
			if err != nil {
				return err
			}
			stmt = defineVar(value, castExpr)
		case *ssa.Defer:
			callExpr, err := fc.convertCall(instr.Call)
			if err != nil {
				return err
			}
			stmt = &ast.DeferStmt{Call: callExpr}
		case *ssa.Extract:
			name := fc.tupleVarName(instr.Tuple, instr.Index)
			stmt = defineVar(instr, ast.NewIdent(name))
		case *ssa.Field:
			if param, ok := structParamPointer(instr.X.Type()); ok && fc.structParamAlloc(instr.X) == nil {
				return fmt.Errorf("field %d not found in %v", instr.Field, param)
			}
			field, err := getField(instr.X.Type(), instr.Field)
			if err != nil {
				return err
			}
			xExpr, err := fc.fieldBase(instr.X)
			if err != nil {
				return err
			}
			stmt = defineVar(instr, ah.SelectExpr(xExpr, ast.NewIdent(field.Name())))
		case *ssa.FieldAddr:
			if param, ok := structParamPointer(instr.X.Type()); ok && fc.structParamAlloc(instr.X) == nil {
				return fmt.Errorf("field %d not found in %v", instr.Field, param)
			}
			field, err := getField(instr.X.Type(), instr.Field)
			if err != nil {
				return err
			}

			if field.Name() == "_" {
				// Blank fields cannot be referenced; the store to them is a
				// no-op, but its value expression may still have side effects.
				fieldType := instr.Type().Underlying().(*types.Pointer).Elem()
				fieldTypeExpr, err := fc.tc.Convert(fieldType)
				if err != nil {
					return err
				}
				stmt = defineVar(instr, ah.CallExprByName("new", fieldTypeExpr))
				break
			}

			xExpr, err := fc.fieldBase(instr.X)
			if err != nil {
				return err
			}
			stmt = defineVar(instr, &ast.UnaryExpr{
				Op: token.AND,
				X:  ah.SelectExpr(xExpr, ast.NewIdent(field.Name())),
			})
		case *ssa.Go:
			callExpr, err := fc.convertCall(instr.Call)
			if err != nil {
				return err
			}
			stmt = &ast.GoStmt{Call: callExpr}
		case *ssa.Index, *ssa.IndexAddr, *ssa.Lookup:
			args := instr.Operands(operands[:0])
			xExpr, err := fc.convertSsaValue(*args[0])
			if err != nil {
				return err
			}
			xExpr = derefTypeParamPointer(xExpr, (*args[0]).Type())
			indexExpr, err := fc.indexOperand(*args[0], *args[1])
			if err != nil {
				return err
			}
			var indexed ast.Expr = ah.IndexExprByExpr(xExpr, indexExpr)
			if _, address := instr.(*ssa.IndexAddr); address {
				indexed = &ast.UnaryExpr{Op: token.AND, X: indexed}
			}
			if lookup, ok := instr.(*ssa.Lookup); ok && lookup.CommaOk {
				stmt = fc.commaOkAssign(astFunc.Vars, lookup, indexed)
			} else {
				stmt = defineVar(instr.(ssa.Value), indexed)
			}
		case *ssa.MakeChan, *ssa.MakeMap, *ssa.MakeSlice:
			value := instr.(ssa.Value)
			typeExpr, err := fc.tc.Convert(value.Type())
			if err != nil {
				return err
			}
			makeExpr := ah.CallExprByName("make", typeExpr)
			args := instr.Operands(operands[:0])
			// A channel size or map reservation is optional; both slice bounds are required.
			if len(args) == 1 && *args[0] == nil {
				args = nil
			}
			for _, arg := range args {
				argExpr, err := fc.convertSsaValue(*arg)
				if err != nil {
					return err
				}
				makeExpr.Args = append(makeExpr.Args, argExpr)
			}
			stmt = defineVar(value, makeExpr)
		case *ssa.MapUpdate:
			mapExpr, err := fc.convertSsaValue(instr.Map)
			if err != nil {
				return err
			}
			keyExpr, err := fc.convertAssignable(instr.Key)
			if err != nil {
				return err
			}
			valueExpr, err := fc.convertAssignable(instr.Value)
			if err != nil {
				return err
			}
			stmt = ah.AssignStmt(ah.IndexExprByExpr(mapExpr, keyExpr), valueExpr)
		case *ssa.Next:
			okName, _ := fc.declareTupleVar(astFunc.Vars, instr, 0)
			keyName, _ := fc.declareTupleVar(astFunc.Vars, instr, 1)
			valName, _ := fc.declareTupleVar(astFunc.Vars, instr, 2)

			if instr.IsString {
				runeIdxName := fc.tupleVarName(instr.Iter, 0)
				iterValName := fc.tupleVarName(instr.Iter, 1)
				offsetsName := fc.tupleVarName(instr.Iter, 2)

				stmt = ah.BlockStmt(
					ah.AssignStmt(ast.NewIdent(okName), &ast.BinaryExpr{
						X:  ast.NewIdent(runeIdxName),
						Op: token.LSS,
						Y:  ah.CallExprByName("len", ast.NewIdent(iterValName)),
					}),
					&ast.IfStmt{
						Cond: ast.NewIdent(okName),
						Body: ah.BlockStmt(
							&ast.AssignStmt{
								Lhs: []ast.Expr{ast.NewIdent(keyName), ast.NewIdent(valName)},
								Tok: token.ASSIGN,
								Rhs: []ast.Expr{ah.IndexExprByExpr(ast.NewIdent(offsetsName), ast.NewIdent(runeIdxName)), ah.IndexExprByExpr(ast.NewIdent(iterValName), ast.NewIdent(runeIdxName))},
							},
							&ast.IncDecStmt{X: ast.NewIdent(runeIdxName), Tok: token.INC},
						),
					},
				)
			} else {
				stmt = &ast.AssignStmt{
					Lhs: []ast.Expr{ast.NewIdent(okName), ast.NewIdent(keyName), ast.NewIdent(valName)},
					Tok: token.ASSIGN,
					Rhs: []ast.Expr{ah.CallExprByName(fc.getVarName(instr.Iter))},
				}
			}
		case *ssa.Phi:
			phiName := fc.getVarName(instr)
			astFunc.Vars[phiName] = instr.Type()

			for predIdx, edge := range instr.Edges {
				edgeExpr, err := fc.convertSsaValue(edge)
				if err != nil {
					return err
				}

				blockIdx := ssaBlock.Preds[predIdx].Index
				astFunc.Blocks[blockIdx].Phi = append(astFunc.Blocks[blockIdx].Phi, ah.AssignStmt(ast.NewIdent(phiName), edgeExpr))
			}
		case *ssa.Range:
			xExpr, err := fc.convertSsaValue(instr.X)
			if err != nil {
				return err
			}
			typ := RangeType(instr.X.Type())
			if typ != nil && isStringType(typ) {
				runeIdxName := fc.tupleVarName(instr, 0)
				iterValName := fc.tupleVarName(instr, 1)
				offsetsName := fc.tupleVarName(instr, 2)

				astFunc.Vars[runeIdxName] = types.Typ[types.Int]
				astFunc.Vars[iterValName] = types.NewSlice(types.Typ[types.Rune])
				astFunc.Vars[offsetsName] = types.NewSlice(types.Typ[types.Int])

				idxName := fc.tupleVarName(instr, 3)
				runeName := fc.tupleVarName(instr, 4)

				stmt = ah.BlockStmt(
					&ast.RangeStmt{
						Key:   ast.NewIdent(idxName),
						Value: ast.NewIdent(runeName),
						Tok:   token.DEFINE,
						X:     xExpr,
						Body: ah.BlockStmt(
							ah.AssignStmt(ast.NewIdent(iterValName), ah.CallExprByName("append", ast.NewIdent(iterValName), ast.NewIdent(runeName))),
							ah.AssignStmt(ast.NewIdent(offsetsName), ah.CallExprByName("append", ast.NewIdent(offsetsName), ast.NewIdent(idxName))),
						),
					},
					ah.AssignStmt(ast.NewIdent(runeIdxName), ah.IntLit(0)),
				)
			} else if m, ok := typ.(*types.Map); ok {
				makeIterExpr, nextType, err := makeMapIteratorPolyfill(fc.tc, m)
				if err != nil {
					return err
				}

				stmt = defineTypedVar(instr, nextType, ah.CallExpr(makeIterExpr, xExpr))
			} else {
				return fmt.Errorf("range over %v: no map or string type", instr.X.Type())
			}
		case *ssa.Select:
			const reservedTupleIdx = 2

			indexName, _ := fc.declareTupleVar(astFunc.Vars, instr, 0)
			okName, okHasRefs := fc.declareTupleVar(astFunc.Vars, instr, 1)

			var stmts []ast.Stmt

			recvIndex := 0
			for idx, state := range instr.States {
				chanExpr, err := fc.convertSsaValue(state.Chan)
				if err != nil {
					return err
				}

				var commStmt ast.Stmt
				switch state.Dir {
				case types.SendOnly:
					valueExpr, err := fc.convertAssignable(state.Send)
					if err != nil {
						return err
					}
					commStmt = &ast.SendStmt{Chan: chanExpr, Value: valueExpr}
				case types.RecvOnly:
					valName, _ := fc.declareTupleVar(astFunc.Vars, instr, reservedTupleIdx+recvIndex)
					recvExpr := &ast.UnaryExpr{Op: token.ARROW, X: chanExpr}
					if okHasRefs {
						commStmt = &ast.AssignStmt{
							Lhs: []ast.Expr{ast.NewIdent(valName), ast.NewIdent(okName)},
							Tok: token.ASSIGN,
							Rhs: []ast.Expr{recvExpr},
						}
					} else {
						commStmt = ah.AssignStmt(ast.NewIdent(valName), recvExpr)
					}
					recvIndex++
				default:
					return fmt.Errorf("not supported select chan dir %d: %w", state.Dir, ErrUnsupported)
				}

				stmts = append(stmts, &ast.CommClause{
					Comm: commStmt,
					Body: []ast.Stmt{
						ah.AssignStmt(ast.NewIdent(indexName), ah.IntLit(idx)),
					},
				})
			}

			if !instr.Blocking {
				stmts = append(stmts, &ast.CommClause{Body: []ast.Stmt{ah.AssignStmt(ast.NewIdent(indexName), ah.IntLit(len(instr.States)))}})
			}

			stmt = &ast.SelectStmt{Body: ah.BlockStmt(stmts...)}
		case *ssa.Send:
			chanExpr, err := fc.convertSsaValue(instr.Chan)
			if err != nil {
				return err
			}
			valExpr, err := fc.convertAssignable(instr.X)
			if err != nil {
				return err
			}
			stmt = &ast.SendStmt{
				Chan:  chanExpr,
				Value: valExpr,
			}
		case *ssa.Slice:
			valExpr, err := fc.convertSsaValue(instr.X)
			if err != nil {
				return err
			}
			valExpr = derefTypeParamPointer(valExpr, instr.X.Type())
			sliceExpr := &ast.SliceExpr{X: valExpr}
			if instr.Low != nil {
				sliceExpr.Low, err = fc.sliceOperand(instr, instr.Low)
				if err != nil {
					return err
				}
			}
			if instr.High != nil {
				sliceExpr.High, err = fc.sliceOperand(instr, instr.High)
				if err != nil {
					return err
				}
			}
			if instr.Max != nil {
				sliceExpr.Max, err = fc.sliceOperand(instr, instr.Max)
				if err != nil {
					return err
				}
			}
			// Slicing an array, or a slice of another named type, yields the
			// unnamed element slice type, while the instruction keeps its own
			// named type. Convert back so method calls and interface
			// conversions on the value keep typechecking. Slicing an
			// instruction whose type cannot be named, such as an unexported
			// type of another package, keeps the unnamed type.
			var sliceValue ast.Expr = sliceExpr
			if fc.tc.canName(instr.Type()) {
				typeExpr, err := fc.tc.Convert(instr.Type())
				if err != nil {
					return err
				}
				sliceValue = ah.CallExpr(&ast.ParenExpr{X: typeExpr}, sliceExpr)
			}
			stmt = defineVar(instr, sliceValue)
		case *ssa.Store:
			addrExpr, err := fc.convertSsaValue(instr.Addr)
			if err != nil {
				return err
			}
			valExpr, err := fc.convertAssignable(instr.Val)
			if err != nil {
				return err
			}
			if core := fc.structParamAlloc(instr.Addr); core != nil {
				castExpr, err := fc.castCallExpr(core, valExpr)
				if err != nil {
					return err
				}
				valExpr = castExpr
			}
			stmt = ah.AssignStmt(&ast.StarExpr{X: addrExpr}, valExpr)
		case *ssa.TypeAssert:
			valExpr, err := fc.convertSsaValue(instr.X)
			if err != nil {
				return err
			}

			assertTypeExpr, err := fc.tc.Convert(instr.AssertedType)
			if err != nil {
				return err
			}

			typeAssertExpr := &ast.TypeAssertExpr{X: valExpr, Type: assertTypeExpr}
			if instr.CommaOk {
				stmt = fc.commaOkAssign(astFunc.Vars, instr, typeAssertExpr)
			} else {
				stmt = defineVar(instr, typeAssertExpr)
			}
		case *ssa.UnOp:
			valExpr, err := fc.unOpOperand(instr)
			if err != nil {
				return err
			}
			if instr.CommaOk {
				if instr.Op != token.ARROW {
					return fmt.Errorf("unary operator %q in %v: %w", instr.Op, instr, ErrUnsupported)
				}

				stmt = fc.commaOkAssign(astFunc.Vars, instr, &ast.UnaryExpr{
					Op: token.ARROW,
					X:  valExpr,
				})
			} else if instr.Op == token.MUL {
				var expr ast.Expr = &ast.StarExpr{X: valExpr}
				if fc.isStructParamAlloc(instr.X) {
					castExpr, err := fc.castCallExpr(instr.Type(), expr)
					if err != nil {
						return err
					}
					expr = castExpr
				}
				stmt = defineVar(instr, expr)
			} else {
				stmt = defineVar(instr, &ast.UnaryExpr{Op: instr.Op, X: valExpr})
			}
		case *ssa.MakeClosure:
			anonFunc := instr.Fn.(*ssa.Function)
			if strings.HasSuffix(anonFunc.Name(), "$bound") {
				recvExpr, err := fc.fieldBase(instr.Bindings[0])
				if err != nil {
					return err
				}
				methodName := strings.TrimSuffix(anonFunc.Name(), "$bound")
				methodName, _, _ = strings.Cut(methodName, "[")
				methodExpr, err := fc.indexWithTypeArgs(ah.SelectExpr(recvExpr, ast.NewIdent(methodName)), methodTypeArgs(anonFunc))
				if err != nil {
					return err
				}
				stmt = defineVar(instr, methodExpr)
				break
			}

			anonFuncName, err := fc.getAnonFunctionName(anonFunc)
			if err != nil {
				return err
			}
			if anonFuncName == nil {
				return fmt.Errorf("make closure for non anon func %q: %w", anonFunc.Name(), ErrUnsupported)
			}

			callExpr := &ast.CallExpr{Fun: anonFuncName}
			for _, freeVar := range instr.Bindings {
				varExr, err := fc.convertSsaValue(freeVar)
				if err != nil {
					return err
				}
				callExpr.Args = append(callExpr.Args, varExr)
			}

			stmt = defineVar(instr, callExpr)
		case *ssa.RunDefers, *ssa.DebugRef:
			// ignored
			continue
		default:
			return fmt.Errorf("instruction %v: %w", instr, ErrUnsupported)
		}

		if stmt != nil {
			setStmtPos(stmt, instr.Pos())
			if len(fc.preStmts) > 0 {
				astBlock.Body = append(astBlock.Body, fc.preStmts...)
				fc.preStmts = nil
			}
			astBlock.Body = append(astBlock.Body, stmt)
		}
	}
	if len(fc.preStmts) > 0 {
		astBlock.Body = append(astBlock.Body, fc.preStmts...)
		fc.preStmts = nil
	}

	exitInstr := ssaBlock.Instrs[len(ssaBlock.Instrs)-1]
	switch exit := exitInstr.(type) {
	case *ssa.Jump:
		targetBlockIdx := ssaBlock.Succs[0].Index
		astBlock.Exit = fc.gotoStmt(targetBlockIdx)
	case *ssa.If:
		tblock := ssaBlock.Succs[0].Index
		fblock := ssaBlock.Succs[1].Index

		condExpr, err := fc.convertSsaValue(exit.Cond)
		if err != nil {
			return err
		}

		astBlock.Exit = &ast.IfStmt{
			If:   exit.Pos(),
			Cond: condExpr,
			Body: ah.BlockStmt(fc.gotoStmt(tblock)),
			Else: ah.BlockStmt(fc.gotoStmt(fblock)),
		}
	case *ssa.Return:
		exitStmt := &ast.ReturnStmt{Return: exit.Pos()}
		for i, result := range exit.Results {
			if fc.structParamAlloc(result) != nil {
				// Return the same pointer for repeated uses of one allocation.
				if prev := slices.Index(exit.Results[:i], result); prev >= 0 {
					exitStmt.Results = append(exitStmt.Results, exitStmt.Results[prev])
					continue
				}
				resultExpr, stmts, err := fc.materializeStructParamPtr(result.(*ssa.Alloc))
				if err != nil {
					return err
				}
				astBlock.Body = append(astBlock.Body, stmts...)
				exitStmt.Results = append(exitStmt.Results, resultExpr)
				continue
			}
			resultExpr, err := fc.convertSsaValue(result)
			if err != nil {
				return err
			}
			exitStmt.Results = append(exitStmt.Results, resultExpr)
		}
		astBlock.Exit = exitStmt
	case *ssa.Panic:
		panicArgExpr, err := fc.convertSsaValue(exit.X)
		if err != nil {
			return err
		}
		panicStmt := &ast.ExprStmt{X: ah.CallExprByName("panic", panicArgExpr)}
		setStmtPos(panicStmt, exit.Pos())
		astBlock.Exit = panicStmt
	default:
		return fmt.Errorf("exit instruction %v: %w", exit, ErrUnsupported)
	}

	return nil
}

func (fc *funcConverter) getAnonFuncName(idx int) string {
	return fmt.Sprintf(fc.namePrefix+"anonFunc%d", idx)
}

func (fc *funcConverter) convertAnonFuncs(anonFuncs []*ssa.Function) ([]ast.Stmt, error) {
	var stmts []ast.Stmt

	for i, anonFunc := range anonFuncs {
		anonLit, err := fc.convertSignatureToFuncLit(anonFunc.Signature)
		if err != nil {
			return nil, err
		}
		for j, param := range anonFunc.Params {
			field := anonLit.Type.Params.List[j]
			if len(field.Names) == 0 {
				field.Names = []*ast.Ident{ast.NewIdent(fc.bindingName(param.Name()))}
			}
		}
		// Assign the names before converting the body so that its references
		// to the same free variables use the same spelling.
		freeVarNames := make([]string, len(anonFunc.FreeVars))
		for j, freeVar := range anonFunc.FreeVars {
			freeVarNames[j] = fc.freeVarName(freeVar)
		}
		anonStmts, err := fc.convertToStmts(anonFunc)
		if err != nil {
			return nil, err
		}
		anonLit.Body = ah.BlockStmt(anonStmts...)

		if len(anonFunc.FreeVars) > 0 {
			var closureVars []*types.Var
			for j, freeVar := range anonFunc.FreeVars {
				closureVars = append(closureVars, types.NewVar(token.NoPos, nil, freeVarNames[j], freeVar.Type()))
			}

			makeClosureType := types.NewSignatureType(nil, nil, nil, types.NewTuple(closureVars...), types.NewTuple(
				types.NewVar(token.NoPos, nil, "", anonFunc.Signature),
			), false)

			makeClosureLit, err := fc.convertSignatureToFuncLit(makeClosureType)
			if err != nil {
				return nil, err
			}
			makeClosureLit.Body = ah.BlockStmt(ah.ReturnStmt(anonLit))
			anonLit = makeClosureLit
		}

		stmts = append(stmts, ah.AssignDefineStmt(ast.NewIdent(fc.getAnonFuncName(i)), anonLit))
	}
	return stmts, nil
}

func (fc *funcConverter) convertToStmts(ssaFunc *ssa.Function) ([]ast.Stmt, error) {
	previousResultAllocs := fc.namedResultAllocs
	fc.namedResultAllocs = make(map[*ssa.Alloc]string)
	defer func() { fc.namedResultAllocs = previousResultAllocs }()
	results := ssaFunc.Signature.Results()
	var hasDefer bool
	for _, block := range ssaFunc.Blocks {
		for _, instr := range block.Instrs {
			if _, ok := instr.(*ssa.Defer); ok {
				hasDefer = true
				break
			}
		}
	}
	for i := 0; hasDefer && i < results.Len(); i++ {
		name := fc.bindingName(results.At(i).Name())
		if name == "" || name == "_" {
			continue
		}
		var resultAlloc *ssa.Alloc
		valid := true
		for _, block := range ssaFunc.Blocks {
			ret, ok := block.Instrs[len(block.Instrs)-1].(*ssa.Return)
			if !ok {
				continue
			}
			load, ok := ret.Results[i].(*ssa.UnOp)
			if !ok || load.Op != token.MUL {
				valid = false
				break
			}
			alloc, ok := load.X.(*ssa.Alloc)
			if !ok || alloc.Parent() != ssaFunc || !types.Identical(alloc.Type().(*types.Pointer).Elem(), results.At(i).Type()) {
				valid = false
				break
			}
			if resultAlloc != nil && resultAlloc != alloc {
				valid = false
				break
			}
			resultAlloc = alloc
		}
		if valid && resultAlloc != nil {
			fc.namedResultAllocs[resultAlloc] = name
		}
	}
	fc.indexStructParamAllocs(ssaFunc)
	fc.indexPromotedFields(ssaFunc)
	stmts, err := fc.convertAnonFuncs(ssaFunc.AnonFuncs)
	if err != nil {
		return nil, err
	}

	f := &AstFunc{
		Vars:   make(map[string]types.Type),
		Blocks: make([]*AstBlock, len(ssaFunc.Blocks)),
	}
	for i := range f.Blocks {
		f.Blocks[i] = &AstBlock{Index: ssaFunc.Blocks[i].Index}
	}

	for i, ssaBlock := range ssaFunc.Blocks {
		if err := fc.convertBlock(f, ssaBlock, f.Blocks[i]); err != nil {
			return nil, err
		}
	}

	groupedVar := make(map[types.Type][]string)
	for varName, varType := range f.Vars {
		exists := false
		for groupedType, names := range groupedVar {
			if types.Identical(varType, groupedType) {
				groupedVar[groupedType] = append(names, varName)
				exists = true
				break
			}
		}
		if !exists {
			groupedVar[varType] = []string{varName}
		}
	}
	usesByName := fc.crossBlockVarUses()
	var specs []ast.Spec
	for varType, varNames := range groupedVar {
		uses := VarUses{}
		anyKnown := false
		for _, name := range varNames {
			groupUses, ok := usesByName[name]
			if !ok {
				// The value's only uses flow into the declaration itself, so it
				// says nothing about what the group has to support; the phi or
				// the value the group is assigned from carries those uses.
				continue
			}
			anyKnown = true
			uses.MethodSet = uses.MethodSet || groupUses.MethodSet
			uses.Concrete = uses.Concrete || groupUses.Concrete
			uses.Exact = uses.Exact || groupUses.Exact
			uses.GenericMethod = uses.GenericMethod || groupUses.GenericMethod
		}
		if !anyKnown {
			// Without any classified use the group keeps the method set, which
			// is the substitute that preserves the most of an unexported type
			// of another package.
			uses.MethodSet = true
		}
		typeExpr, err := fc.tc.ConvertVar(varType, uses)
		if err != nil {
			return nil, fmt.Errorf("variable %s: %w", strings.Join(varNames, ", "), err)
		}
		spec := &ast.ValueSpec{
			Type: typeExpr,
		}

		slices.Sort(varNames)
		for _, name := range varNames {
			spec.Names = append(spec.Names, ast.NewIdent(name))
		}
		specs = append(specs, spec)
	}
	// groupedVar is a map, so its iteration order is random. Sort the grouped
	// specs by their first (sorted, globally unique) name to keep the emitted
	// var block deterministic, which reproducible builds depend on.
	slices.SortFunc(specs, func(a, b ast.Spec) int {
		return strings.Compare(a.(*ast.ValueSpec).Names[0].Name, b.(*ast.ValueSpec).Names[0].Name)
	})
	if len(specs) > 0 {
		stmts = append(stmts, &ast.DeclStmt{Decl: &ast.GenDecl{
			Tok:   token.VAR,
			Specs: specs,
		}})
	}

	for _, block := range f.Blocks {
		if fc.markerInstrCallback != nil {
			var newBody []ast.Stmt
			for _, stmt := range block.Body {
				if stmt != nil {
					newBody = append(newBody, stmt)
				} else {
					newBody = append(newBody, fc.markerInstrCallback(f.Vars)...)
				}
			}
			block.Body = newBody
		}

		blockStmts := &ast.BlockStmt{List: append(block.Body, block.Phi...)}
		blockStmts.List = append(blockStmts.List, block.Exit)
		if block.HasRefs {
			stmts = append(stmts, &ast.LabeledStmt{Label: fc.getLabelName(block.Index), Stmt: blockStmts})
		} else {
			stmts = append(stmts, blockStmts)
		}
	}
	return stmts, nil
}

func (fc *funcConverter) convert(ssaFunc *ssa.Function) (*ast.FuncDecl, error) {
	funcDecl, err := fc.convertSignatureToFuncDecl(ssaFunc.Name(), ssaFunc.Signature)
	if err != nil {
		return nil, err
	}
	funcStmts, err := fc.convertToStmts(ssaFunc)
	if err != nil {
		return nil, err
	}
	funcDecl.Body = ah.BlockStmt(funcStmts...)
	return funcDecl, err
}
