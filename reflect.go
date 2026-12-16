package main

import (
	_ "embed"
	"encoding/json"
	"go/token"
	"go/types"
	"iter"
	"log"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/tools/go/ssa"
)

// reflectSignatureKey encodes the parameters and results of a signature, so
// that a call whose callee is not statically known can be matched with the
// functions which are known to reflect on some of their parameters.
//
// Go requires a function value call and an interface method implementation to
// have the same signature as the target it is called through, so a signature
// carries the parameter positions over to every call site of that shape. The
// receiver and any parameter names are left out, since they don't affect the
// parameter positions.
func reflectSignatureKey(sig *types.Signature) string {
	if sig == nil {
		return ""
	}
	unnamedVars := func(tuple *types.Tuple) []*types.Var {
		vars := make([]*types.Var, tuple.Len())
		for i := range vars {
			vars[i] = types.NewVar(token.NoPos, nil, "", tuple.At(i).Type())
		}
		return vars
	}
	bare := types.NewSignatureType(nil, nil, nil,
		types.NewTuple(unnamedVars(sig.Params())...),
		types.NewTuple(unnamedVars(sig.Results())...),
		sig.Variadic(),
	)
	return types.TypeString(bare, nil)
}

//go:embed reflect_abi_code.go
var reflectAbiCode string

func abiNamePatch(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}

	find := `return unsafe.String(n.DataChecked(1+i, "non-empty string"), l)`
	replace := `return _originalNames(unsafe.String(n.DataChecked(1+i, "non-empty string"), l))`

	str := strings.Replace(string(data), find, replace, 1)

	_, code, _ := strings.Cut(reflectAbiCode, "// Injected code below this line.")
	return str + code + `
//go:linkname _originalNameData go:garbleReflectNames
var _originalNameData string

func init() { _originalNamesInit(_originalNameData) }
`, nil
}

type reflectInspector struct {
	lpkg *listedPackage
	pkg  *types.Package

	propagatedInstr map[ssa.Instruction]bool
	seenEdges       map[reflectCallEdge]bool
	// Function literals have no types.Func name to put in the package cache.
	localReflectAPIs map[*ssa.Function]map[int]bool
	// walkedInstantiations holds the instantiations whose members were already
	// walked, so repeated passes over the package do not repeat that work.
	walkedInstantiations map[types.Type]bool
	// walkedTypes holds the named types whose members were already recorded.
	// A package can declare several distinct types with one name: a
	// package-level type and a local one, or locals in different functions.
	// They share one obfuscated name, so a recorded name says nothing about
	// the members of another type object with that name; only the object
	// itself does.
	walkedTypes map[types.Object]bool
	// globalStores holds the values written into each package-level variable.
	// SSA does not track referrers of a global, so the initializing writes are
	// indexed up front; a reflected global exposes whatever was stored in it.
	globalStores map[*ssa.Global][]ssa.Value
	// closureBindings holds, for every anonymous function of the package, the
	// values the MakeClosure sites bind to its free variables. A FreeVar names
	// no operand, so this is the only route from a captured value back to the
	// value the enclosing function produced.
	closureBindings map[*ssa.Function][][]ssa.Value
	// channelPositions holds the channel values this package stores into or
	// loads from a container position, keyed by that position. A channel
	// read out of a struct field, a slice element or a map entry is a
	// different SSA value from the one stored there, and the store can sit
	// in another function, so only the position connects the two.
	channelPositions map[channelPosition][]ssa.Value
	// reflectedParams holds the parameter positions whose argument a reflected
	// value depends on: a reflected receive sends it into a channel, and a
	// reflected field store writes it into an interface-carrying field. The
	// concrete type behind an interface parameter only exists at the caller's
	// argument, so the position is recorded for the caller and applied after
	// the pass.
	reflectedParams map[*ssa.Function]map[int]bool
	// fieldStores holds the interface-carrying values this package writes into
	// each field of a named struct type. A field read exposes the concrete
	// types stored into it, and the store can sit in another function than the
	// read, so the writes are indexed up front like the global ones.
	fieldStores map[fieldStoreKey][]ssa.Value
	// callSites holds the method calls this package makes, keyed by the storage
	// they receive. A container held in a package-level variable is a
	// *ssa.Global, which has no referrers at all, so the calls on it are only
	// reachable through an index like this one.
	callSites map[receiverPath][]*ssa.CallCommon
	// calleeCallSites holds the calls this package makes, keyed by the name the
	// dependency summaries use for their callee. A parameter a callee stores
	// into its own container only exists as the argument of these calls.
	calleeCallSites map[string][]*ssa.CallCommon
	// fieldParamStores and globalParamStores index the parameters the merged
	// dependency caches report as written into a container position, keyed the
	// way this package names that position.
	fieldParamStores  map[fieldPosition][]reflectParamStore
	globalParamStores map[string][]reflectParamStore
	// resultParams indexes the parameters a callee returns unchanged, keyed by
	// the callee's name.
	resultParams map[string][]reflectResultParam
	// paramStoresDone guards the summary scan, which only has to run once.
	paramStoresDone bool
	// seenParamStores and seenResultParams deduplicate the summaries this
	// package records for its own functions.
	seenParamStores  map[reflectParamStore]bool
	seenResultParams map[reflectResultParam]bool
	// funcParamCallsByFunc and funcParamCallsBySig index the recorded
	// function-parameter invocations by the named callee and by the signature
	// key of a dynamically called function value.
	funcParamCallsByFunc map[string][]reflectFuncParamCall
	funcParamCallsBySig  map[string][]reflectFuncParamCall
	seenFuncParamCalls   map[reflectFuncParamCall]bool

	result pkgCache
}

// channelPosition names a place which can hold a channel: one field of a
// struct type, or any element of a slice, array or map type, or a package-level
// variable. The container is named by its printed type because the compiler
// builds a fresh type object for the same slice type at every use, while
// identity of a named type object only holds within one package's type-check.
type channelPosition struct {
	container string
	field     int // the field index, or -1 for an element or an entry
}

// fieldStoreKey names one field of one named struct type. The type object is
// part of the key because two packages, or a package and a test variant, can
// declare distinct struct types which no structural comparison separates.
type fieldStoreKey struct {
	typ   types.Object
	field int
}

// Record all instances of reflection use, and don't obfuscate types which are used in reflection.
func (ri *reflectInspector) recordReflection(ssaPkg *ssa.Package) {
	if reflectSkipPkg[ssaPkg.Pkg.Path()] {
		return
	}

	// One pass only propagates reflection use to the functions analyzed after
	// the ones it learns from, so a chain of reflect-tainted calls can need one
	// pass per link. Repeat until a pass records nothing new.
	ri.indexGlobalStores(ssaPkg)
	ri.indexClosureBindings(ssaPkg)
	ri.indexChannelPositions(ssaPkg)
	ri.indexFieldStores(ssaPkg)
	ri.indexCallSites(ssaPkg)
	ri.indexParamSummaries()
	ri.recordParamStores(ssaPkg)
	ri.recordFuncParamInvokes(ssaPkg)
	ri.propagateFuncParamCalls(ssaPkg)
	ri.indexFuncParamCalls()
	for {
		prev := ri.recordedCount()
		ri.ignoreReflectedTypes(ssaPkg)
		// A reflected receive can mark a parameter of another function as
		// reflected after that function's own pass is over, so the positions
		// are applied here and the count makes the loop run again.
		ri.applyReflectedParams()
		if ri.recordedCount() == prev {
			return
		}
	}
}

// recordedCount measures how much has been recorded so far. Recording only ever
// adds, so [reflectInspector.recordReflection] is done once this stops growing.
// Note that reflected parameters count too: an API keeps taking new ones as
// more of its callees are found to use reflection.
func (ri *reflectInspector) recordedCount() int {
	n := len(ri.result.ReflectedObjects)
	for _, params := range ri.result.ReflectAPIs {
		n += 1 + len(params)
	}
	for _, positions := range ri.result.ReflectTypeParams {
		n += 1 + len(positions)
	}
	for _, params := range ri.localReflectAPIs {
		n += 1 + len(params)
	}
	return n
}

// scanPackageInstrs calls visit for every instruction of every function body in
// the package. A method body is not a package member, so the declared types'
// value and pointer method sets are scanned too, and a function nested in a body
// is reached through AnonFuncs rather than through Members. The owning function
// is passed along because an instruction's own parent cannot be asked for: a
// dead φ-node whose block has already been cleared can still sit in a block's
// instruction list, and [ssa.Instruction.Parent] would dereference that nil
// block.
func scanPackageInstrs(ssaPkg *ssa.Package, visit func(*ssa.Function, ssa.Instruction)) {
	var scan func(fn *ssa.Function)
	scan = func(fn *ssa.Function) {
		for _, anon := range fn.AnonFuncs {
			scan(anon)
		}
		for _, block := range fn.Blocks {
			for _, inst := range block.Instrs {
				visit(fn, inst)
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(ssaPkg.Members)) {
		switch memb := ssaPkg.Members[name].(type) {
		case *ssa.Function:
			scan(memb)
		case *ssa.Type:
			for _, typ := range []types.Type{memb.Type(), types.NewPointer(memb.Type())} {
				for method := range ssaPkg.Prog.MethodSets.MethodSet(typ).Methods() {
					fn := ssaPkg.Prog.MethodValue(method)
					if fn == nil {
						fn = ssaPkg.Prog.FuncValue(method.Obj().(*types.Func))
					}
					if fn != nil {
						scan(fn)
					}
				}
			}
		}
	}
}

// indexGlobalStores records the values written into package-level variables.
// SSA does not maintain referrers for a *ssa.Global, so the writes have to be
// collected by walking the package's functions once. A package-level variable
// is filled by whichever function owns the write, and a method body is not a
// package member, so the walk covers methods and their anonymous functions as
// well.
func (ri *reflectInspector) indexGlobalStores(ssaPkg *ssa.Package) {
	if ri.globalStores != nil {
		return
	}
	ri.globalStores = make(map[*ssa.Global][]ssa.Value)
	// A map and a channel are reference types, so a write into a
	// package-level one never stores to the global's address and would
	// otherwise be invisible here.
	scanPackageInstrs(ssaPkg, func(_ *ssa.Function, inst ssa.Instruction) {
		switch inst := inst.(type) {
		case *ssa.Store:
			if global := globalOfAddr(inst.Addr); global != nil {
				ri.globalStores[global] = append(ri.globalStores[global], inst.Val)
			}
		case *ssa.MapUpdate:
			if global := globalOfAddr(inst.Map); global != nil {
				ri.globalStores[global] = append(ri.globalStores[global], inst.Value)
			}
		case *ssa.Send:
			if global := globalOfAddr(inst.Chan); global != nil {
				ri.globalStores[global] = append(ri.globalStores[global], inst.X)
			}
		}
	})
}

// indexFieldStores records the interface-carrying values this package writes
// into a struct field. Reflection on a value reads back the concrete types
// stored into its interface-carrying fields, and the store may sit in a
// function the reflecting call never reaches: a prototype built in main and a
// method which ranges over it share no value the walker could follow.
func (ri *reflectInspector) indexFieldStores(ssaPkg *ssa.Package) {
	if ri.fieldStores != nil {
		return
	}
	ri.fieldStores = make(map[fieldStoreKey][]ssa.Value)
	scanPackageInstrs(ssaPkg, func(_ *ssa.Function, inst ssa.Instruction) {
		store, ok := inst.(*ssa.Store)
		if !ok || !hasInterfaceData(store.Val.Type()) {
			return
		}
		field, ok := store.Addr.(*ssa.FieldAddr)
		if !ok {
			return
		}
		if key, ok := fieldStoreKeyOf(field); ok {
			ri.fieldStores[key] = append(ri.fieldStores[key], store.Val)
		}
	})
}

// indexCallSites records the method calls of the package by receiver. A
// container held in a package-level variable is addressed by a *ssa.Global,
// whose referrers are always nil, so neither the calls which fill it nor the
// calls which read it are discoverable without an index.
func (ri *reflectInspector) indexCallSites(ssaPkg *ssa.Package) {
	if ri.callSites != nil {
		return
	}
	ri.callSites = make(map[receiverPath][]*ssa.CallCommon)
	ri.calleeCallSites = make(map[string][]*ssa.CallCommon)
	scanPackageInstrs(ssaPkg, func(_ *ssa.Function, inst ssa.Instruction) {
		call, ok := inst.(ssa.CallInstruction)
		if !ok {
			return
		}
		if name := staticCallName(call.Common()); name != "" {
			ri.calleeCallSites[name] = append(ri.calleeCallSites[name], call.Common())
		}
		recv := callReceiver(call.Common())
		if recv == nil {
			return
		}
		key := receiverPathOf(recv)
		ri.callSites[key] = append(ri.callSites[key], call.Common())
	})
}

// staticCallName returns the name a call is keyed by in the dependency
// summaries, or the empty string for a call whose implementation is only known
// dynamically. Such a call names an interface method or a function value,
// while the summaries key the implementation.
func staticCallName(call *ssa.CallCommon) string {
	callee := call.StaticCallee()
	if callee == nil {
		return ""
	}
	obj, _ := ssaFuncOrigin(callee).Object().(*types.Func)
	if obj == nil {
		return ""
	}
	name, _ := stripTypeArgs(reflectFuncName(obj))
	return name
}

// fieldPosition names one field of one named struct type across packages. The
// printed type stands in for the type object, which only identifies a field
// within one package's type check.
type fieldPosition struct {
	typ   string
	field int
}

// fieldPositionOfAddr names the field an address refers to, or reports false
// when the address is not a field of a named struct type.
func fieldPositionOfAddr(addr ssa.Value) (fieldPosition, bool) {
	field, ok := addr.(*ssa.FieldAddr)
	if !ok {
		return fieldPosition{}, false
	}
	typ := types.Unalias(field.X.Type())
	if pointer, ok := typ.Underlying().(*types.Pointer); ok {
		typ = pointer.Elem()
	}
	named, ok := types.Unalias(typ).(*types.Named)
	if !ok {
		return fieldPosition{}, false
	}
	return fieldPosition{typ: channelContainerName(named), field: field.Field}, true
}

// globalPositionName names a package-level variable across packages.
func globalPositionName(global *ssa.Global) string {
	return global.Pkg.Pkg.Path() + "." + global.Name()
}

// indexParamSummaries indexes the container stores and pass-through results the
// merged dependency caches recorded. Reflection here can reach a position whose
// store happened in another package, and only that package knows which of its
// parameters it wrote there.
func (ri *reflectInspector) indexParamSummaries() {
	if ri.fieldParamStores != nil {
		return
	}
	ri.fieldParamStores = make(map[fieldPosition][]reflectParamStore)
	ri.globalParamStores = make(map[string][]reflectParamStore)
	ri.resultParams = make(map[string][]reflectResultParam)
	for _, store := range ri.result.ReflectParamStores {
		if store.Global != "" {
			ri.globalParamStores[store.Global] = append(ri.globalParamStores[store.Global], store)
			continue
		}
		key := fieldPosition{typ: store.Type, field: store.Field}
		ri.fieldParamStores[key] = append(ri.fieldParamStores[key], store)
	}
	for _, result := range ri.result.ReflectResultParams {
		ri.resultParams[result.Func] = append(ri.resultParams[result.Func], result)
	}
}

// recordParamStores records which parameters this package's functions write into
// their own containers, and which results they return unchanged. The package
// that reflects on the container or the result is another process, and the
// concrete type behind a parameter only exists at its call sites, so the fact
// has to be recorded here, where the parameter and the position are both
// visible.
func (ri *reflectInspector) recordParamStores(ssaPkg *ssa.Package) {
	if ri.paramStoresDone {
		return
	}
	ri.paramStoresDone = true
	// The visitor sees a function's instructions together. Resolve its
	// summary key once, even when it contains many stores.
	var last *ssa.Function
	var name string
	scanPackageInstrs(ssaPkg, func(fun *ssa.Function, inst ssa.Instruction) {
		if fun != last {
			last, name = fun, declaredFuncName(fun)
		}
		if name == "" || fun.Signature.Params().Len() == 0 {
			return
		}
		switch inst := inst.(type) {
		case *ssa.Store:
			if !hasInterfaceData(inst.Val.Type()) {
				return
			}
			params := ri.paramSources(fun, inst.Val)
			if len(params) == 0 {
				return
			}
			if field, ok := fieldPositionOfAddr(inst.Addr); ok {
				for _, param := range params {
					ri.addParamStore(reflectParamStore{
						Func: name, Param: param, Type: field.typ, Field: field.field,
					})
				}
				return
			}
			if global := globalOfAddr(inst.Addr); global != nil {
				for _, param := range params {
					ri.addParamStore(reflectParamStore{
						Func: name, Param: param, Field: -1, Global: globalPositionName(global),
					})
				}
			}
		case *ssa.MapUpdate:
			global := globalOfAddr(inst.Map)
			if global == nil {
				return
			}
			for _, value := range []ssa.Value{inst.Value, inst.Key} {
				if !hasInterfaceData(value.Type()) {
					continue
				}
				for _, param := range ri.paramSources(fun, value) {
					ri.addParamStore(reflectParamStore{
						Func: name, Param: param, Field: -1, Global: globalPositionName(global),
					})
				}
			}
		case *ssa.Return:
			for i, result := range inst.Results {
				if !hasInterfaceData(result.Type()) {
					continue
				}
				for _, param := range ri.paramSources(fun, result) {
					ri.addResultParam(reflectResultParam{Func: name, Param: param, Result: i})
				}
			}
		}
	})
}

func (ri *reflectInspector) addParamStore(store reflectParamStore) {
	if ri.seenParamStores == nil {
		ri.seenParamStores = make(map[reflectParamStore]bool, len(ri.result.ReflectParamStores))
		for _, existing := range ri.result.ReflectParamStores {
			ri.seenParamStores[existing] = true
		}
	}
	if ri.seenParamStores[store] {
		return
	}
	ri.seenParamStores[store] = true
	ri.result.ReflectParamStores = append(ri.result.ReflectParamStores, store)
}

func (ri *reflectInspector) addResultParam(result reflectResultParam) {
	if ri.seenResultParams == nil {
		ri.seenResultParams = make(map[reflectResultParam]bool, len(ri.result.ReflectResultParams))
		for _, existing := range ri.result.ReflectResultParams {
			ri.seenResultParams[existing] = true
		}
	}
	if ri.seenResultParams[result] {
		return
	}
	ri.seenResultParams[result] = true
	ri.result.ReflectResultParams = append(ri.result.ReflectResultParams, result)
}

// declaredParamIndex returns the declared parameter position of param in fun.
// SSA method parameters include the receiver and generic functions can include
// synthetic leading parameters, neither of which is a declared position.
func declaredParamIndex(fun *ssa.Function, param *ssa.Parameter) int {
	pos := slices.Index(fun.Params, param)
	if pos < 0 {
		return -1
	}
	pos -= len(fun.Params) - fun.Signature.Params().Len()
	if pos < 0 {
		return -1
	}
	return pos
}

type callablePathStep struct {
	Kind  string
	Field int
}

// callableParamPath resolves the function-typed parameter a call invokes
// through, looking past conversions and fields or elements of a parameter's
// container value. The returned path holds the steps walked to reach the
// callable, and is empty when the callable is the parameter itself.
func callableParamPath(value ssa.Value) (*ssa.Parameter, []callablePathStep) {
	return callableParamPathSeen(value, make(map[ssa.Value]bool), make(map[ssa.Value]bool))
}

func callableParamPathSeen(value ssa.Value, seenValue, seenAddr map[ssa.Value]bool) (*ssa.Parameter, []callablePathStep) {
	if value == nil || seenValue[value] {
		return nil, nil
	}
	seenValue[value] = true
	switch value := value.(type) {
	case *ssa.Parameter:
		return value, nil
	case *ssa.ChangeType:
		return callableParamPathSeen(value.X, seenValue, seenAddr)
	case *ssa.ChangeInterface:
		return callableParamPathSeen(value.X, seenValue, seenAddr)
	case *ssa.MakeInterface:
		return callableParamPathSeen(value.X, seenValue, seenAddr)
	case *ssa.UnOp:
		if value.Op == token.MUL {
			return callableParamPathAddr(value.X, seenValue, seenAddr)
		}
	case *ssa.Alloc:
		return callableParamPathAddr(value, seenValue, seenAddr)
	case *ssa.Lookup:
		param, path := callableParamPathSeen(value.X, seenValue, seenAddr)
		if param == nil {
			return nil, nil
		}
		return param, append(path, callablePathStep{Kind: "map"})
	}
	return nil, nil
}

func callableParamPathAddr(addr ssa.Value, seenValue, seenAddr map[ssa.Value]bool) (*ssa.Parameter, []callablePathStep) {
	if addr == nil || seenAddr[addr] {
		return nil, nil
	}
	seenAddr[addr] = true
	switch addr := addr.(type) {
	case *ssa.FieldAddr:
		param, path := callableParamPathSeen(addr.X, seenValue, seenAddr)
		if param == nil {
			// A struct field address can also be nested in another
			// field's address.
			param, path = callableParamPathAddr(addr.X, seenValue, seenAddr)
		}
		if param == nil {
			return nil, nil
		}
		return param, append(path, callablePathStep{Kind: "field", Field: addr.Field})
	case *ssa.IndexAddr:
		param, path := callableParamPathSeen(addr.X, seenValue, seenAddr)
		if param == nil {
			return nil, nil
		}
		return param, append(path, callablePathStep{Kind: "slice"})
	case *ssa.Alloc:
		if refs := addr.Referrers(); refs != nil {
			for _, ref := range *refs {
				if store, ok := ref.(*ssa.Store); ok && store.Addr == addr {
					return callableParamPathSeen(store.Val, seenValue, seenAddr)
				}
			}
		}
	case *ssa.Parameter:
		return addr, nil
	case *ssa.UnOp:
		if addr.Op == token.MUL {
			return callableParamPathAddr(addr.X, seenValue, seenAddr)
		}
	}
	return nil, nil
}

func encodeFieldPath(path []callablePathStep) string {
	if len(path) == 0 {
		return ""
	}
	data, err := json.Marshal(path)
	if err != nil {
		return ""
	}
	return string(data)
}

func decodeFieldPath(encoded string) []callablePathStep {
	if encoded == "" {
		return nil
	}
	var path []callablePathStep
	if err := json.Unmarshal([]byte(encoded), &path); err != nil {
		return nil
	}
	return path
}

func funcSignature(typ types.Type) *types.Signature {
	if typ == nil {
		return nil
	}
	sig, _ := types.Unalias(typ).Underlying().(*types.Signature)
	return sig
}

// concreteValueType strips interface conversions from a value passed to a
// callback, exposing the type of the value the caller actually produced.
func concreteValueType(value ssa.Value) types.Type {
	switch value := value.(type) {
	case *ssa.MakeInterface:
		return concreteValueType(value.X)
	case *ssa.ChangeInterface:
		return concreteValueType(value.X)
	case *ssa.ChangeType:
		return concreteValueType(value.X)
	case *ssa.Convert:
		return concreteValueType(value.X)
	}
	return value.Type()
}

// packagePlainPath is the package path other packages spell a package with.
func packagePlainPath(path string) string {
	if sharedCache == nil {
		return path
	}
	lpkg, ok := sharedCache.ListedPackages.get(path)
	if !ok {
		return path
	}
	return lpkg.baseImportPath()
}

// recordFuncParamInvokes records the calls this package's functions make
// through their own function-typed parameters. A callback passed in from
// another package can reflect on the argument; only this package sees the
// invocation, and only the caller sees the callback's reflected positions.
func (ri *reflectInspector) recordFuncParamInvokes(ssaPkg *ssa.Package) {
	scanPackageInstrs(ssaPkg, func(fun *ssa.Function, inst ssa.Instruction) {
		callInst, ok := inst.(ssa.CallInstruction)
		if !ok {
			return
		}
		call := callInst.Common()
		param, path := callableParamPath(call.Value)
		if param == nil || param.Parent() != fun {
			return
		}
		if funcSignature(param.Type()) == nil && len(path) == 0 {
			return
		}
		funcParam := declaredParamIndex(fun, param)
		if funcParam < 0 {
			return
		}
		pathKey := encodeFieldPath(path)
		callSig := call.Signature()
		if callSig == nil {
			return
		}
		name := declaredFuncName(fun)
		sigKey := reflectSignatureKey(fun.Signature)
		if name == "" && sigKey == "" {
			return
		}
		first := len(call.Args) - callSig.Params().Len()
		if first < 0 {
			return
		}
		for argPos := range callSig.Params().Len() {
			arg := call.Args[first+argPos]
			params := ri.paramSources(fun, arg)
			if len(params) > 0 {
				for _, p := range params {
					ri.addFuncParamCall(reflectFuncParamCall{
						Func: name, Sig: sigKey, FuncParam: funcParam, Path: pathKey, ArgPos: argPos, Param: p,
					})
				}
				continue
			}
			typeRef := typeRefOf(concreteValueType(arg))
			if typeRef == "" {
				continue
			}
			ri.addFuncParamCall(reflectFuncParamCall{
				Func: name, Sig: sigKey, FuncParam: funcParam, Path: pathKey, ArgPos: argPos,
				Param: -1, TypeRef: typeRef,
			})
		}
	})
}

func (ri *reflectInspector) addFuncParamCall(call reflectFuncParamCall) {
	if call.Func == "" && call.Sig == "" {
		return
	}
	if call.Param < -1 {
		return
	}
	if call.Param < 0 && call.TypeRef == "" {
		return
	}
	if ri.seenFuncParamCalls == nil {
		ri.seenFuncParamCalls = make(map[reflectFuncParamCall]bool, len(ri.result.ReflectFuncParamCalls))
		for _, existing := range ri.result.ReflectFuncParamCalls {
			ri.seenFuncParamCalls[existing] = true
		}
	}
	if ri.seenFuncParamCalls[call] {
		return
	}
	ri.seenFuncParamCalls[call] = true
	ri.result.ReflectFuncParamCalls = append(ri.result.ReflectFuncParamCalls, call)
}

func (ri *reflectInspector) rebuildFuncParamCalls() {
	ri.funcParamCallsByFunc = make(map[string][]reflectFuncParamCall)
	ri.funcParamCallsBySig = make(map[string][]reflectFuncParamCall)
	for _, call := range ri.result.ReflectFuncParamCalls {
		if call.Func != "" {
			ri.funcParamCallsByFunc[call.Func] = append(ri.funcParamCallsByFunc[call.Func], call)
		}
		if call.Sig != "" {
			ri.funcParamCallsBySig[call.Sig] = append(ri.funcParamCallsBySig[call.Sig], call)
		}
	}
}

func (ri *reflectInspector) indexFuncParamCalls() {
	if ri.funcParamCallsByFunc != nil {
		return
	}
	ri.rebuildFuncParamCalls()
}

// propagateFuncParamCalls forwards invocation facts through helper functions:
// when a function passes one of its own function-typed parameters to a callee
// that invokes that callback, the same invocation reaches the outer function's
// parameter. Repeat until no new fact appears, so chains of helpers settle.
func (ri *reflectInspector) propagateFuncParamCalls(ssaPkg *ssa.Package) {
	for {
		ri.rebuildFuncParamCalls()
		before := len(ri.result.ReflectFuncParamCalls)
		scanPackageInstrs(ssaPkg, func(fun *ssa.Function, inst ssa.Instruction) {
			callInst, ok := inst.(ssa.CallInstruction)
			if !ok {
				return
			}
			call := callInst.Common()
			callSig := call.Signature()
			if callSig == nil {
				return
			}
			callName := ""
			if callee := call.StaticCallee(); callee != nil {
				if obj, ok := ssaFuncOrigin(callee).Object().(*types.Func); ok && obj != nil {
					callName = reflectFuncName(obj)
					callName, _ = stripTypeArgs(callName)
				}
			} else if call.Method != nil {
				callName = reflectFuncName(call.Method)
				callName, _ = stripTypeArgs(callName)
			}
			var facts []reflectFuncParamCall
			if callName != "" {
				facts = ri.funcParamCallsByFunc[callName]
			}
			if len(facts) == 0 {
				facts = ri.funcParamCallsBySig[reflectSignatureKey(callSig)]
			}
			if len(facts) == 0 {
				return
			}
			first := len(call.Args) - callSig.Params().Len()
			if first < 0 {
				return
			}
			name := declaredFuncName(fun)
			sigKey := reflectSignatureKey(fun.Signature)
			if name == "" && sigKey == "" {
				return
			}
			for _, fact := range facts {
				callbackPos := first + fact.FuncParam
				if callbackPos < first || callbackPos >= len(call.Args) {
					continue
				}
				param, path := callableParamPath(call.Args[callbackPos])
				if param == nil || param.Parent() != fun {
					continue
				}
				funcParam := declaredParamIndex(fun, param)
				if funcParam < 0 {
					continue
				}
				pathKey := encodeFieldPath(path)
				if fact.Param >= 0 {
					sourcePos := first + fact.Param
					if sourcePos < first || sourcePos >= len(call.Args) {
						continue
					}
					source := call.Args[sourcePos]
					params := ri.paramSources(fun, source)
					if len(params) > 0 {
						for _, p := range params {
							ri.addFuncParamCall(reflectFuncParamCall{
								Func: name, Sig: sigKey, FuncParam: funcParam, Path: pathKey, ArgPos: fact.ArgPos, Param: p,
							})
						}
						continue
					}
					typeRef := typeRefOf(concreteValueType(source))
					if typeRef == "" {
						continue
					}
					ri.addFuncParamCall(reflectFuncParamCall{
						Func: name, Sig: sigKey, FuncParam: funcParam, Path: pathKey, ArgPos: fact.ArgPos,
						Param: -1, TypeRef: typeRef,
					})
					continue
				}
				ri.addFuncParamCall(reflectFuncParamCall{
					Func: name, Sig: sigKey, FuncParam: funcParam, Path: pathKey, ArgPos: fact.ArgPos,
					Param: -1, TypeRef: fact.TypeRef,
				})
			}
		})
		if len(ri.result.ReflectFuncParamCalls) == before {
			return
		}
	}
}

// callbackReflectedParams returns the reflected parameter positions of the
// function value passed as a callback.
func (ri *reflectInspector) callbackReflectedParams(value ssa.Value, sig *types.Signature) map[int]bool {
	params := make(map[int]bool)
	callees := localCallees(value)
	if len(callees) > 0 {
		for _, callee := range callees {
			if positions := ri.localReflectAPIs[callee]; len(positions) > 0 {
				maps.Copy(params, positions)
			}
			if name := declaredFuncName(callee); name != "" {
				maps.Copy(params, ri.result.ReflectAPIs[name])
			}
		}
		return params
	}
	if sig != nil {
		maps.Copy(params, ri.result.ReflectAPIs[reflectSignatureKey(sig)])
	}
	return params
}

// applyFuncParamCalls links a callback argument's reflected parameter positions
// to the arguments the called function passes at its invocation sites.
func (ri *reflectInspector) applyFuncParamCalls(fun *ssa.Function, call *ssa.CallCommon, callName string, reflectParams map[int]bool) {
	callSig := call.Signature()
	if callSig == nil {
		return
	}
	var facts []reflectFuncParamCall
	if callName != "" {
		facts = ri.funcParamCallsByFunc[callName]
	}
	if len(facts) == 0 {
		facts = ri.funcParamCallsBySig[reflectSignatureKey(callSig)]
	}
	if len(facts) == 0 {
		return
	}
	first := len(call.Args) - callSig.Params().Len()
	if first < 0 {
		return
	}
	for _, fact := range facts {
		callbackPos := first + fact.FuncParam
		if callbackPos < first || callbackPos >= len(call.Args) {
			continue
		}
		callbacks := extractCallbackValues(call.Args[callbackPos], decodeFieldPath(fact.Path))
		for _, callback := range callbacks {
			reflected := ri.callbackReflectedParamsForValue(callback, fact.ArgPos)
			if !reflected {
				continue
			}
			ri.applyFuncParamCallSource(fun, call, first, fact, reflectParams)
			break
		}
	}
}

func (ri *reflectInspector) callbackReflectedParamsForValue(callback ssa.Value, argPos int) bool {
	callbackSig := funcSignature(callback.Type())
	if callbackSig == nil {
		return false
	}
	return ri.callbackReflectedParams(callback, callbackSig)[argPos]
}

func (ri *reflectInspector) applyFuncParamCallSource(fun *ssa.Function, call *ssa.CallCommon, first int, fact reflectFuncParamCall, reflectParams map[int]bool) {
	if fact.Param >= 0 {
		sourcePos := first + fact.Param
		if sourcePos < first || sourcePos >= len(call.Args) {
			return
		}
		param := ri.recordArgReflected(fun, call.Args[sourcePos], make(map[ssa.Value]bool))
		if param == nil {
			return
		}
		pos := declaredParamIndex(fun, param)
		if pos < 0 {
			return
		}
		reflectParams[pos] = true
		if flagDebug {
			log.Printf("reflect: %s marks param %d reflected via callback argument %d", fun, pos, fact.Param)
		}
		return
	}
	ri.recordTypeRef(fact.TypeRef)
}

// extractCallbackValues resolves a callback stored in fields or containers of
// an argument. Callers usually build those aggregates in SSA as allocations
// whose elements are separate stores, so the stored function value is only
// reachable through the container addresses.
func extractCallbackValues(value ssa.Value, path []callablePathStep) []ssa.Value {
	if len(path) == 0 {
		return []ssa.Value{value}
	}
	step := path[0]
	var values []ssa.Value
	switch step.Kind {
	case "field":
		values = extractStructFieldValues(value, step.Field)
	case "map":
		values = extractMapValues(value, make(map[ssa.Value]bool))
	case "slice":
		values = extractSliceValues(value, make(map[ssa.Value]bool))
	}
	if len(values) == 0 {
		return nil
	}
	var out []ssa.Value
	for _, value := range values {
		out = append(out, extractCallbackValues(value, path[1:])...)
	}
	return out
}

func extractStructFieldValues(value ssa.Value, field int) []ssa.Value {
	switch value := value.(type) {
	case *ssa.UnOp:
		if value.Op == token.MUL {
			return extractStructFieldValuesFromAddr(value.X, field)
		}
	case *ssa.Alloc:
		return extractStructFieldValuesFromAddr(value, field)
	case *ssa.FieldAddr:
		return extractStructFieldValuesFromAddr(value, field)
	case *ssa.ChangeType:
		return extractStructFieldValues(value.X, field)
	}
	return nil
}

func extractStructFieldValuesFromAddr(addr ssa.Value, field int) []ssa.Value {
	switch addr := addr.(type) {
	case *ssa.Alloc:
		if refs := addr.Referrers(); refs != nil {
			var out []ssa.Value
			for _, ref := range *refs {
				fieldAddr, ok := ref.(*ssa.FieldAddr)
				if !ok || fieldAddr.Field != field {
					continue
				}
				if fieldRefs := fieldAddr.Referrers(); fieldRefs != nil {
					for _, fieldRef := range *fieldRefs {
						switch fieldRef := fieldRef.(type) {
						case *ssa.Store:
							if fieldRef.Addr == fieldAddr {
								out = append(out, fieldRef.Val)
							}
						case *ssa.UnOp:
							if fieldRef.Op == token.MUL {
								out = append(out, fieldRef)
							}
						}
					}
				}
			}
			return out
		}
	case *ssa.FieldAddr:
		return extractStructFieldValuesFromAddr(addr.X, field)
	}
	return nil
}

func extractMapValues(value ssa.Value, seen map[ssa.Value]bool) []ssa.Value {
	if value == nil || seen[value] {
		return nil
	}
	seen[value] = true
	switch value := value.(type) {
	case *ssa.MakeMap:
		var out []ssa.Value
		if refs := value.Referrers(); refs != nil {
			for _, ref := range *refs {
				if update, ok := ref.(*ssa.MapUpdate); ok && update.Map == value {
					out = append(out, update.Value)
				}
			}
		}
		return out
	case *ssa.UnOp:
		if value.Op == token.MUL {
			return extractMapValuesFromAddr(value.X, seen)
		}
	case *ssa.Alloc:
		return extractMapValuesFromAddr(value, seen)
	case *ssa.ChangeType:
		return extractMapValues(value.X, seen)
	}
	return nil
}

func extractMapValuesFromAddr(addr ssa.Value, seen map[ssa.Value]bool) []ssa.Value {
	switch addr := addr.(type) {
	case *ssa.Alloc:
		if refs := addr.Referrers(); refs != nil {
			for _, ref := range *refs {
				if store, ok := ref.(*ssa.Store); ok && store.Addr == addr {
					return extractMapValues(store.Val, seen)
				}
			}
		}
	}
	return nil
}

func extractSliceValues(value ssa.Value, seen map[ssa.Value]bool) []ssa.Value {
	if value == nil || seen[value] {
		return nil
	}
	seen[value] = true
	switch value := value.(type) {
	case *ssa.Slice:
		return extractSliceValues(value.X, seen)
	case *ssa.Alloc:
		return extractSliceValuesFromAddr(value, seen)
	case *ssa.MakeSlice:
		return extractSliceValuesFromAddr(value, seen)
	case *ssa.UnOp:
		if value.Op == token.MUL {
			return extractSliceValuesFromAddr(value.X, seen)
		}
	case *ssa.ChangeType:
		return extractSliceValues(value.X, seen)
	}
	return nil
}

func extractSliceValuesFromAddr(addr ssa.Value, seen map[ssa.Value]bool) []ssa.Value {
	switch addr := addr.(type) {
	case *ssa.Alloc:
		if refs := addr.Referrers(); refs != nil {
			var out []ssa.Value
			for _, ref := range *refs {
				indexAddr, ok := ref.(*ssa.IndexAddr)
				if !ok || indexAddr.X != addr {
					continue
				}
				if indexRefs := indexAddr.Referrers(); indexRefs != nil {
					for _, indexRef := range *indexRefs {
						if store, ok := indexRef.(*ssa.Store); ok && store.Addr == indexAddr {
							out = append(out, store.Val)
						}
					}
				}
			}
			return out
		}
	case *ssa.MakeSlice:
		if refs := addr.Referrers(); refs != nil {
			var out []ssa.Value
			for _, ref := range *refs {
				indexAddr, ok := ref.(*ssa.IndexAddr)
				if !ok || indexAddr.X != addr {
					continue
				}
				if indexRefs := indexAddr.Referrers(); indexRefs != nil {
					for _, indexRef := range *indexRefs {
						if store, ok := indexRef.(*ssa.Store); ok && store.Addr == indexAddr {
							out = append(out, store.Val)
						}
					}
				}
			}
			return out
		}
	}
	return nil
}

// reflectTypeRef encodes a concrete type for the package cache. Package paths
// are kept separately from the declaration names because a type object only
// belongs to one package's type-check.
type reflectTypeRef struct {
	Kind string           `json:",omitempty"`
	Pkg  string           `json:",omitempty"`
	Name string           `json:",omitempty"`
	Elem *reflectTypeRef  `json:",omitempty"`
	Key  *reflectTypeRef  `json:",omitempty"`
	Args []reflectTypeRef `json:",omitempty"`
	Len  int64            `json:",omitempty"`
}

// typeRefOf encodes typ for cross-package func-parameter invocation facts.
// Unsupported shapes return the empty string so no false type is recorded.
func typeRefOf(typ types.Type) string {
	ref, ok := buildTypeRef(typ)
	if !ok {
		return ""
	}
	data, err := json.Marshal(ref)
	if err != nil {
		return ""
	}
	return string(data)
}

func buildTypeRef(typ types.Type) (reflectTypeRef, bool) {
	if typ == nil {
		return reflectTypeRef{}, false
	}
	typ = types.Unalias(typ)
	switch typ := typ.(type) {
	case *types.Named:
		if typ.Obj().Pkg() == nil {
			return reflectTypeRef{}, false
		}
		ref := reflectTypeRef{Kind: "named", Pkg: packagePlainPath(typ.Obj().Pkg().Path()), Name: typ.Obj().Name()}
		for i := range typ.TypeArgs().Len() {
			arg, ok := buildTypeRef(typ.TypeArgs().At(i))
			if !ok {
				return reflectTypeRef{}, false
			}
			ref.Args = append(ref.Args, arg)
		}
		return ref, true
	case *types.Pointer:
		elem, ok := buildTypeRef(typ.Elem())
		if !ok {
			return reflectTypeRef{}, false
		}
		return reflectTypeRef{Kind: "pointer", Elem: &elem}, true
	case *types.Slice:
		elem, ok := buildTypeRef(typ.Elem())
		if !ok {
			return reflectTypeRef{}, false
		}
		return reflectTypeRef{Kind: "slice", Elem: &elem}, true
	case *types.Array:
		elem, ok := buildTypeRef(typ.Elem())
		if !ok {
			return reflectTypeRef{}, false
		}
		return reflectTypeRef{Kind: "array", Elem: &elem, Len: typ.Len()}, true
	case *types.Map:
		key, ok := buildTypeRef(typ.Key())
		if !ok {
			return reflectTypeRef{}, false
		}
		elem, ok := buildTypeRef(typ.Elem())
		if !ok {
			return reflectTypeRef{}, false
		}
		return reflectTypeRef{Kind: "map", Key: &key, Elem: &elem}, true
	case *types.Chan:
		elem, ok := buildTypeRef(typ.Elem())
		if !ok {
			return reflectTypeRef{}, false
		}
		kind := "chan"
		switch typ.Dir() {
		case types.RecvOnly:
			kind = "recvchan"
		case types.SendOnly:
			kind = "sendchan"
		}
		return reflectTypeRef{Kind: kind, Elem: &elem}, true
	case *types.Basic:
		return reflectTypeRef{Kind: "basic", Name: typ.Name()}, true
	case *types.Interface:
		if typ.NumMethods() == 0 && typ.NumEmbeddeds() == 0 {
			return reflectTypeRef{Kind: "basic", Name: "any"}, true
		}
	}
	return reflectTypeRef{}, false
}

func resolveTypeRef(root *types.Package, ref reflectTypeRef) types.Type {
	switch ref.Kind {
	case "named":
		pkg := findPackageByPlainPath(root, ref.Pkg)
		if pkg == nil {
			return nil
		}
		obj, _ := pkg.Scope().Lookup(ref.Name).(*types.TypeName)
		if obj == nil {
			return nil
		}
		origin := obj.Type()
		if len(ref.Args) == 0 {
			return origin
		}
		targs := make([]types.Type, len(ref.Args))
		for i := range ref.Args {
			arg := resolveTypeRef(root, ref.Args[i])
			if arg == nil {
				return nil
			}
			targs[i] = arg
		}
		inst, err := types.Instantiate(nil, origin, targs, false)
		if err != nil {
			return nil
		}
		return inst
	case "pointer":
		if ref.Elem == nil {
			return nil
		}
		elem := resolveTypeRef(root, *ref.Elem)
		if elem == nil {
			return nil
		}
		return types.NewPointer(elem)
	case "slice":
		if ref.Elem == nil {
			return nil
		}
		elem := resolveTypeRef(root, *ref.Elem)
		if elem == nil {
			return nil
		}
		return types.NewSlice(elem)
	case "array":
		if ref.Elem == nil {
			return nil
		}
		elem := resolveTypeRef(root, *ref.Elem)
		if elem == nil {
			return nil
		}
		return types.NewArray(elem, ref.Len)
	case "map":
		if ref.Key == nil || ref.Elem == nil {
			return nil
		}
		key := resolveTypeRef(root, *ref.Key)
		elem := resolveTypeRef(root, *ref.Elem)
		if key == nil || elem == nil {
			return nil
		}
		return types.NewMap(key, elem)
	case "chan", "recvchan", "sendchan":
		if ref.Elem == nil {
			return nil
		}
		elem := resolveTypeRef(root, *ref.Elem)
		if elem == nil {
			return nil
		}
		dir := types.SendRecv
		if ref.Kind == "recvchan" {
			dir = types.RecvOnly
		} else if ref.Kind == "sendchan" {
			dir = types.SendOnly
		}
		return types.NewChan(dir, elem)
	case "basic":
		if obj := types.Universe.Lookup(ref.Name); obj != nil {
			return obj.Type()
		}
		if ref.Name == "any" {
			return types.NewInterfaceType(nil, nil)
		}
	}
	return nil
}

// recordTypeRef records a concrete type which another package constructed and
// passed to a reflecting callback, reconstructing it from the summary.
func (ri *reflectInspector) recordTypeRef(encoded string) {
	var ref reflectTypeRef
	if err := json.Unmarshal([]byte(encoded), &ref); err != nil {
		return
	}
	if typ := resolveTypeRef(ri.pkg, ref); typ != nil {
		ri.recursivelyRecordUsedForReflect(typ)
	}
}

func findPackageByPlainPath(root *types.Package, path string) *types.Package {
	seen := make(map[*types.Package]bool)
	var visit func(*types.Package) *types.Package
	visit = func(pkg *types.Package) *types.Package {
		if pkg == nil || seen[pkg] {
			return nil
		}
		seen[pkg] = true
		if packagePlainPath(pkg.Path()) == path {
			return pkg
		}
		for _, imp := range pkg.Imports() {
			if found := visit(imp); found != nil {
				return found
			}
		}
		return nil
	}
	return visit(root)
}

// declaredFuncName returns the name the reflection records key a function by, or
// the empty string for a function literal, which no caller can name.
func declaredFuncName(fun *ssa.Function) string {
	obj, _ := ssaFuncOrigin(fun).Object().(*types.Func)
	if obj == nil {
		return ""
	}
	name, _ := stripTypeArgs(reflectFuncName(obj))
	return name
}

// paramSources returns the declared parameter positions of fun whose argument
// the value derives from, without recording anything. Only value flow the
// recorder itself follows is considered: a call other than the append builtin
// contributes nothing, so an unknown function never turns into a parameter.
func (ri *reflectInspector) paramSources(fun *ssa.Function, value ssa.Value) []int {
	found := make(map[int]bool)
	seen := make(map[ssa.Value]bool)
	var walk func(ssa.Value)
	walk = func(value ssa.Value) {
		if value == nil || seen[value] {
			return
		}
		seen[value] = true
		switch value := value.(type) {
		case *ssa.Parameter:
			if value.Parent() != fun {
				return
			}
			pos := slices.Index(fun.Params, value)
			// SSA methods carry the receiver and generic functions may carry
			// synthetic parameters; the summaries use declared positions.
			pos -= len(fun.Params) - fun.Signature.Params().Len()
			if pos >= 0 {
				found[pos] = true
			}
		case *ssa.MakeInterface:
			walk(value.X)
		case *ssa.ChangeInterface:
			walk(value.X)
		case *ssa.ChangeType:
			walk(value.X)
		case *ssa.Slice:
			walk(value.X)
		case *ssa.UnOp:
			walk(value.X)
		case *ssa.Phi:
			for _, edge := range value.Edges {
				walk(edge)
			}
		case *ssa.Call:
			// append copies both the slice's elements and the new ones.
			if builtin, ok := value.Call.Value.(*ssa.Builtin); ok && builtin.Name() == "append" {
				for _, arg := range value.Call.Args {
					walk(arg)
				}
			}
		case *ssa.IndexAddr:
			// A store through the address writes into the container the
			// address was derived from, as for a slice parameter.
			if refs := value.Referrers(); refs != nil {
				for _, ref := range *refs {
					if store, ok := ref.(*ssa.Store); ok {
						walk(store.Val)
					}
				}
			}
		case *ssa.Alloc:
			if refs := value.Referrers(); refs != nil {
				for _, ref := range *refs {
					switch ref := ref.(type) {
					case *ssa.Store:
						if ref.Addr == value {
							walk(ref.Val)
						}
					case *ssa.IndexAddr:
						// An array the value allocates keeps its elements, as
						// the backing array of a variadic argument does.
						walk(ref)
					}
				}
			}
		case *ssa.FreeVar:
			// A closure reads a captured value through a FreeVar, so the
			// value the enclosing function bound is the real source.
			for i, freeVar := range value.Parent().FreeVars {
				if freeVar != value {
					continue
				}
				for _, bindings := range ri.closureBindings[value.Parent()] {
					if i < len(bindings) {
						walk(bindings[i])
					}
				}
				break
			}
		}
	}
	walk(value)
	return slices.Sorted(maps.Keys(found))
}

// markCallArgument marks the argument a call passes to one declared parameter
// of its callee as reflected.
func (ri *reflectInspector) markCallArgument(fun *ssa.Function, call *ssa.CallCommon, param int, visited map[ssa.Value]bool) {
	sig := call.Signature()
	if sig == nil || param < 0 || param >= sig.Params().Len() {
		return
	}
	argPos := len(call.Args) - sig.Params().Len() + param
	if argPos < 0 || argPos >= len(call.Args) {
		return
	}
	if reflected := ri.recordArgReflected(fun, call.Args[argPos], visited); reflected != nil {
		ri.markReflectedParam(reflected.Parent(), reflected)
	}
}

// markStoredArgument marks the arguments this package's call sites pass to a
// parameter which the callee stores into the container position reflection has
// just reached.
func (ri *reflectInspector) markStoredArgument(fun *ssa.Function, store reflectParamStore, visited map[ssa.Value]bool) {
	for _, call := range ri.calleeCallSites[store.Func] {
		ri.markCallArgument(fun, call, store.Param, visited)
	}
}

// recordReturnedParam marks the argument a call passes to a parameter which the
// callee returns unchanged, so reflection on that result reaches the caller's
// value.
func (ri *reflectInspector) recordReturnedParam(fun *ssa.Function, call *ssa.CallCommon, result int, visited map[ssa.Value]bool) {
	name := staticCallName(call)
	if name == "" {
		return
	}
	for _, returned := range ri.resultParams[name] {
		if returned.Result != result {
			continue
		}
		ri.markCallArgument(fun, call, returned.Param, visited)
	}
}

// receiverPath names the storage a call receives: a root value and the field
// and element selections which address it. Every call builds its own FieldAddr
// for the same field of the same variable, so only the path finds the other
// calls on that storage.
type receiverPath struct {
	root ssa.Value
	path string
}

func receiverPathOf(value ssa.Value) receiverPath {
	var steps []string
	for {
		switch x := value.(type) {
		case *ssa.FieldAddr:
			steps = append(steps, strconv.Itoa(x.Field))
			value = x.X
			continue
		case *ssa.IndexAddr:
			// Every element of a slice or array is the same storage.
			steps = append(steps, "*")
			value = x.X
			continue
		case *ssa.UnOp:
			if x.Op == token.MUL {
				steps = append(steps, "^")
				value = x.X
				continue
			}
		}
		break
	}
	slices.Reverse(steps)
	return receiverPath{root: value, path: strings.Join(steps, ".")}
}

// fieldStoreKeyOf returns the field a struct field address names. A field of
// an unnamed struct has no type object to key on, so it is not indexed.
func fieldStoreKeyOf(field *ssa.FieldAddr) (fieldStoreKey, bool) {
	typ := types.Unalias(field.X.Type())
	if pointer, ok := typ.Underlying().(*types.Pointer); ok {
		typ = pointer.Elem()
	}
	named, ok := types.Unalias(typ).(*types.Named)
	if !ok {
		return fieldStoreKey{}, false
	}
	return fieldStoreKey{typ: named.Obj(), field: field.Field}, true
}

// globalOfAddr returns the package-level variable an address belongs to,
// looking through the field and element selections which address its content.
func globalOfAddr(addr ssa.Value) *ssa.Global {
	switch addr := addr.(type) {
	case *ssa.Global:
		return addr
	case *ssa.FieldAddr:
		return globalOfAddr(addr.X)
	case *ssa.IndexAddr:
		return globalOfAddr(addr.X)
	case *ssa.ChangeType:
		return globalOfAddr(addr.X)
	case *ssa.UnOp:
		// A map or a channel is reached through a load of the variable which
		// holds it, so the writes into it name the load rather than the global.
		return globalOfAddr(addr.X)
	}
	return nil
}

// indexClosureBindings records which values each MakeClosure instruction binds
// to the free variables of the anonymous function it builds. A *ssa.FreeVar
// has no operand, so without this index a value read from a captured variable
// cannot be traced back to the value the enclosing function produced.
func (ri *reflectInspector) indexClosureBindings(ssaPkg *ssa.Package) {
	if ri.closureBindings != nil {
		return
	}
	ri.closureBindings = make(map[*ssa.Function][][]ssa.Value)
	scanPackageInstrs(ssaPkg, func(_ *ssa.Function, inst ssa.Instruction) {
		mc, ok := inst.(*ssa.MakeClosure)
		if !ok {
			return
		}
		closure, ok := mc.Fn.(*ssa.Function)
		if !ok {
			return
		}
		ri.closureBindings[closure] = append(ri.closureBindings[closure], mc.Bindings)
	})
}

// indexChannelPositions records the channel values this package stores into and
// loads from a container position. A send reads the channel out of the
// position, so the value it sends is reachable from the reflected receive only
// if the send's own load of that position is part of the walk; the store and
// the loads are separate SSA values, often in separate functions.
func (ri *reflectInspector) indexChannelPositions(ssaPkg *ssa.Package) {
	if ri.channelPositions != nil {
		return
	}
	ri.channelPositions = make(map[channelPosition][]ssa.Value)
	add := func(key channelPosition, value ssa.Value) {
		if _, ok := value.Type().Underlying().(*types.Chan); !ok {
			return
		}
		ri.channelPositions[key] = append(ri.channelPositions[key], value)
	}
	scanPackageInstrs(ssaPkg, func(_ *ssa.Function, inst ssa.Instruction) {
		switch inst := inst.(type) {
		case *ssa.Store:
			// The address names the position, whether the channel is
			// written into a field, an element or a package variable.
			if key, ok := channelPositionOfAddr(inst.Addr); ok {
				add(key, inst.Val)
			}
		case *ssa.MapUpdate:
			// Every entry of one map type is the same position, and a
			// global map has no referrers of its own to follow.
			add(channelPositionOfMap(inst.Map), inst.Value)
		case *ssa.UnOp:
			// A load hands the stored channel to the send that reads
			// it, and its own address is the position again.
			if key, ok := channelPositionOfLoad(inst); ok {
				add(key, inst)
			}
		case *ssa.Lookup:
			add(channelPositionOfMap(inst.X), inst)
		}
	})
}

// markReflectedParam records that the argument a caller passes at this
// parameter position reaches reflection, either sent into a channel or stored
// into an interface-carrying field. The position is declared, so the receiver
// and the synthetic leading parameters of a generic function are left out,
// exactly as for a reflected call argument.
func (ri *reflectInspector) markReflectedParam(fun *ssa.Function, param *ssa.Parameter) {
	pos := slices.Index(fun.Params, param)
	pos -= len(fun.Params) - fun.Signature.Params().Len()
	if pos < 0 {
		return
	}
	if ri.reflectedParams == nil {
		ri.reflectedParams = make(map[*ssa.Function]map[int]bool)
	}
	if ri.reflectedParams[fun] == nil {
		ri.reflectedParams[fun] = make(map[int]bool)
	}
	ri.reflectedParams[fun][pos] = true
}

// applyReflectedParams records the positions collected by
// [reflectInspector.markReflectedParam] as reflected parameters of their
// function. A named function's position goes into the package cache, so callers
// in other packages see it; a function literal has no name to store it under
// and stays local.
func (ri *reflectInspector) applyReflectedParams() {
	for fun, positions := range ri.reflectedParams {
		name := ""
		if obj, ok := ssaFuncOrigin(fun).Object().(*types.Func); ok && obj != nil {
			name, _ = stripTypeArgs(reflectFuncName(obj))
		}
		if name == "" {
			if ri.localReflectAPIs == nil {
				ri.localReflectAPIs = make(map[*ssa.Function]map[int]bool)
			}
			if ri.localReflectAPIs[fun] == nil {
				ri.localReflectAPIs[fun] = make(map[int]bool)
			}
		}
		for pos := range positions {
			if name == "" {
				ri.localReflectAPIs[fun][pos] = true
				continue
			}
			if ri.result.ReflectAPIs == nil {
				ri.result.ReflectAPIs = make(map[string]map[int]bool)
			}
			if ri.result.ReflectAPIs[name] == nil {
				ri.result.ReflectAPIs[name] = make(map[int]bool)
			}
			ri.result.ReflectAPIs[name][pos] = true
		}
		if name == "" {
			mergeReflectParams(ri.result.ReflectAPIs, reflectSignatureKey(fun.Signature), positions)
		}
	}
}

// channelPositionOfAddr names the position an address refers to, or reports
// false for an address which is a cell of its own rather than a container.
func channelPositionOfAddr(addr ssa.Value) (channelPosition, bool) {
	switch addr := addr.(type) {
	case *ssa.FieldAddr:
		typ := types.Unalias(addr.X.Type())
		if pointer, ok := typ.Underlying().(*types.Pointer); ok {
			typ = types.Unalias(pointer.Elem())
		}
		return channelPosition{container: channelContainerName(typ), field: addr.Field}, true
	case *ssa.IndexAddr:
		return channelPosition{container: channelContainerName(addr.X.Type()), field: -1}, true
	case *ssa.Global:
		return channelPosition{container: channelContainerName(addr.Type()), field: -1}, true
	}
	return channelPosition{}, false
}

// channelPositionOfMap names the entries of one map type, which the lookup
// reading a channel and the update storing one name through different values.
func channelPositionOfMap(m ssa.Value) channelPosition {
	return channelPosition{container: channelContainerName(m.Type()), field: -1}
}

// channelPositionOfLoad names the position a channel value was read from: a
// load of a field or element address, a lookup in a map, or a package-level
// variable of channel type.
func channelPositionOfLoad(ch ssa.Value) (channelPosition, bool) {
	switch ch := ch.(type) {
	case *ssa.UnOp:
		if ch.Op != token.MUL {
			return channelPosition{}, false
		}
		return channelPositionOfAddr(ch.X)
	case *ssa.Lookup:
		return channelPosition{container: channelContainerName(ch.X.Type()), field: -1}, true
	}
	return channelPosition{}, false
}

// channelContainerName prints a container type for the index. Package paths
// rather than package names keep two packages' same-named types apart.
func channelContainerName(typ types.Type) string {
	return types.TypeString(types.Unalias(typ), func(pkg *types.Package) string {
		return pkg.Path()
	})
}

// find all functions, methods and interface declarations of a package and record their
// reflection use
func (ri *reflectInspector) ignoreReflectedTypes(ssaPkg *ssa.Package) {
	// Some packages reach into reflect internals, like go-spew.
	// It's not particularly right of them to do that,
	// and it's entirely unsupported, but try to accomodate for now.
	// At least it's enough to leave the rtype and Value types intact.
	if ri.pkg.Path() == "reflect" {
		scope := ri.pkg.Scope()
		ri.recursivelyRecordUsedForReflect(scope.Lookup("rtype").Type())
		ri.recursivelyRecordUsedForReflect(scope.Lookup("Value").Type())
	}

	// Iterate in a stable order; ssa.Package.Members is a map, and the order
	// functions are analyzed in decides how many passes a chain of
	// reflect-tainted calls needs to settle.
	for _, membName := range slices.Sorted(maps.Keys(ssaPkg.Members)) {
		memb := ssaPkg.Members[membName]
		switch x := memb.(type) {
		case *ssa.Type:
			// Methods are not package members. Check both value and pointer
			// method sets to include all methods of this type.
			for _, typ := range []types.Type{x.Type(), types.NewPointer(x.Type())} {
				for method := range ssaPkg.Prog.MethodSets.MethodSet(typ).Methods() {
					obj := method.Obj().(*types.Func)
					// MethodValue returns nil for a method of a generic type,
					// even though its body was built with the receiver's type
					// parameters as the method's own. Such a method is not a
					// member, but FuncValue still finds it, and analyzing it is
					// the only way to learn what it reflects on.
					m := ssaPkg.Prog.MethodValue(method)
					if m == nil {
						m = ssaPkg.Prog.FuncValue(obj)
					}
					if m != nil {
						ri.checkFunction(m)
					} else {
						// Handle interface declarations.
						ri.checkInterfaceMethod(obj)
					}
				}
			}

		case *ssa.Function:
			// these not only include top level functions, but also synthetic
			// functions like the initialization of global variables

			ri.checkFunction(x)
		}
	}
}

// Exported methods with unnamed structs as parameters may be "used" in interface declarations
// elsewhere, these interfaces will break if any method uses reflection on the same parameter.
//
// Therefore never obfuscate unnamed structs which are used as a method parameter
// and treat them like a parameter which is actually used in reflection.
//
// See "UnnamedStructMethod" in the reflect.txtar test for an example.
func (ri *reflectInspector) checkMethodSignature(reflectParams map[int]bool, sig *types.Signature) {
	if sig.Recv() == nil {
		return
	}

	for i := range sig.Params().Len() {
		if reflectParams[i] {
			continue
		}

		param := sig.Params().At(i)
		typ := param.Type()
		switch t := typ.(type) {
		case *types.Array:
			typ = t.Elem()
		case *types.Slice:
			typ = t.Elem()
		}
		if _, ok := typ.(*types.Struct); ok {
			reflectParams[i] = true
			ri.recursivelyRecordUsedForReflect(param.Type())
		}
	}
}

// Checks the signature of an interface method for potential reflection use.
func (ri *reflectInspector) checkInterfaceMethod(m *types.Func) {
	reflectParams := make(map[int]bool)
	methodName, _ := stripTypeArgs(reflectFuncName(m))

	maps.Copy(reflectParams, ri.result.ReflectAPIs[methodName])

	sig := m.Signature()
	if m.Exported() {
		ri.checkMethodSignature(reflectParams, sig)
	}

	if len(reflectParams) > 0 {
		ri.result.ReflectAPIs[methodName] = reflectParams

		/* fmt.Printf("curPkgCache.ReflectAPIs: %v\n", curPkgCache.ReflectAPIs) */
	}
}

// Checks all callsites in a function declaration for use of reflection.
func (ri *reflectInspector) checkFunction(fun *ssa.Function) {
	for _, anon := range fun.AnonFuncs {
		ri.checkFunction(anon)
	}
	// if fun != nil && fun.Synthetic != "loaded from gc object file" {
	// 	// fun.WriteTo crashes otherwise
	// 	fun.WriteTo(os.Stdout)
	// }

	f, _ := ssaFuncOrigin(fun).Object().(*types.Func)
	var funcName string
	genericFunc := false
	if f != nil {
		funcName, genericFunc = stripTypeArgs(reflectFuncName(f))
	}

	reflectParams := make(map[int]bool)
	if funcName != "" {
		maps.Copy(reflectParams, ri.result.ReflectAPIs[funcName])

		if f.Exported() {
			ri.checkMethodSignature(reflectParams, fun.Signature)
		}
	} else {
		maps.Copy(reflectParams, ri.localReflectAPIs[fun])
	}

	// fmt.Printf("f: %v\n", f)
	// fmt.Printf("fun: %v\n", fun)

	for _, block := range fun.Blocks {
		for _, inst := range block.Instrs {
			if ri.propagatedInstr[inst] {
				// Already propagated in an earlier pass; the rest of the block
				// may still hold calls to APIs discovered since then.
				continue
			}

			// fmt.Printf("inst: %v, t: %T\n", inst, inst)
			switch inst := inst.(type) {
			case *ssa.Return:
				// An interface result hides the concrete value behind it, and
				// the caller that reflects on the result need not be in this
				// package: a function returning []any or any other interface
				// container hands its boxed types to whoever reflects on them.
				// The boxed types only exist here, so record them here.
				for _, result := range inst.Results {
					if !hasInterfaceData(result.Type()) {
						continue
					}
					ri.recordArgReflected(fun, result, make(map[ssa.Value]bool))
				}
			case *ssa.Panic:
				// A panic value is the other way an interface-typed value
				// crosses a function boundary: recover() hands it to a caller
				// which need not be in this package, and the boxed type only
				// exists in the panicking package. When the value is only a
				// parameter here, the concrete type is boxed at the call
				// sites, so mark the parameter for them to record.
				//
				// A zero *ssa.Panic carries no operand: ssa2ast.MarkerInstr
				// uses one as a trash-block marker, and this analysis runs on
				// the control-flow pass's SSA too.
				if inst.X != nil && hasInterfaceData(inst.X.Type()) {
					param := ri.recordArgReflected(fun, inst.X, make(map[ssa.Value]bool))
					if param != nil {
						ri.markReflectedParam(param.Parent(), param)
					}
				}
			case *ssa.Store:
				obj := typeToObj(inst.Addr.Type())
				if obj != nil && ri.usedForReflect(obj) {
					ri.recordArgReflected(fun, inst.Val, make(map[ssa.Value]bool))
					ri.propagatedInstr[inst] = true
				}
			case *ssa.ChangeType:
				obj := typeToObj(inst.X.Type())
				if obj != nil && ri.usedForReflect(obj) {
					ri.recursivelyRecordUsedForReflect(inst.Type())
					ri.propagatedInstr[inst] = true
				}
			case ssa.CallInstruction:
				// A direct call, a deferred call and a goroutine call all
				// evaluate their arguments here, at the declared parameter
				// positions of the callee.
				call := inst.Common()
				callName := ""
				if callee := call.StaticCallee(); callee != nil {
					if obj, ok := ssaFuncOrigin(callee).Object().(*types.Func); ok && obj != nil {
						callName = reflectFuncName(obj)
					}
				}
				if callName == "" && call.Method != nil {
					callName = reflectFuncName(call.Method)
				}
				if callName == "" {
					callName = call.Value.String()
				}
				rawCallName := callName
				callName, genericCall := stripTypeArgs(callName)
				if flagDebug && genericCall {
					log.Printf("reflect: normalized call %q to %q", rawCallName, callName)
				}
				if callName == reflectTypeForFunc {
					ri.recordTypeForArgs(fun, call)
				}
				ri.recordInstantiatedTypeParams(fun, call, callName)

				/* fmt.Printf("callName: %v\n", callName) */

				if funcName != "" && ((call.StaticCallee() != nil && call.StaticCallee().Object() != nil) || call.Method != nil) {
					ri.recordForwardedCall(fun, funcName, callName, call.Args, call.Signature())
				}
				// record each call argument passed to a function parameter which is used in reflection
				knownParams := ri.result.ReflectAPIs[callName]
				if len(knownParams) == 0 && call.StaticCallee() == nil {
					// The callee is only known dynamically, such as a function
					// value or an interface method selection, so its name above
					// is not the one recorded for the implementation. Go
					// requires the signature to match, so fall back to the
					// reflected parameters recorded for this signature.
					sigKey := reflectSignatureKey(call.Signature())
					knownParams = ri.result.ReflectAPIs[sigKey]
					if flagDebug && len(knownParams) > 0 {
						log.Printf("reflect: dynamic call %q matches signature %q", rawCallName, sigKey)
					}
				}
				for _, callee := range localCallees(call.Value) {
					if params := ri.localReflectAPIs[callee]; len(params) > 0 {
						knownParams = maps.Clone(knownParams)
						if knownParams == nil {
							knownParams = make(map[int]bool)
						}
						maps.Copy(knownParams, params)
					}
				}
				// Iterate in a stable order too, like the member loop above.
				for _, knownParam := range slices.Sorted(maps.Keys(knownParams)) {
					sig := call.Signature()
					if sig == nil {
						continue
					}
					// SSA call arguments can include synthetic leading values
					// before the declared parameters. Use the signature to find
					// where the real parameters start.
					//
					// Example for method M(x):
					//   - direct call `t.M(x)` often has Call.Args = [t, x]
					//   - bound call  `f := t.M; f(x)` has Call.Args = [x]
					// In both cases Params().Len() == 1, so firstParamArg is
					// len(Args)-1, and parameter x resolves correctly.
					firstParamArg := len(call.Args) - sig.Params().Len()
					argPos := firstParamArg + knownParam
					if argPos < 0 || argPos >= len(call.Args) {
						continue
					}

					arg := call.Args[argPos]
					/* fmt.Printf("flagging arg: %v\n", arg) */

					reflectedParam := ri.recordArgReflected(fun, arg, make(map[ssa.Value]bool))
					if reflectedParam == nil {
						continue
					}

					pos := slices.Index(fun.Params, reflectedParam)
					// SSA methods include the receiver and generic functions may
					// include synthetic leading parameters. Both ReflectAPIs and
					// saved edges use declared, receiver-excluded parameter indexes.
					pos -= len(fun.Params) - fun.Signature.Params().Len()
					if pos < 0 {
						continue
					}

					reflectParams[pos] = true
					if flagDebug {
						log.Printf("reflect: %s marks param %d reflected via %s argument %T", fun, pos, callName, arg)
					}
				}
				ri.applyFuncParamCalls(fun, call, callName, reflectParams)
			}
		}
	}

	if len(reflectParams) > 0 {
		if funcName == "" {
			if ri.localReflectAPIs == nil {
				ri.localReflectAPIs = make(map[*ssa.Function]map[int]bool)
			}
			ri.localReflectAPIs[fun] = reflectParams
			// Function literals have no name to store their reflected
			// parameters under, so record them by signature as well; a
			// dynamically called function value with that signature can then
			// reach the positions, just like a named function's entry.
			mergeReflectParams(ri.result.ReflectAPIs, reflectSignatureKey(fun.Signature), reflectParams)
			return
		}
		ri.result.ReflectAPIs[funcName] = reflectParams
		// Also key the parameters by signature, so that calls which can only
		// be resolved dynamically, such as a function value or an interface
		// method selection, still protect the argument types. Generic
		// signatures keep their type parameters and so only match call sites
		// with the same type arguments. Several functions can share a
		// signature while reflecting on different parameters, so union them.
		if !genericFunc {
			mergeReflectParams(ri.result.ReflectAPIs, reflectSignatureKey(fun.Signature), reflectParams)
		}
		if f != nil && fun.Signature.Recv() != nil {
			ri.recordImplementedInterfaceMethods(f, reflectParams)
		}
		if flagDebug {
			log.Printf("reflect: function %s has reflected params %v", funcName, reflectParams)
		}

		/* fmt.Printf("curPkgCache.ReflectAPIs: %v\n", curPkgCache.ReflectAPIs) */
	}
}

func mergeReflectParams(apis map[string]map[int]bool, name string, params map[int]bool) {
	if apis[name] == nil {
		apis[name] = make(map[int]bool)
	}
	maps.Copy(apis[name], params)
}

func packageTypes(pkg *types.Package) iter.Seq[types.Type] {
	return func(yield func(types.Type) bool) {
		for _, name := range pkg.Scope().Names() {
			if obj, ok := pkg.Scope().Lookup(name).(*types.TypeName); ok && !yield(obj.Type()) {
				return
			}
		}
	}
}

func interfaceMethods(pkg *types.Package) iter.Seq2[*types.Interface, *types.Func] {
	return func(yield func(*types.Interface, *types.Func) bool) {
		for typ := range packageTypes(pkg) {
			if iface, ok := typ.Underlying().(*types.Interface); ok {
				for method := range iface.Methods() {
					if !yield(iface, method) {
						return
					}
				}
			}
		}
	}
}

// Imported interfaces can dispatch to a reflective method in this package.
func (ri *reflectInspector) recordImplementedInterfaceMethods(method *types.Func, params map[int]bool) {
	for _, pkg := range append([]*types.Package{ri.pkg}, ri.pkg.Imports()...) {
		for iface, im := range interfaceMethods(pkg) {
			if im.Name() == method.Name() && types.Implements(method.Signature().Recv().Type(), iface) {
				mergeReflectParams(ri.result.ReflectAPIs, reflectFuncName(im), params)
			}
		}
	}
}

// A concrete type need not import the interface it implements; only the final
// build sees both packages and can match their merged reflection summaries.
func matchReflectedInterfaceMethods(pkg *types.Package, result *pkgCache) {
	targets := make(map[string]bool)
	for _, edge := range result.ReflectCallEdges {
		targets[edge.Callee] = true
	}
	if len(targets) == 0 {
		return
	}
	var packages []*types.Package
	seen := make(map[*types.Package]bool)
	var visit func(*types.Package)
	visit = func(p *types.Package) {
		if seen[p] {
			return
		}
		seen[p] = true
		packages = append(packages, p)
		for _, imp := range p.Imports() {
			visit(imp)
		}
	}
	visit(pkg)

	type interfaceMethod struct {
		iface  *types.Interface
		method *types.Func
	}
	interfaces := make(map[string][]interfaceMethod)
	for _, p := range packages {
		for iface, method := range interfaceMethods(p) {
			if targets[reflectFuncName(method)] {
				interfaces[method.Name()] = append(interfaces[method.Name()], interfaceMethod{iface, method})
			}
		}
	}
	if len(interfaces) == 0 {
		return
	}
	for _, p := range packages {
		for typ := range packageTypes(p) {
			if _, ok := typ.Underlying().(*types.Interface); ok {
				continue
			}
			receiver := types.NewPointer(typ)
			for selection := range types.NewMethodSet(receiver).Methods() {
				method := selection.Obj().(*types.Func)
				params := result.ReflectAPIs[reflectFuncName(method)]
				if len(params) == 0 {
					continue
				}
				for _, target := range interfaces[method.Name()] {
					if types.Implements(receiver, target.iface) {
						mergeReflectParams(result.ReflectAPIs, reflectFuncName(target.method), params)
					}
				}
			}
		}
	}
}

// localCallees resolves direct closures and closures assigned to a local
// function variable. A recursive closure must be stored in an allocation so
// it can refer to itself; StaticCallee does not resolve calls through that
// variable. Collect every possible assignment conservatively.
func localCallees(value ssa.Value) []*ssa.Function {
	seen := make(map[ssa.Value]bool)
	functions := make(map[*ssa.Function]bool)
	var visit func(ssa.Value)
	visit = func(v ssa.Value) {
		if v == nil || seen[v] {
			return
		}
		seen[v] = true
		switch v := v.(type) {
		case *ssa.Function:
			functions[v] = true
		case *ssa.MakeClosure:
			visit(v.Fn)
		case *ssa.UnOp:
			visit(v.X)
		case *ssa.Alloc:
			if refs := v.Referrers(); refs != nil {
				for _, ref := range *refs {
					if store, ok := ref.(*ssa.Store); ok && store.Addr == v {
						visit(store.Val)
					}
				}
			}
		case *ssa.Phi:
			for _, edge := range v.Edges {
				visit(edge)
			}
		case *ssa.ChangeType:
			visit(v.X)
		}
	}
	visit(value)
	result := slices.Collect(maps.Keys(functions))
	slices.SortFunc(result, func(a, b *ssa.Function) int { return strings.Compare(a.String(), b.String()) })
	return result
}

// forwardedParameter follows simple SSA wrappers without marking any type as
// reflected. This preserves forwarding through packages whose callees only
// become known to use reflection later in the build.
func forwardedParameter(v ssa.Value) *ssa.Parameter {
	switch v := v.(type) {
	case *ssa.Parameter:
		return v
	case *ssa.Slice:
		return forwardedParameter(v.X)
	case *ssa.MakeInterface:
		return forwardedParameter(v.X)
	case *ssa.ChangeType:
		return forwardedParameter(v.X)
	case *ssa.ChangeInterface:
		return forwardedParameter(v.X)
	case *ssa.UnOp:
		return forwardedParameter(v.X)
	}
	return nil
}

func (ri *reflectInspector) recordForwardedCall(fun *ssa.Function, caller, callee string, args []ssa.Value, sig *types.Signature) {
	if sig == nil || len(args) < sig.Params().Len() {
		return
	}
	first := len(args) - sig.Params().Len()
	for i := range sig.Params().Len() {
		param := forwardedParameter(args[first+i])
		if param == nil {
			continue
		}
		pos := slices.Index(fun.Params, param)
		// Methods have a receiver in SSA; generic functions may also have
		// synthetic leading parameters. Edges use declared parameter indexes.
		pos -= len(fun.Params) - fun.Signature.Params().Len()
		if pos < 0 {
			continue
		}
		edge := reflectCallEdge{Caller: caller, CallerParam: pos, Callee: callee, CalleeParam: i}
		if ri.seenEdges == nil {
			ri.seenEdges = make(map[reflectCallEdge]bool)
			for _, existing := range ri.result.ReflectCallEdges {
				ri.seenEdges[existing] = true
			}
		}
		if !ri.seenEdges[edge] {
			ri.seenEdges[edge] = true
			ri.result.ReflectCallEdges = append(ri.result.ReflectCallEdges, edge)
		}
	}
}

// reflectTypeForFunc is the standard library function whose result exposes the
// reflection information of its type argument. Unlike reflect.TypeOf it has no
// value whose static type could be recorded instead.
const reflectTypeForFunc = "reflect.TypeFor"

// recordTypeForArgs records the types a reflect.TypeFor call exposes to
// reflection. The argument is either concrete, in which case everything it
// reaches is recorded now, or it mentions type parameters of the calling
// function, in which case only that function's call sites can resolve them.
func (ri *reflectInspector) recordTypeForArgs(fun *ssa.Function, call *ssa.CallCommon) {
	for _, targ := range typeForTypeArgs(call) {
		ri.recordReflectType(fun, targ)
	}
}

// typeForTypeArgs returns the type arguments a call passes to
// reflect.TypeFor, or nil when the call is not to that function. The call can
// be direct or through a function value, which has no static callee.
func typeForTypeArgs(call *ssa.CallCommon) []types.Type {
	matches := func(fn *ssa.Function) bool {
		obj, _ := fn.Object().(*types.Func)
		return obj != nil && obj.FullName() == reflectTypeForFunc
	}
	if callee := call.StaticCallee(); callee != nil && matches(callee) {
		return callee.TypeArgs()
	}
	if fn, ok := call.Value.(*ssa.Function); ok && matches(fn) {
		return fn.TypeArgs()
	}
	return nil
}

// recordReflectType records a type which reflection exposes from a call in fun,
// such as the type argument of reflect.TypeFor.
//
// A type which only exists as a type parameter cannot be recorded: nothing in
// the declaring package knows what instantiates it. Record the positions of the
// parameters it mentions for the callers to complete, and record the named
// types it spells out, which an instantiation keeps.
func (ri *reflectInspector) recordReflectType(fun *ssa.Function, typ types.Type) {
	ri.recursivelyRecordUsedForReflect(typ)
	for name, positions := range typeParamUses(fun, typ) {
		if ri.result.ReflectTypeParams == nil {
			ri.result.ReflectTypeParams = make(map[string]map[int]bool)
		}
		mergeReflectParams(ri.result.ReflectTypeParams, name, positions)
		if flagDebug {
			log.Printf("reflect: %s reflects type parameters of %s: %v", fun, name, positions)
		}
	}
}

// recordInstantiatedTypeParams completes the reflection of a generic function
// at one of its call sites: the callee reflects instantiations of the recorded
// type parameters, so the types this call substitutes are reflected too.
func (ri *reflectInspector) recordInstantiatedTypeParams(fun *ssa.Function, call *ssa.CallCommon, callName string) {
	positions := ri.result.ReflectTypeParams[callName]
	if len(positions) == 0 {
		return
	}
	callee := call.StaticCallee()
	if callee == nil {
		// The implementation is only known dynamically, so this call site
		// cannot tell which types it instantiates.
		return
	}
	targs := callee.TypeArgs()
	if len(targs) == 0 {
		return
	}
	// A method instantiation carries its receiver's type arguments, which are
	// neither declared by the method nor indexed like the positions recorded
	// above, so only a function's own type parameters can be resolved here.
	if origin := ssaFuncOrigin(callee); origin.TypeParams() == nil || origin.TypeParams().Len() != len(targs) {
		return
	}
	for _, pos := range slices.Sorted(maps.Keys(positions)) {
		if pos < 0 || pos >= len(targs) {
			continue
		}
		ri.recordReflectType(fun, targs[pos])
	}
}

// typeParamUses returns, per generic function in fun's enclosing chain, the
// positions of its type parameters which typ mentions. Call sites are keyed by
// the named function that declares them, so a closure reports its enclosing
// function's parameters.
func typeParamUses(fun *ssa.Function, typ types.Type) map[string]map[int]bool {
	uses := make(map[string]map[int]bool)
	seen := make(map[types.Type]bool)
	var walk func(types.Type)
	walk = func(t types.Type) {
		if t == nil || seen[t] {
			return
		}
		seen[t] = true

		switch t := t.(type) {
		case *types.TypeParam:
			name, pos, ok := declaringGenericFunction(fun, t)
			if !ok {
				return
			}
			if uses[name] == nil {
				uses[name] = make(map[int]bool)
			}
			uses[name][pos] = true

		case *types.Alias:
			walk(t.Rhs())

		case *types.Named:
			// The origin's members are recorded by the caller; only the type
			// arguments it substitutes can still mention a type parameter.
			if targs := t.TypeArgs(); targs != nil {
				for i := range targs.Len() {
					walk(targs.At(i))
				}
			}

		case *types.Map:
			walk(t.Key())
			walk(t.Elem())

		case *types.Signature:
			for _, tuple := range [...]*types.Tuple{t.Params(), t.Results()} {
				for i := range tuple.Len() {
					walk(tuple.At(i).Type())
				}
			}

		case *types.Struct:
			for i := range t.NumFields() {
				walk(t.Field(i).Type())
			}

		case *types.Interface:
			for i := range t.NumEmbeddeds() {
				walk(t.EmbeddedType(i))
			}

		case interface{ Elem() types.Type }:
			walk(t.Elem())
		}
	}
	walk(typ)
	return uses
}

// declaringGenericFunction finds the named function which declares tp among the
// type parameters of fun or one of its enclosing functions.
func declaringGenericFunction(fun *ssa.Function, tp *types.TypeParam) (string, int, bool) {
	for fn := fun; fn != nil; fn = fn.Parent() {
		origin := ssaFuncOrigin(fn)
		tparams := origin.TypeParams()
		if tparams == nil {
			continue
		}
		for i := range tparams.Len() {
			if tparams.At(i) != tp {
				continue
			}
			obj, _ := origin.Object().(*types.Func)
			if obj == nil {
				// A closure has no name a call site could look up, so keep
				// looking for the function that declares the parameter.
				continue
			}
			name, _ := stripTypeArgs(reflectFuncName(obj))
			return name, i, true
		}
	}
	return "", 0, false
}

// recordArgReflected finds the type(s) of a function argument, which is being used in reflection
// and excludes these types from obfuscation
// It also checks if this argument has any relation to a function parameter and returns it if found.
func (ri *reflectInspector) recordArgReflected(fun *ssa.Function, val ssa.Value, visited map[ssa.Value]bool) *ssa.Parameter {
	// make sure we visit every val only once, otherwise there will be infinite recursion
	if visited[val] {
		return nil
	}

	/* fmt.Printf("val: %v %T %v\n", val, val, val.Type()) */
	visited[val] = true

	// The static type is reflected even when the value's SSA origin is not
	// traceable (for example, indexing a slice returned by append).
	//
	// A type parameter is not a type anything can be recorded for: only a call
	// site knows what instantiates it, so record the positions the callers have
	// to complete instead, as for the type argument of reflect.TypeFor.
	ri.recordReflectType(fun, val.Type())

	// A channel of interface values hands the concrete types sent through it
	// to whoever reflects on a received value. The send need not be in this
	// function: it can sit behind a channel parameter or a closure.
	if _, ok := val.Type().(*types.Chan); ok {
		ri.recordChannelSends(fun, val, visited)
	}

	switch val := val.(type) {
	case *ssa.Phi:
		var param *ssa.Parameter
		for _, edge := range val.Edges {
			p := ri.recordArgReflected(fun, edge, visited)
			if param == nil {
				param = p
			}
		}
		return param
	case *ssa.IndexAddr:
		for _, ref := range *val.Referrers() {
			if store, ok := ref.(*ssa.Store); ok {
				ri.recordArgReflected(fun, store.Val, visited)
			}
		}
		return ri.recordArgReflected(fun, val.X, visited)
	case *ssa.Slice:
		// Slicing a backing array or another slice keeps the same elements,
		// and their addresses are derived from this value, so the values
		// stored through its index are part of what reflection sees.
		ri.recordReferrersReflected(fun, val, visited)
		return ri.recordArgReflected(fun, val.X, visited)
	case *ssa.Call:
		// A container whose body belongs to another package keeps the
		// interface values it was given, and whoever reflects on one of them
		// reads back the concrete type that was boxed at a call site here.
		// A sync.Map is the canonical case: Store and Load are both calls on
		// the same receiver, and only this package sees what went in.
		ri.recordContainerStores(fun, callReceiver(&val.Call), visited)
		// For a tuple, the Extract below selects the reflected result.
		// Following result zero here would also mark an unrelated argument.
		if _, tuple := val.Type().(*types.Tuple); !tuple {
			ri.recordReturnedParam(fun, &val.Call, 0, visited)
		}
		// A returned slice can contain the input models after reordering.
		// Only follow same-typed arguments rather than tainting every input.
		if _, ok := val.Type().(*types.Slice); ok {
			for _, arg := range val.Call.Args {
				if types.Identical(arg.Type(), val.Type()) {
					if param := ri.recordArgReflected(fun, arg, visited); param != nil {
						return param
					}
				}
			}
		}
	case *ssa.MakeInterface:
		return ri.recordArgReflected(fun, val.X, visited)
	case *ssa.UnOp:
		ri.recordReferrersReflected(fun, val, visited)
		return ri.recordArgReflected(fun, val.X, visited)
	case *ssa.FieldAddr:
		// The field of a reflected value is part of that value, so a value
		// stored into the field is reachable through reflection. This is the
		// route a concrete type takes into an interface-typed field, which
		// the field's own static type does not spell out. The store can sit in
		// a function the reflecting call never reaches, so the values this
		// package writes into the same field are indexed up front.
		ri.recordReferrersReflected(fun, val, visited)
		if key, ok := fieldStoreKeyOf(val); ok {
			for _, stored := range ri.fieldStores[key] {
				// The value can be a parameter of the function which stores
				// it, and the concrete type behind it then only exists at
				// that function's call sites.
				if param := ri.recordArgReflected(fun, stored, visited); param != nil {
					ri.markReflectedParam(param.Parent(), param)
				}
			}
		}
		// The store can sit in another package, which recorded the parameter
		// it wrote here; this package's calls to that function are the only
		// place the boxed type exists.
		if pos, ok := fieldPositionOfAddr(val); ok {
			for _, store := range ri.fieldParamStores[pos] {
				ri.markStoredArgument(fun, store, visited)
			}
		}
		return ri.recordArgReflected(fun, val.X, visited)

	case *ssa.Alloc:
		/* fmt.Printf("recording val %v \n", *val.Referrers()) */
		ri.recursivelyRecordUsedForReflect(val.Type())
		ri.recordReferrersReflected(fun, val, visited)

		// relatedParam needs to revisit nodes so create an empty map
		visited := make(map[ssa.Value]bool)

		// check if the found alloc gets tainted by function parameters
		return relatedParam(val, visited)

	case *ssa.ChangeType:
		ri.recursivelyRecordUsedForReflect(val.X.Type())
		return ri.recordArgReflected(fun, val.X, visited)
	case *ssa.ChangeInterface:
		// Converting a value to a wider interface keeps the same concrete
		// value, so a caller which marks this parameter reflected reaches it.
		ri.recursivelyRecordUsedForReflect(val.X.Type())
		return ri.recordArgReflected(fun, val.X, visited)
	case *ssa.Lookup:
		// A map lookup returns the map's element type, so the concrete value
		// behind an interface element is only reachable through the map.
		return ri.recordArgReflected(fun, val.X, visited)
	case *ssa.MakeMap:
		ri.recursivelyRecordUsedForReflect(val.Type())
		// The entries of a map are written by MapUpdate, which a reflected
		// lookup reads back as values of the element type; a key of interface
		// type carries a concrete type the same way.
		if refs := val.Referrers(); refs != nil {
			for _, ref := range *refs {
				if update, ok := ref.(*ssa.MapUpdate); ok && update.Map == val {
					ri.recordArgReflected(fun, update.Value, visited)
					ri.recordArgReflected(fun, update.Key, visited)
				}
			}
		}
	case *ssa.MakeChan:
		ri.recursivelyRecordUsedForReflect(val.Type())
	case *ssa.MakeSlice:
		// The elements of a slice are reachable through its index, so the
		// values stored into the addresses derived from it are part of what
		// reflection sees, as for a map's entries.
		ri.recursivelyRecordUsedForReflect(val.Type())
		ri.recordReferrersReflected(fun, val, visited)
	case *ssa.Const:
		ri.recursivelyRecordUsedForReflect(val.Type())
	case *ssa.Global:
		ri.recursivelyRecordUsedForReflect(val.Type())

		// A global's content is what reflection sees. SSA has no referrers for
		// a global, so follow the values the package writes into it; a table
		// of interface values is only reachable this way.
		for _, stored := range ri.globalStores[val] {
			// The value can be a parameter of the function which stores it,
			// and the concrete type behind it then only exists at that
			// function's call sites.
			if param := ri.recordArgReflected(fun, stored, visited); param != nil {
				ri.markReflectedParam(param.Parent(), param)
			}
		}
		// The global can be filled by another package, which recorded the
		// parameter it stored; this package's calls to that function are the
		// only place the boxed type exists.
		for _, store := range ri.globalParamStores[globalPositionName(val)] {
			ri.markStoredArgument(fun, store, visited)
		}
	case *ssa.Parameter:
		// this only finds the parameters who want to be found,
		// otherwise relatedParam is used for more in depth analysis

		ri.recursivelyRecordUsedForReflect(val.Type())
		return val
	case *ssa.Extract:
		// A multi-value call returns a tuple, and each result is an Extract
		// which names no operand of its own. Follow the call so a container
		// lookup's element stays reachable, as for a single-value call.
		if tuple, ok := val.Tuple.(*ssa.Call); ok {
			ri.recordArgReflected(fun, tuple, visited)
			ri.recordReturnedParam(fun, &tuple.Call, val.Index, visited)
		}
		// The values of a range over a map arrive as an Extract of the
		// iterator's Next instruction, which names no map of its own, so
		// follow the iterator back to the map being ranged over.
		if next, ok := val.Tuple.(*ssa.Next); ok && !next.IsString {
			return ri.recordArgReflected(fun, next.Iter, visited)
		}
	case *ssa.Range:
		// An iterator reads the map its range instruction was given, so the
		// values an iteration produces are the ones stored into that map.
		return ri.recordArgReflected(fun, val.X, visited)
	case *ssa.FreeVar:
		// A closure reads a captured variable through a FreeVar, which names
		// no operand of its own. Follow the MakeClosure sites which build this
		// function, so a value reflected inside a closure is traced back to
		// the producer in the enclosing function.
		for i, freeVar := range val.Parent().FreeVars {
			if freeVar != val {
				continue
			}
			for _, bindings := range ri.closureBindings[val.Parent()] {
				if i < len(bindings) {
					ri.recordArgReflected(fun, bindings[i], visited)
				}
			}
			break
		}
	}

	return nil
}

// callReceiver returns the receiver a call passes, or nil when the call has no
// receiver or binds it into a function value first. An invoke names its
// receiver as the called value rather than as an argument.
func callReceiver(call *ssa.CallCommon) ssa.Value {
	if call.IsInvoke() {
		return call.Value
	}
	sig := call.Signature()
	if sig == nil || sig.Recv() == nil || len(call.Args) == 0 {
		return nil
	}
	return call.Args[0]
}

// producingCall returns the call a value is the result of, looking through the
// conversions and extracts which keep the same value. A container returned by
// another package, such as context.WithValue's context, is only reachable
// through its constructor.
func producingCall(value ssa.Value) *ssa.CallCommon {
	switch value := value.(type) {
	case *ssa.Call:
		return &value.Call
	case *ssa.Extract:
		if call, ok := value.Tuple.(*ssa.Call); ok {
			return &call.Call
		}
	case *ssa.ChangeInterface:
		return producingCall(value.X)
	case *ssa.ChangeType:
		return producingCall(value.X)
	}
	return nil
}

// recordContainerStores records the interface values this package hands to a
// container a reflected value is read out of. The container's methods live in
// another package, so the walker can neither see what they store nor follow a
// load back to the store that filled the slot; the boxed types exist only at
// the call sites of this package, which are found through the shared receiver.
func (ri *reflectInspector) recordContainerStores(fun *ssa.Function, recv ssa.Value, visited map[ssa.Value]bool) {
	if recv == nil {
		return
	}
	// A constructor in another package returns the container this package later
	// reads from, as context.WithValue does. The store and the read then share
	// no receiver, only the returned value, and the boxed type still exists at
	// the constructor's call site here.
	if call := producingCall(recv); call != nil {
		for i, arg := range call.Args {
			if i == 0 && call.Signature() != nil && call.Signature().Recv() != nil {
				// The receiver of the producing call, not a value it stores.
				continue
			}
			if hasInterfaceData(arg.Type()) {
				ri.recordArgReflected(fun, arg, visited)
			}
		}
	}
	// Every call this package makes on the same receiver is part of what the
	// container holds: the store can be in another function, and a container in
	// a package-level variable has no referrers at all, so the index built up
	// front is the only route from the read back to the store.
	for _, call := range ri.callSites[receiverPathOf(recv)] {
		args := call.Args
		if !call.IsInvoke() {
			// A static method call passes its receiver as the first argument.
			if sig := call.Signature(); sig == nil || sig.Recv() == nil || len(args) == 0 {
				continue
			}
			args = args[1:]
		}
		for _, arg := range args {
			if hasInterfaceData(arg.Type()) {
				ri.recordArgReflected(fun, arg, visited)
			}
		}
	}
}

// recordChannelSends records the values sent into a channel which reflection
// reads from. A channel value only refers to the sends of the function that
// made it: a send in another function of the package receives the channel as a
// parameter, and a send in a closure receives it as a free variable. Both still
// belong to this package, so the calls and the closure bindings which hand the
// channel on are followed here.
func (ri *reflectInspector) recordChannelSends(fun *ssa.Function, ch ssa.Value, visited map[ssa.Value]bool) {
	walked := make(map[ssa.Value]bool)
	var walk func(fun *ssa.Function, ch ssa.Value)
	// follow adds every channel this package stores into or loads from one
	// container position. The send reads a load of that position rather than
	// the value stored into it, so both directions belong to the walk.
	follow := func(key channelPosition) {
		for _, sibling := range ri.channelPositions[key] {
			if parent := sibling.Parent(); parent != nil {
				walk(parent, sibling)
			}
		}
	}
	// walkLoad follows a load of a captured variable, which a send takes as
	// its channel once the cell holds one.
	walkLoad := func(fun *ssa.Function, load *ssa.UnOp) {
		if load.Op != token.MUL {
			return
		}
		if _, ok := load.Type().(*types.Chan); ok {
			walk(fun, load)
		}
	}
	// walkBound follows the free variable a closure reads a bound value
	// through, such as the cell holding a captured channel.
	walkBound := func(closure *ssa.Function, bindings []ssa.Value, bound ssa.Value) {
		for i, binding := range bindings {
			if binding == bound && i < len(closure.FreeVars) {
				walk(closure, closure.FreeVars[i])
			}
		}
	}
	walk = func(fun *ssa.Function, ch ssa.Value) {
		// A function can pass the channel back to itself, directly or
		// through another one, and the parameter value would be the same.
		if walked[ch] {
			return
		}
		walked[ch] = true
		// The channel a send reads out of a container is a different SSA
		// value from the one stored there, and the store can sit in another
		// function, so every channel of that position is part of the walk.
		if key, ok := channelPositionOfLoad(ch); ok {
			follow(key)
		}
		refs := ch.Referrers()
		if refs == nil {
			return
		}
		for _, ref := range *refs {
			switch ref := ref.(type) {
			case *ssa.Send:
				if ref.Chan == ch {
					// The value can be a parameter of this function, whose
					// callers then hand their own arguments to reflection.
					if param := ri.recordArgReflected(fun, ref.X, visited); param != nil {
						ri.markReflectedParam(fun, param)
					}
				}
			case *ssa.MakeClosure:
				if closure, ok := ref.Fn.(*ssa.Function); ok {
					walkBound(closure, ref.Bindings, ch)
				}
			case *ssa.UnOp:
				walkLoad(fun, ref)
			case *ssa.ChangeType:
				// Passing the channel where only one direction is allowed
				// converts it, and the send uses the converted value.
				if _, ok := ref.Type().(*types.Chan); ok {
					walk(fun, ref)
				}
			case *ssa.Store:
				// A captured variable lives in a cell, so the channel is
				// stored into it before a closure loads it again. A struct
				// field or a slice element keeps it in the same position at
				// every store, so the loads of that position read it back.
				if ref.Val == ch {
					if cell, ok := ref.Addr.(*ssa.Alloc); ok {
						walk(fun, cell)
					}
					if key, ok := channelPositionOfAddr(ref.Addr); ok {
						follow(key)
					}
				}
			case *ssa.MapUpdate:
				// A send takes the map's lookup as its channel, which names
				// the map rather than the channel stored in it.
				if ref.Value == ch {
					follow(channelPositionOfMap(ref.Map))
				}
			case ssa.CallInstruction:
				call := ref.Common()
				callee := call.StaticCallee()
				if callee == nil || callee.Blocks == nil {
					continue
				}
				// An instantiated generic function belongs to no package of
				// its own, so its Pkg is nil; the generic function it was
				// instantiated from names the package the call is local to.
				pkg := callee.Pkg
				if pkg == nil {
					pkg = ssaFuncOrigin(callee).Pkg
				}
				if pkg == nil || pkg.Pkg != ri.pkg {
					continue
				}
				for i, arg := range call.Args {
					if arg == ch && i < len(callee.Params) {
						walk(callee, callee.Params[i])
					}
				}
			}
		}
	}
	walk(fun, ch)
}

// recordReferrersReflected records the values derived from a reflected value,
// such as its fields or elements, and the values stored into it. Other
// referrers, like calls taking the value as an argument, produce values which
// are not part of the reflected one.
func (ri *reflectInspector) recordReferrersReflected(fun *ssa.Function, val ssa.Value, visited map[ssa.Value]bool) {
	refs := val.Referrers()
	if refs == nil {
		return
	}
	for _, ref := range *refs {
		switch ref := ref.(type) {
		case *ssa.FieldAddr, *ssa.IndexAddr, *ssa.Slice, *ssa.UnOp,
			*ssa.Phi, *ssa.ChangeType, *ssa.ChangeInterface, *ssa.MakeInterface:
			ri.recordArgReflected(fun, ref.(ssa.Value), visited)
		case *ssa.Store:
			// Writing into the value writes part of what reflection can see.
			// The stored value's static type may be an interface while its
			// concrete type is what reflection exposes, as in a table of
			// any values.
			ri.recordArgReflected(fun, ref.Val, visited)
		}
	}
}

// relatedParam checks if a route to a function parameter can be constructed
// from a ssa.Value, and returns the parameter if it found one.
func relatedParam(val ssa.Value, visited map[ssa.Value]bool) *ssa.Parameter {
	// every val should only be visited once to prevent infinite recursion
	if visited[val] {
		return nil
	}

	/* fmt.Printf("related val: %v %T %v\n", val, val, val.Type()) */

	visited[val] = true

	switch x := val.(type) {
	case *ssa.Parameter:
		// a parameter has been found
		return x
	case *ssa.UnOp:
		if param := relatedParam(x.X, visited); param != nil {
			return param
		}
	case *ssa.FieldAddr:
		/* fmt.Printf("addr: %v\n", x)
		fmt.Printf("addr.X: %v %T\n", x.X, x.X) */

		if param := relatedParam(x.X, visited); param != nil {
			return param
		}
	}

	refs := val.Referrers()
	if refs == nil {
		return nil
	}

	for _, ref := range *refs {
		/* fmt.Printf("ref: %v %T\n", ref, ref) */

		var param *ssa.Parameter
		switch ref := ref.(type) {
		case *ssa.FieldAddr:
			param = relatedParam(ref, visited)

		case *ssa.UnOp:
			param = relatedParam(ref, visited)

		case *ssa.Store:
			if param := relatedParam(ref.Val, visited); param != nil {
				return param
			}

			param = relatedParam(ref.Addr, visited)

		}

		if param != nil {
			return param
		}
	}
	return nil
}

// hasInterfaceData reports whether typ is an interface type or contains one, so
// that a value of typ can hold a concrete type which reflection exposes even
// though the reflecting call site only sees an interface.
//
// The walk is structural and bounded by the type graph, so a cyclic type stops
// at its first repetition.
func hasInterfaceData(t types.Type) bool {
	return hasInterfaceDataImpl(t, make(map[types.Type]bool))
}

func hasInterfaceDataImpl(t types.Type, seen map[types.Type]bool) bool {
	if t == nil || seen[t] {
		return false
	}
	seen[t] = true
	switch t := t.(type) {
	case *types.Interface:
		return true
	case *types.Alias:
		return hasInterfaceDataImpl(t.Rhs(), seen)
	case *types.Named:
		return hasInterfaceDataImpl(t.Underlying(), seen)
	case *types.Pointer:
		return hasInterfaceDataImpl(t.Elem(), seen)
	case *types.Slice:
		return hasInterfaceDataImpl(t.Elem(), seen)
	case *types.Array:
		return hasInterfaceDataImpl(t.Elem(), seen)
	case *types.Chan:
		return hasInterfaceDataImpl(t.Elem(), seen)
	case *types.Map:
		return hasInterfaceDataImpl(t.Key(), seen) || hasInterfaceDataImpl(t.Elem(), seen)
	case *types.Struct:
		for i := range t.NumFields() {
			if hasInterfaceDataImpl(t.Field(i).Type(), seen) {
				return true
			}
		}
	}
	return false
}

// recursivelyRecordUsedForReflect calls recordUsedForReflect on any named
// types and fields under typ.
//
// Named types and fields reachable via reflection are recorded.
// Foreign named types use the declaring package's hash salt, while fields use
// [hashWithStruct], which is consistent across packages.
func (ri *reflectInspector) recursivelyRecordUsedForReflect(t types.Type) {
	ri.recursivelyRecordUsedForReflectImpl(t, make(map[types.Type]bool))
}

func (ri *reflectInspector) recursivelyRecordUsedForReflectImpl(t types.Type, visited map[types.Type]bool) {
	if t == nil || visited[t] {
		return
	}
	visited[t] = true

	switch t := t.(type) {
	case *types.Alias:
		ri.recursivelyRecordUsedForReflectImpl(t.Rhs(), visited)

	case *types.Named:
		obj := t.Obj()
		if obj.Pkg() == nil {
			return
		}
		if ri.walkedTypes[obj] {
			// This object's members were recorded already. A new instantiation
			// of the same origin still substitutes its own type arguments into
			// them, so only that part can still add anything.
			if t.TypeArgs().Len() > 0 && !ri.walkedInstantiations[t] {
				ri.walkedInstantiations[t] = true
				ri.recordInstantiationMembers(t, visited)
			}
			return
		}
		if ri.walkedTypes == nil {
			ri.walkedTypes = make(map[types.Object]bool)
		}
		ri.walkedTypes[obj] = true
		ri.recordUsedForReflect(obj, nil)
		for i := range t.NumMethods() {
			method := t.Method(i)
			if isGenericMethod(method) {
				continue
			}
			if method.Exported() {
				ri.recordUsedForReflect(method, nil)
			}
		}
		// Match [computeFieldToStruct]: use the generic/origin struct, not an
		// instantiated underlying, so field identities line up with [hashWithStruct].
		ri.recursivelyRecordUsedForReflectImpl(t.Origin().Underlying(), visited)
		ri.walkedInstantiations[t] = true
		ri.recordInstantiationMembers(t, visited)

	case *types.Struct:
		for i := range t.NumFields() {
			field := t.Field(i)
			if field.Pkg() != nil {
				// Preserve every field on a struct reached via reflection, including
				// fields declared in other packages
				originField := field.Origin()
				ri.recordUsedForReflect(originField, t)
			}
			ri.recursivelyRecordUsedForReflectImpl(field.Type(), visited)
		}
	case *types.Interface:
		for i := range t.NumMethods() {
			ri.recordUsedForReflect(t.Method(i), nil)
		}
		// reflect.Type.Method and MethodByName expose the method set of an
		// interface type, including the methods it embeds, so the types their
		// signatures mention are reachable too. A defined interface reaches
		// this walk through [reflectInspector.recordMethodSignatures], but an
		// unnamed one has no type object to record and only appears here.
		for method := range t.Methods() {
			ri.recursivelyRecordUsedForReflectImpl(method.Type(), visited)
		}

	case *types.Map:
		// reflect.Type.Key and Elem both expose component types.
		ri.recursivelyRecordUsedForReflectImpl(t.Key(), visited)
		ri.recursivelyRecordUsedForReflectImpl(t.Elem(), visited)

	case *types.Signature:
		// reflect.Type.In and Out expose the parameter and result types.
		for _, tuple := range [...]*types.Tuple{t.Params(), t.Results()} {
			for i := range tuple.Len() {
				ri.recursivelyRecordUsedForReflectImpl(tuple.At(i).Type(), visited)
			}
		}

	case interface{ Elem() types.Type }:
		// Get past pointers, slices, etc.
		ri.recursivelyRecordUsedForReflectImpl(t.Elem(), visited)
	}
}

// recordInstantiationMembers records the members that a generic instantiation
// substitutes with its type arguments. Recording the origin type object covers
// neither them nor the field types of its own underlying struct, because the
// origin's method set only mentions the type parameters and its struct only
// holds them as field types.
func (ri *reflectInspector) recordInstantiationMembers(t *types.Named, visited map[types.Type]bool) {
	ri.recordMethodSignatures(t, visited)
	// The origin struct's fields are already recorded with the origin as their
	// parent, matching [hashWithStruct], so only the substituted field types are
	// left to walk.
	if st, ok := t.Underlying().(*types.Struct); ok {
		for i := range st.NumFields() {
			ri.recursivelyRecordUsedForReflectImpl(st.Field(i).Type(), visited)
		}
	}
}

// Reflection cannot enumerate methods with their own type parameters.
// Walking their signatures can also recurse forever: instantiating G[T]
// gives its method M[E]() G[E] a fresh E, and the walk repeats on G[E].
// Ordinary methods on generic receivers remain visible to reflection.
func isGenericMethod(method *types.Func) bool {
	return method.Signature().TypeParams().Len() > 0
}

// recordMethodSignatures recurses into the parameter and result types of every
// method in the named type's method set. Both the value and the pointer method
// set are walked, since Garble does not track whether the program reflects the
// type or a pointer to it. Recording a name does not make a method reachable,
// so Garble's dead-method elimination is unaffected.
func (ri *reflectInspector) recordMethodSignatures(t *types.Named, visited map[types.Type]bool) {
	for _, recv := range [...]types.Type{t, types.NewPointer(t)} {
		for method := range types.NewMethodSet(recv).Methods() {
			fn := method.Obj().(*types.Func)
			if !isGenericMethod(fn) {
				ri.recursivelyRecordUsedForReflectImpl(fn.Type(), visited)
			}
		}
	}
}

func (ri *reflectInspector) recordGenericMethodNames(t types.Type, seen map[types.Type]bool) {
	if t == nil || seen[t] {
		return
	}
	seen[t] = true
	switch t := t.(type) {
	case *types.Alias:
		ri.recordGenericMethodNames(t.Rhs(), seen)
	case *types.Named:
		for i := range t.NumMethods() {
			method := t.Method(i)
			if isGenericMethod(method) {
				continue
			}
			if method.Exported() {
				ri.recordUsedForReflect(method, nil)
			}
			ri.recordGenericMethodNames(method.Type(), seen)
		}
		ri.recordGenericMethodNames(t.Underlying(), seen)
	case *types.Interface:
		for i := range t.NumMethods() {
			ri.recordUsedForReflect(t.Method(i), nil)
			ri.recordGenericMethodNames(t.Method(i).Type(), seen)
		}
	case *types.Struct:
		for i := range t.NumFields() {
			ri.recordGenericMethodNames(t.Field(i).Type(), seen)
		}
	case *types.Signature:
		for _, tuple := range []*types.Tuple{t.Params(), t.Results()} {
			for i := range tuple.Len() {
				ri.recordGenericMethodNames(tuple.At(i).Type(), seen)
			}
		}
	case *types.Map:
		ri.recordGenericMethodNames(t.Key(), seen)
		ri.recordGenericMethodNames(t.Elem(), seen)
	case interface{ Elem() types.Type }:
		ri.recordGenericMethodNames(t.Elem(), seen)
	}
}

// obfuscatedObjectName returns the obfuscated name of a types.Object,
// parent is needed to correctly get the obfuscated name of struct fields
func (ri *reflectInspector) obfuscatedObjectName(obj types.Object, parent *types.Struct) string {
	pkg := obj.Pkg()
	if pkg == nil {
		return "" // builtin objects have no package or obfuscated name
	}
	if pkg.Path() == "$ssa" {
		// go/ssa creates these types for analysis, not from source Garble can rename.
		// There is no listed package or obfuscated name to record for them.
		return ""
	}

	if v, ok := obj.(*types.Var); ok && parent != nil {
		return hashWithStruct(parent, v)
	}
	if fn, ok := obj.(*types.Func); ok && fn.Signature().Recv() != nil && fn.Exported() {
		return obfuscatedMethodName(fn.Name())
	}

	lpkg := ri.lpkg
	if pkg != ri.pkg {
		var ok bool
		lpkg, ok = sharedCache.ListedPackages.get(pkg.Path())
		if !ok {
			// A test binary may only list the test variant of the package it
			// links, while the reflected object names the bare import path.
			if variantPath := ri.lpkg.testVariantPath(pkg.Path()); variantPath != "" {
				lpkg, ok = sharedCache.ListedPackages.get(variantPath)
			}
		}
		if !ok {
			panic("missing listed package for foreign reflected object: " + pkg.Path())
		}
	}
	return obfuscatedPackageObjectName(lpkg, obj.Name())
}

// recordUsedForReflect records the objects whose names we cannot obfuscate due to reflection.
// We currently record named types and fields.
func (ri *reflectInspector) recordUsedForReflect(obj types.Object, parent *types.Struct) {
	obfName := ri.obfuscatedObjectName(obj, parent)
	if obfName == "" {
		return
	}
	ri.result.ReflectedObjects[obfName] = true
	ri.result.ReflectObjectNames[obfName] = obj.Name()
	if flagDebug {
		log.Printf("reflect: preserving object %s as %q -> %q", obj, obfName, obj.Name())
	}
}

func (ri *reflectInspector) usedForReflect(obj types.Object) bool {
	obfName := ri.obfuscatedObjectName(obj, nil)
	if obfName == "" {
		return false
	}
	// TODO: Note that this does an object lookup by obfuscated name.
	// We should probably use unique object identifiers or strings,
	// such as go/types/objectpath.
	return ri.result.ReflectedObjects[obfName]
}

// We only mark named objects, so this function looks for a named object
// corresponding to a type.
func typeToObj(typ types.Type) types.Object {
	switch t := typ.(type) {
	case *types.Named:
		return t.Obj()
	case *types.Struct:
		if t.NumFields() > 0 {
			return t.Field(0)
		}
	case interface{ Elem() types.Type }:
		return typeToObj(t.Elem())
	}
	return nil
}

// reflectFuncName returns the name a function is keyed by in the reflection
// records: [pkgCache.ReflectAPIs], [pkgCache.ReflectTypeParams] and the caller
// and callee names of [pkgCache.ReflectCallEdges].
//
// A package rebuilt for a test binary is typechecked under its listing key,
// which spells the import path as "path [path.test]", but cmd/go gives the
// compiler the plain path and every package that imports it names its objects
// by that plain path. A key built from the typechecked package must therefore
// be spelled with the plain path as well. A key that keeps the variant spelling
// is never found again by a caller in another package, so the arguments such a
// caller passes to it go unrecorded and their reflected names stay obfuscated.
func reflectFuncName(obj *types.Func) string {
	name := obj.FullName()
	pkg := obj.Pkg()
	if pkg == nil || sharedCache == nil {
		return name
	}
	path := pkg.Path()
	lpkg, ok := sharedCache.ListedPackages.get(path)
	if !ok {
		return name
	}
	plain := lpkg.baseImportPath()
	if plain == path {
		return name
	}
	// The variant spelling qualifies the function itself and every named type
	// in its signature, so replace all of them.
	return strings.ReplaceAll(name, path, plain)
}

// stripTypeArgs removes generic type arguments from instantiated names like:
// "main.F[main.T]" -> "main.F"
// "(*pkg.Type[go.shape.int]).Method" -> "(*pkg.Type).Method"
// The second return value indicates whether any type arguments were stripped.
func stripTypeArgs(name string) (string, bool) {
	if !strings.Contains(name, "[") {
		return name, false
	}
	var b strings.Builder
	b.Grow(len(name))
	depth := 0
	for _, r := range name {
		switch r {
		case '[':
			depth++
		case ']':
			if depth > 0 {
				depth--
				continue
			}
			b.WriteRune(r)
		default:
			if depth == 0 {
				b.WriteRune(r)
			}
		}
	}
	return b.String(), true
}

func ssaFuncOrigin(fn *ssa.Function) *ssa.Function {
	if orig := fn.Origin(); orig != nil {
		return orig
	}
	return fn
}
