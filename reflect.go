package main

import (
	_ "embed"
	"go/constant"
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
//go:linkname _garbleAtomicLoad internal/runtime/atomic.Loadp
func _garbleAtomicLoad(addr *unsafe.Pointer) unsafe.Pointer

//go:linkname _garbleAtomicCAS internal/runtime/atomic.casPointer
func _garbleAtomicCAS(addr *unsafe.Pointer, old, val unsafe.Pointer) bool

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
	work            reflectWorklist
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
	// globalCalls holds the calls this package passes a package-level
	// variable to. A global has no referrers, so these calls would otherwise
	// be unreachable when the variable is read through reflection.
	globalCalls map[*ssa.Global][]*ssa.CallCommon
	// A generic function value can be invoked indirectly. Index its type
	// arguments where it is used, before we lose the static callee.
	instantiatedValues []instantiatedValue
	// fieldParamStores and globalParamStores index the parameters the merged
	// dependency caches report as written into a container position, keyed the
	// way this package names that position.
	fieldParamStores  map[fieldPosition][]reflectParamStore
	globalParamStores map[string][]reflectParamStore
	// resultParams indexes the parameters a callee returns unchanged, keyed by
	// the callee's name.
	resultParams map[string][]reflectResultParam
	// localResultParams holds the same summaries for function literals, which
	// have no name to key a package-cache entry by and can only be called from
	// the package that declares them.
	localResultParams map[*ssa.Function][]reflectResultParam
	// containerStores indexes the parameters a callee writes into a container
	// reached from another parameter or its receiver, keyed by the callee's
	// name.
	containerStores map[string][]reflectContainerStore
	// callbacks indexes callback invocations by helper or factory result.
	callbacks map[string][]reflectCallback
	// localCallbacks indexes callback invocations inside function literals,
	// which have no name and are only called from their own package.
	localCallbacks map[*ssa.Function][]reflectCallback
	// returnedClosures maps a function literal to the factory results which
	// return it, so its container stores can name the factory parameter.
	returnedClosures map[*ssa.Function][]returnedClosure
	// paramStoresDone guards the summary scan, which only has to run once.
	paramStoresDone bool
	// seenParamStores, seenResultParams and
	// seenContainerStores deduplicate the summaries this package records for
	// its own functions.
	seenParamStores     map[reflectParamStore]bool
	seenResultParams    map[reflectResultParam]bool
	seenContainerStores map[reflectContainerStore]bool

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

	ri.indexGlobalStores(ssaPkg)
	ri.indexClosureBindings(ssaPkg)
	ri.indexReturnedClosures(ssaPkg)
	ri.indexChannelPositions(ssaPkg)
	ri.indexFieldStores(ssaPkg)
	ri.indexCallSites(ssaPkg)
	ri.indexParamSummaries()
	ri.recordParamStores(ssaPkg)
	ri.indexCallbacks(ssaPkg)
	ri.seedReflectInternals()
	ri.solvePackageReflection(ssaPkg)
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
	reflectAnalysisSteps(ssaPkg, func(fn *ssa.Function) {
		for _, block := range fn.Blocks {
			for _, inst := range block.Instrs {
				visit(fn, inst)
			}
		}
	}, func(*types.Func) {})
}

// channelSendStates calls visit for every send of a value into a channel in
// inst, covering an ordinary *ssa.Send and the send cases of a *ssa.Select.
// A select with a default or several cases is an *ssa.Select whose send cases
// store their value in States[i].Send with Dir == types.SendOnly.
func channelSendStates(inst ssa.Instruction, visit func(ch, value ssa.Value)) {
	switch inst := inst.(type) {
	case *ssa.Send:
		visit(inst.Chan, inst.X)
	case *ssa.Select:
		for _, state := range inst.States {
			if state.Dir == types.SendOnly {
				visit(state.Chan, state.Send)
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
		case *ssa.Send, *ssa.Select:
			channelSendStates(inst, func(ch, value ssa.Value) {
				if global := globalOfAddr(ch); global != nil {
					ri.globalStores[global] = append(ri.globalStores[global], value)
				}
			})
		case *ssa.Call:
			// The copy builtin writes the source slice's elements into a
			// global destination, which has no store instruction to index.
			if builtin, ok := inst.Call.Value.(*ssa.Builtin); ok && builtin.Name() == "copy" {
				if args := inst.Call.Args; len(args) >= 2 {
					if global := globalOfAddr(args[0]); global != nil {
						ri.globalStores[global] = append(ri.globalStores[global], args[1])
					}
				}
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
	ri.globalCalls = make(map[*ssa.Global][]*ssa.CallCommon)
	var operands []*ssa.Value
	scanPackageInstrs(ssaPkg, func(fun *ssa.Function, inst ssa.Instruction) {
		operands = inst.Operands(operands[:0])
		for _, op := range operands {
			if op == nil {
				continue
			}
			fn, ok := (*op).(*ssa.Function)
			if !ok || fn == nil {
				continue
			}
			if name, targs := instantiatedFuncTypeArgs(fn); name != "" {
				ri.instantiatedValues = append(ri.instantiatedValues, instantiatedValue{fun, name, targs})
			}
		}

		call, ok := inst.(ssa.CallInstruction)
		if !ok {
			return
		}
		if name := staticCallName(call.Common()); name != "" {
			ri.calleeCallSites[name] = append(ri.calleeCallSites[name], call.Common())
		}
		for _, arg := range call.Common().Args {
			if global := globalOfAddr(arg); global != nil {
				ri.globalCalls[global] = append(ri.globalCalls[global], call.Common())
			}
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
	// These methods store values through internal fields or unsafe
	// pointers. Seed their writes locally so forwarding uses the same
	// path as for ordinary Go containers. Lookup and comparison arguments
	// never become part of the stored value.
	ri.containerStores = map[string][]reflectContainerStore{
		"(*sync.Map).Store":                     {{Recv: true, Param: 0}, {Recv: true, Param: 1}},
		"(*sync.Map).LoadOrStore":               {{Recv: true, Param: 0}, {Recv: true, Param: 1}},
		"(*sync.Map).Swap":                      {{Recv: true, Param: 0}, {Recv: true, Param: 1}},
		"(*sync.Map).CompareAndSwap":            {{Recv: true, Param: 2}},
		"(*sync.Pool).Put":                      {{Recv: true, Param: 0}},
		"(*sync/atomic.Value).Store":            {{Recv: true, Param: 0}},
		"(*sync/atomic.Value).Swap":             {{Recv: true, Param: 0}},
		"(*sync/atomic.Value).CompareAndSwap":   {{Recv: true, Param: 1}},
		"(*sync/atomic.Pointer).Store":          {{Recv: true, Param: 0}},
		"(*sync/atomic.Pointer).Swap":           {{Recv: true, Param: 0}},
		"(*sync/atomic.Pointer).CompareAndSwap": {{Recv: true, Param: 1}},
		// container/list stores through its unexported Element.Value field
		// or moves another list's elements into the receiver. Its package does
		// not depend on reflect, so its records are not computed.
		"(*container/list.List).PushBack":      {{Recv: true, Param: 0}},
		"(*container/list.List).PushFront":     {{Recv: true, Param: 0}},
		"(*container/list.List).InsertBefore":  {{Recv: true, Param: 0}},
		"(*container/list.List).InsertAfter":   {{Recv: true, Param: 0}},
		"(*container/list.List).PushBackList":  {{Recv: true, Param: 0}},
		"(*container/list.List).PushFrontList": {{Recv: true, Param: 0}},
	}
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
	for _, store := range ri.result.ReflectContainerStores {
		ri.containerStores[store.Func] = append(ri.containerStores[store.Func], store)
	}
	// maps.Copy writes the source entries through a range over the source
	// map, slices.Insert and slices.Replace write the inserted values through
	// builtin copy and append, maps.Clone copies the map through a runtime
	// call, and slices.Concat builds a new slice from the elements of each
	// input slice. The standard library packages which declare them do not
	// depend on reflect, so their records are not computed and the transfers
	// are seeded here. A recorded entry for the same function, from a build
	// which did analyze them, is kept alongside.
	for _, store := range []reflectContainerStore{
		{Func: "maps.Copy", Param: 1, Container: 0},
		{Func: "slices.Insert", Param: 2, Container: 0},
		{Func: "slices.Replace", Param: 3, Container: 0},
	} {
		if !slices.Contains(ri.containerStores[store.Func], store) {
			ri.containerStores[store.Func] = append(ri.containerStores[store.Func], store)
		}
	}
	for _, result := range []reflectResultParam{
		// errors keeps wrapped errors in unexported wrapper structs, so
		// reflecting on a recovered error reaches the caller's values only
		// through these constructors and the single-value unwrapper.
		{Func: "errors.Join", Param: 0, Result: 0},
		{Func: "errors.Unwrap", Param: 0, Result: 0},
		{Func: "maps.Clone", Param: 0, Result: 0},
		{Func: "slices.Concat", Param: 0, Result: 0},
		{Func: "slices.Insert", Param: 0, Result: 0},
		{Func: "slices.Insert", Param: 2, Result: 0},
		{Func: "slices.Replace", Param: 0, Result: 0},
		{Func: "slices.Replace", Param: 3, Result: 0},
		// Iterator factories yield values from their container parameter, and
		// AppendSeq and Collect place yielded values into their result. The
		// standard-library packages declaring them do not depend on reflect,
		// so these transfers are seeded beside the container helpers.
		{Func: "slices.Values", Param: 0, Result: 0},
		{Func: "slices.All", Param: 0, Result: 0},
		{Func: "slices.Backward", Param: 0, Result: 0},
		{Func: "maps.Keys", Param: 0, Result: 0},
		{Func: "maps.Values", Param: 0, Result: 0},
		{Func: "maps.All", Param: 0, Result: 0},
		{Func: "slices.AppendSeq", Param: 0, Result: 0},
		{Func: "slices.AppendSeq", Param: 1, Result: 0},
		{Func: "slices.Collect", Param: 0, Result: 0},
	} {
		if !slices.Contains(ri.resultParams[result.Func], result) {
			ri.resultParams[result.Func] = append(ri.resultParams[result.Func], result)
		}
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
	names := make(map[types.Type]string)
	// A locally built container passed whole into a seeded container store
	// carries the names of the values the function stored in it.
	localContainers := make(map[ssa.Value]string)
	for first := true; ; first = false {
		before := len(ri.result.ReflectContainerStores)
		// The visitor sees a function's instructions together. Resolve its
		// summary key once, even when it contains many stores.
		var last *ssa.Function
		var name string
		var returned []returnedClosure
		scanPackageInstrs(ssaPkg, func(fun *ssa.Function, inst ssa.Instruction) {
			// Only forwarding calls depend on earlier sends and stores.
			if _, call := inst.(ssa.CallInstruction); !first && !call {
				return
			}
			if fun != last {
				last, name = fun, declaredFuncName(fun)
				clear(localContainers)
				returned = ri.returnedClosures[fun]
			}
			if fun.Signature.Params().Len() == 0 && fun.Signature.Recv() == nil {
				return
			}
			if name == "" && fun.Parent() == nil {
				return
			}
			// A named function's stores are keyed by its own name; a returned
			// closure's stores are keyed by the factory that returns it, with
			// the container position relative to the factory call.
			addStore := func(container int, recv bool, owner *ssa.Function, store reflectContainerStore) {
				if len(returned) == 0 {
					store.Func = name
					ri.addContainerStore(store)
					return
				}
				if owner != fun.Parent() {
					return
				}
				for _, closure := range returned {
					store.Func = closure.Func
					store.Result = closure.Result
					store.Closure = true
					ri.addContainerStore(store)
				}
			}
			switch inst := inst.(type) {
			case *ssa.Store:
				if (name == "" && len(returned) == 0) || !hasInterfaceData(inst.Val.Type()) {
					return
				}
				params := ri.paramSources(fun, inst.Val)
				// A value the callee constructs itself has no parameter
				// source at the caller, so the summary carries the names
				// recorded where its type is declared. A composite that
				// also carries a parameter has both facts.
				if container, recv, pos, ok := ri.pointerFieldParamSource(fun, inst.Addr); ok && name != "" {
					if data := ri.concreteValueNames(inst.Val, names); data != "" {
						ri.addContainerStore(reflectContainerStore{
							Func: name, Param: -1, Container: container, Recv: recv,
							Type: pos.typ, Field: pos.field, Names: data,
						})
					}
					for _, param := range params {
						ri.addContainerStore(reflectContainerStore{
							Func: name, Param: param, Container: container, Recv: recv,
							Type: pos.typ, Field: pos.field,
						})
					}
					return
				}
				if container, recv, owner, ok := ri.containerParamSource(fun, inst.Addr); ok {
					if data := ri.concreteValueNames(inst.Val, names); data != "" {
						addStore(container, recv, owner, reflectContainerStore{
							Param: -1, Container: container, Recv: recv, Names: data,
						})
					}
				}
				if len(params) == 0 {
					return
				}
				if field, ok := fieldPositionOfAddr(inst.Addr); ok && name != "" {
					for _, param := range params {
						ri.addParamStore(reflectParamStore{
							Func: name, Param: param, Type: field.typ, Field: field.field,
						})
					}
					return
				}
				if global := globalOfAddr(inst.Addr); global != nil && name != "" {
					for _, param := range params {
						ri.addParamStore(reflectParamStore{
							Func: name, Param: param, Field: -1, Global: globalPositionName(global),
						})
					}
					return
				}
				if container, recv, owner, ok := ri.containerParamSource(fun, inst.Addr); ok {
					for _, param := range params {
						addStore(container, recv, owner, reflectContainerStore{
							Param: param, Container: container, Recv: recv,
						})
					}
				}
			case *ssa.MapUpdate:
				if name == "" && len(returned) == 0 {
					return
				}
				global := globalOfAddr(inst.Map)
				if global != nil && name != "" {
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
					return
				}
				container, recv, owner, ok := ri.containerParamSource(fun, inst.Map)
				if !ok {
					return
				}
				for _, value := range []ssa.Value{inst.Value, inst.Key} {
					if !hasInterfaceData(value.Type()) {
						continue
					}
					if data := ri.concreteValueNames(value, names); data != "" {
						addStore(container, recv, owner, reflectContainerStore{
							Param: -1, Container: container, Recv: recv, Names: data,
						})
					}
					for _, param := range ri.paramSources(fun, value) {
						addStore(container, recv, owner, reflectContainerStore{
							Param: param, Container: container, Recv: recv,
						})
					}
				}
			case *ssa.Return:
				for i, result := range inst.Results {
					_, isFunc := result.Type().Underlying().(*types.Signature)
					if !hasInterfaceData(result.Type()) && !isFunc {
						continue
					}
					for _, param := range ri.paramSources(fun, result) {
						if name == "" {
							ri.addLocalResultParam(fun, reflectResultParam{Param: param, Result: i})
							continue
						}
						ri.addResultParam(reflectResultParam{Func: name, Param: param, Result: i})
					}
				}
			case *ssa.Send, *ssa.Select:
				if name == "" && len(returned) == 0 {
					return
				}
				channelSendStates(inst, func(ch, value ssa.Value) {
					if !hasInterfaceData(value.Type()) {
						return
					}
					params := ri.paramSources(fun, value)
					if len(params) == 0 {
						return
					}
					chanParam, recv, owner, ok := ri.containerParamSource(fun, ch)
					if ok {
						for _, param := range params {
							addStore(chanParam, recv, owner, reflectContainerStore{
								Param: param, Container: chanParam, Recv: recv, Channel: true,
							})
						}
						return
					}
					if global := globalOfAddr(ch); global != nil && name != "" {
						for _, param := range params {
							ri.addParamStore(reflectParamStore{
								Func: name, Param: param, Field: -1, Global: globalPositionName(global),
							})
						}
					}
				})
			case ssa.CallInstruction:
				if name == "" && len(returned) == 0 {
					return
				}
				call := inst.Common()
				// The copy builtin writes the source slice's elements into
				// the destination container, which can be a parameter. Callers
				// handing over the values through the source parameter then
				// only become visible through that summary.
				if builtin, ok := call.Value.(*ssa.Builtin); ok && builtin.Name() == "copy" {
					if args := call.Args; len(args) >= 2 {
						if global := globalOfAddr(args[0]); global != nil && name != "" {
							for _, param := range ri.paramSources(fun, args[1]) {
								ri.addParamStore(reflectParamStore{
									Func: name, Param: param, Field: -1, Global: globalPositionName(global),
								})
							}
						} else if container, recv, owner, ok := ri.containerParamSource(fun, args[0]); ok {
							for _, param := range ri.paramSources(fun, args[1]) {
								addStore(container, recv, owner, reflectContainerStore{
									Param: param, Container: container, Recv: recv,
								})
							}
						}
					}
					return
				}
				calleeName := staticCallName(call)
				if calleeName == "" {
					return
				}
				for _, store := range ri.containerStores[calleeName] {
					if store.Closure {
						continue
					}
					containerPos := callArgPos(call, store.Container, store.Recv)
					if containerPos < 0 {
						continue
					}
					containerArg := call.Args[containerPos]
					container, recv, owner, ok := ri.containerParamSource(fun, containerArg)
					if store.Param < 0 {
						if !ok {
							continue
						}
						addStore(container, recv, owner, reflectContainerStore{
							Param: -1, Container: container, Recv: recv, Channel: store.Channel, Names: store.Names,
						})
						continue
					}
					valPos := callArgPos(call, store.Param, false)
					if valPos < 0 {
						continue
					}
					valArg := call.Args[valPos]
					if !ok {
						if data := ri.concreteValueNames(valArg, names); data != "" {
							localContainers[containerArg] += data
						}
						continue
					}
					if data := ri.concreteValueNames(valArg, names); data != "" {
						addStore(container, recv, owner, reflectContainerStore{
							Param: -1, Container: container, Recv: recv, Channel: store.Channel, Names: data,
						})
					}
					if data := localContainers[valArg]; data != "" {
						addStore(container, recv, owner, reflectContainerStore{
							Param: -1, Container: container, Recv: recv, Channel: store.Channel, Names: data,
						})
					}
					for _, param := range ri.paramSources(fun, valArg) {
						addStore(container, recv, owner, reflectContainerStore{
							Param: param, Container: container, Recv: recv, Channel: store.Channel,
						})
					}
				}
			}
		})
		ri.resolveInterfaceContainerStores(ssaPkg)
		if len(ri.result.ReflectContainerStores) == before {
			return
		}
	}
}

// resolveInterfaceContainerStores copies a concrete method's container store
// summary to the interface method it implements, and composes those summaries
// through the cached forwarding edges. A helper in another package invokes the
// interface method, so its own summary has to show which parameter reaches the
// container the caller passed.
func (ri *reflectInspector) resolveInterfaceContainerStores(ssaPkg *ssa.Package) {
	if ri.pkg == nil {
		return
	}
	var methods []*types.Func
	seen := make(map[*types.Func]bool)
	for _, membName := range slices.Sorted(maps.Keys(ssaPkg.Members)) {
		typ, ok := ssaPkg.Members[membName].(*ssa.Type)
		if !ok {
			continue
		}
		for _, t := range []types.Type{typ.Type(), types.NewPointer(typ.Type())} {
			for selection := range ssaPkg.Prog.MethodSets.MethodSet(t).Methods() {
				obj := selection.Obj().(*types.Func)
				if !seen[obj] {
					seen[obj] = true
					methods = append(methods, obj)
				}
			}
		}
	}
	for _, method := range methods {
		name, _ := stripTypeArgs(reflectFuncName(method))
		stores := append([]reflectContainerStore(nil), ri.containerStores[name]...)
		if len(stores) == 0 {
			continue
		}
		recv := method.Signature().Recv().Type()
		for _, p := range append([]*types.Package{ri.pkg}, ri.pkg.Imports()...) {
			for iface, im := range interfaceMethods(p) {
				if im.Name() != method.Name() || !types.Implements(recv, iface) {
					continue
				}
				ifaceName, _ := stripTypeArgs(reflectFuncName(im))
				for _, store := range stores {
					store.Func = ifaceName
					ri.addContainerStore(store)
				}
			}
		}
	}
	// Only edges forwarding the relevant callee position can contribute
	// to a store. Index them once across all propagation rounds.
	edges := make(map[reflectParam][]reflectCallEdge)
	for _, edge := range ri.result.ReflectCallEdges {
		key := reflectParam{edge.Callee, edge.CalleeParam}
		edges[key] = append(edges[key], edge)
	}
	for changed := true; changed; {
		changed = false
		var stores []reflectContainerStore
		for _, list := range ri.containerStores {
			stores = append(stores, list...)
		}
		for _, store := range stores {
			if store.Recv || store.Closure || store.Type != "" {
				continue
			}
			for _, containerEdge := range edges[reflectParam{store.Func, store.Container}] {
				for _, paramEdge := range edges[reflectParam{store.Func, store.Param}] {
					if paramEdge.Caller != containerEdge.Caller {
						continue
					}
					derived := reflectContainerStore{
						Func:      paramEdge.Caller,
						Param:     paramEdge.CallerParam,
						Container: containerEdge.CallerParam,
						Channel:   store.Channel,
					}
					before := len(ri.result.ReflectContainerStores)
					ri.addContainerStore(derived)
					if len(ri.result.ReflectContainerStores) > before {
						changed = true
					}
				}
			}
		}
	}
}

// addSummary seeds seen from the merged dependencies on first use. Only new
// facts need to be added to the indexes used by this package's callers.
func addSummary[T comparable](seen *map[T]bool, facts *[]T, fact T) bool {
	if *seen == nil {
		*seen = make(map[T]bool, len(*facts))
		for _, existing := range *facts {
			(*seen)[existing] = true
		}
	}
	if (*seen)[fact] {
		return false
	}
	(*seen)[fact] = true
	*facts = append(*facts, fact)
	return true
}

func (ri *reflectInspector) addParamStore(store reflectParamStore) {
	if !addSummary(&ri.seenParamStores, &ri.result.ReflectParamStores, store) {
		return
	}
	// The summary belongs to this package's own function, so the indexes built
	// from the dependency caches do not contain it yet.
	if store.Global != "" {
		if ri.globalParamStores != nil {
			ri.globalParamStores[store.Global] = append(ri.globalParamStores[store.Global], store)
		}
	} else if ri.fieldParamStores != nil {
		key := fieldPosition{typ: store.Type, field: store.Field}
		ri.fieldParamStores[key] = append(ri.fieldParamStores[key], store)
	}
}

func (ri *reflectInspector) addResultParam(result reflectResultParam) {
	if !addSummary(&ri.seenResultParams, &ri.result.ReflectResultParams, result) {
		return
	}
	// Same-package call sites resolve their callee by name, and this summary is
	// not in the dependency-cache index the package started from.
	if ri.resultParams != nil {
		ri.resultParams[result.Func] = append(ri.resultParams[result.Func], result)
	}
}

// addLocalResultParam records a returned-parameter summary for a function
// literal. Only this package can call it, so the summary never enters the
// package cache and is keyed by the function value itself.
func (ri *reflectInspector) addLocalResultParam(fun *ssa.Function, result reflectResultParam) {
	if ri.localResultParams == nil {
		ri.localResultParams = make(map[*ssa.Function][]reflectResultParam)
	}
	for _, existing := range ri.localResultParams[fun] {
		if existing == result {
			return
		}
	}
	ri.localResultParams[fun] = append(ri.localResultParams[fun], result)
}

func (ri *reflectInspector) addContainerStore(store reflectContainerStore) {
	if !addSummary(&ri.seenContainerStores, &ri.result.ReflectContainerStores, store) {
		return
	}
	if ri.containerStores != nil {
		ri.containerStores[store.Func] = append(ri.containerStores[store.Func], store)
	}
}

// localChannel reports whether a freshly made channel is only used for
// sends and receives here. A reflected receive already follows its sends
// through recordChannelSends. No other package can observe this channel.
func localChannel(ch ssa.Value) bool {
	c, ok := ch.(*ssa.MakeChan)
	if !ok {
		return false
	}
	for _, ref := range *c.Referrers() {
		switch use := ref.(type) {
		case *ssa.Send:
			if use.Chan != c {
				return false
			}
		case *ssa.Select:
			// A channel used by one case may also escape as another
			// case's payload. Inspect all cases before treating it as local.
			for _, state := range use.States {
				if state.Send == c {
					return false
				}
			}
		case *ssa.UnOp:
			if use.Op != token.ARROW {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// pointerFieldParamSource reports when addr is the pointer value loaded from a
// pointer field of a named struct supplied through a parameter or receiver, so
// a store through addr writes into the pointee the caller passed in that field.
func (ri *reflectInspector) pointerFieldParamSource(fun *ssa.Function, addr ssa.Value) (param int, recv bool, pos fieldPosition, ok bool) {
	load, ok := addr.(*ssa.UnOp)
	if !ok || load.Op != token.MUL {
		return 0, false, fieldPosition{}, false
	}
	field, ok := load.X.(*ssa.FieldAddr)
	if !ok {
		return 0, false, fieldPosition{}, false
	}
	typ := types.Unalias(field.X.Type())
	if pointer, ok := typ.Underlying().(*types.Pointer); ok {
		typ = pointer.Elem()
	}
	named, ok := types.Unalias(typ).(*types.Named)
	if !ok {
		return 0, false, fieldPosition{}, false
	}
	param, recv, owner, ok := ri.containerParamSource(fun, field.X)
	ok = ok && owner == fun
	if !ok {
		return 0, false, fieldPosition{}, false
	}
	return param, recv, fieldPosition{typ: channelContainerName(named), field: field.Field}, true
}

// containerParamSource traces a channel or other container back to the
// parameter or receiver through which the caller supplied it. A closure
// reading a captured container through a free variable resolves the binding at
// its construction site, so the reported position can belong to the enclosing
// function, which returns the closure. owner names the function the parameter
// belongs to.
func (ri *reflectInspector) containerParamSource(fun *ssa.Function, container ssa.Value) (param int, recv bool, owner *ssa.Function, ok bool) {
	type slot struct {
		fn *ssa.Function
		v  ssa.Value
	}
	seen := make(map[slot]bool)
	var trace func(*ssa.Function, ssa.Value) (int, bool, *ssa.Function, bool)
	trace = func(fn *ssa.Function, v ssa.Value) (int, bool, *ssa.Function, bool) {
		if v == nil || seen[slot{fn, v}] {
			return 0, false, nil, false
		}
		seen[slot{fn, v}] = true
		offset := len(fn.Params) - fn.Signature.Params().Len()
		switch v := v.(type) {
		case *ssa.Parameter:
			if v.Parent() != fn {
				return 0, false, nil, false
			}
			idx := slices.Index(fn.Params, v)
			if idx < 0 {
				return 0, false, nil, false
			}
			decl := idx - offset
			if decl >= 0 {
				return decl, false, fn, true
			}
			if idx == 0 && fn.Signature.Recv() != nil {
				return -1, true, fn, true
			}
		case *ssa.FreeVar:
			// The closure reads what its construction site bound into the
			// free variable, which can be a parameter of the enclosing
			// function.
			parent := fn.Parent()
			if parent == nil {
				return 0, false, nil, false
			}
			for i, freeVar := range fn.FreeVars {
				if freeVar != v {
					continue
				}
				for _, bindings := range ri.closureBindings[fn] {
					if i < len(bindings) {
						if param, recv, owner, ok := trace(parent, bindings[i]); ok {
							return param, recv, owner, true
						}
					}
				}
				break
			}
		case *ssa.UnOp:
			if v.Op == token.MUL {
				return trace(fn, v.X)
			}
		case *ssa.FieldAddr:
			return trace(fn, v.X)
		case *ssa.IndexAddr:
			return trace(fn, v.X)
		case *ssa.Lookup:
			return trace(fn, v.X)
		case *ssa.Slice:
			return trace(fn, v.X)
		case *ssa.ChangeType:
			return trace(fn, v.X)
		case *ssa.ChangeInterface:
			return trace(fn, v.X)
		case *ssa.Convert:
			return trace(fn, v.X)
		case *ssa.Alloc:
			// A value receiver is copied into a local allocation before its
			// field is addressed.
			if refs := v.Referrers(); refs != nil {
				for _, ref := range *refs {
					if store, ok := ref.(*ssa.Store); ok && store.Addr == v {
						if param, recv, owner, ok := trace(fn, store.Val); ok {
							return param, recv, owner, true
						}
					}
				}
			}
		}
		return 0, false, nil, false
	}
	return trace(fun, container)
}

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
		case *ssa.Convert:
			walk(value.X)
		case *ssa.Slice:
			walk(value.X)
			// Elements stored through an index of the slice are part of the
			// value, even when slicing the backing array built a new value.
			if refs := value.Referrers(); refs != nil {
				for _, ref := range *refs {
					if addr, ok := ref.(*ssa.IndexAddr); ok && addr.X == value {
						walk(addr)
					}
				}
			}
		case *ssa.SliceToArrayPointer:
			// The converted pointer reads the elements of the slice.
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
				return
			}
			// A recorded result summary says the result carries values from
			// those parameters, as slices.Insert returns its slice.
			if name := staticCallName(&value.Call); name != "" {
				for _, returned := range ri.resultParams[name] {
					if returned.Result != 0 {
						continue
					}
					if argPos := callArgPos(&value.Call, returned.Param, false); argPos >= 0 {
						walk(value.Call.Args[argPos])
					}
				}
				// fmt.Errorf's unexported wrapper carries the arguments a %w
				// verb formatted, and fmt is skipped by reflection analysis.
				if name == "fmt.Errorf" && fmtErrorWraps(&value.Call) {
					if argPos := callArgPos(&value.Call, 1, false); argPos >= 0 {
						walk(value.Call.Args[argPos])
					}
				}
			} else if value.Call.StaticCallee() == nil && !value.Call.IsInvoke() {
				// A function value call has no callee summary to consult.
				// An argument with the same interface-carrying type could be
				// what the callee returns, as an identity function does.
				for _, arg := range dynamicReturnedArgs(&value.Call, 0) {
					walk(arg)
				}
			}
		case *ssa.Extract:
			// Range keys and values, and comma-ok results, arrive as extracts
			// of an iterator or a lookup which names the container.
			switch tuple := value.Tuple.(type) {
			case *ssa.Next:
				if !tuple.IsString {
					walk(tuple.Iter)
				}
			case *ssa.Lookup:
				if value.Index == 0 {
					walk(tuple)
				}
			case *ssa.UnOp:
				if value.Index == 0 {
					walk(tuple)
				}
			case *ssa.TypeAssert:
				if value.Index == 0 {
					walk(tuple)
				}
			}
		case *ssa.Next:
			// Keys and values read by a range over a map belong to the map.
			if !value.IsString {
				walk(value.Iter)
			}
		case *ssa.Range:
			// The iterator reads the map its range instruction was given.
			walk(value.X)
		case *ssa.Lookup:
			// A lookup reads an element of the container it indexes.
			walk(value.X)
		case *ssa.Index:
			// An element of an array value a parameter supplied belongs to
			// the caller's argument, as one read through an address does.
			walk(value.X)
		case *ssa.IndexAddr:
			// An element read from a container a parameter supplied comes
			// from the caller's argument, and a store through the address
			// writes into the container the address was derived from, as
			// for a slice parameter.
			walk(value.X)
			if refs := value.Referrers(); refs != nil {
				for _, ref := range *refs {
					if store, ok := ref.(*ssa.Store); ok {
						walk(store.Val)
					}
				}
			}
		case *ssa.MakeMap:
			// The entries of a map a function returns hold the values its
			// updates stored, including a key of interface type.
			if refs := value.Referrers(); refs != nil {
				for _, ref := range *refs {
					if update, ok := ref.(*ssa.MapUpdate); ok && update.Map == value {
						walk(update.Value)
						walk(update.Key)
					}
				}
			}
		case *ssa.MakeSlice:
			// A freshly made slice a function returns writes its elements
			// through addresses derived from it.
			if refs := value.Referrers(); refs != nil {
				for _, ref := range *refs {
					if addr, ok := ref.(*ssa.IndexAddr); ok && addr.X == value {
						walk(addr)
					}
				}
			}
		case *ssa.FieldAddr:
			// A returned struct literal is a local allocation whose fields are
			// written through field addresses, including unnamed struct types.
			if refs := value.Referrers(); refs != nil {
				for _, ref := range *refs {
					if store, ok := ref.(*ssa.Store); ok && store.Addr == value {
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
					case *ssa.FieldAddr:
						// A struct allocation stores its fields through field
						// addresses, so the field values are part of the value.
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
	argPos := callArgPos(call, param, false)
	if argPos < 0 {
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
	var summaries []reflectResultParam
	if name := staticCallName(call); name != "" {
		summaries = ri.resultParams[name]
	} else if callee := call.StaticCallee(); callee != nil {
		summaries = ri.localResultParams[callee]
		if summaries == nil {
			summaries = ri.localResultParams[ssaFuncOrigin(callee)]
		}
	}
	for _, returned := range summaries {
		if returned.Result != result {
			continue
		}
		ri.markCallArgument(fun, call, returned.Param, visited)
	}
	if result == 0 && staticCallName(call) == "fmt.Errorf" && fmtErrorWraps(call) {
		ri.markCallArgument(fun, call, 1, visited)
	}
	if len(summaries) > 0 {
		return
	}
	// A call through a function value has no resolved callee, so its
	// parameter-return summaries are invisible here. Any argument with the
	// result's interface-carrying type could be the value it returns, as an
	// identity function does.
	for _, arg := range dynamicReturnedArgs(call, result) {
		if param := ri.recordArgReflected(fun, arg, visited); param != nil {
			ri.markReflectedParam(param.Parent(), param)
		}
	}
}

func dynamicReturnedArgs(call *ssa.CallCommon, result int) []ssa.Value {
	if call.StaticCallee() != nil || call.IsInvoke() {
		return nil
	}
	sig := call.Signature()
	if sig == nil || result < 0 || result >= sig.Results().Len() {
		return nil
	}
	resultType := sig.Results().At(result).Type()
	if !hasInterfaceData(resultType) {
		return nil
	}
	var args []ssa.Value
	for _, arg := range call.Args {
		if types.Identical(arg.Type(), resultType) {
			args = append(args, arg)
		}
	}
	return args
}

// recordIteratorArgumentReflected marks the source of a value that reaches
// reflection through Collect or AppendSeq. A closure factory's callback facts
// name the factory parameters its yielded values derive from, and a local
// function literal records its constructed yielded names directly.
func (ri *reflectInspector) recordIteratorArgumentReflected(fun *ssa.Function, val ssa.Value, visited map[ssa.Value]bool) {
	for {
		switch x := val.(type) {
		case *ssa.ChangeType:
			val = x.X
			continue
		case *ssa.MakeInterface:
			val = x.X
			continue
		}
		break
	}
	if closure, ok := val.(*ssa.MakeClosure); ok {
		if fn, ok := closure.Fn.(*ssa.Function); ok {
			ri.recordLocalIteratorNames(fn)
		}
		return
	}
	if fn, ok := val.(*ssa.Function); ok {
		ri.recordLocalIteratorNames(fn)
		return
	}
	ri.recordArgReflected(fun, val, visited)
}

func (ri *reflectInspector) recordLocalIteratorNames(fn *ssa.Function) {
	for _, fact := range ri.localCallbacks[fn] {
		if fact.Param < 0 {
			ri.recordNamePairs(fact.Names)
		}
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
	case *ssa.Convert:
		return globalOfAddr(addr.X)
	case *ssa.Slice:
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
	pos := reflectParamPosition(fun, param)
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
			ri.addLocalReflectParams(fun, positions)
		} else {
			ri.addNamedReflectParams(reflectAPIFact, name, positions)
		}
	}
	clear(ri.reflectedParams)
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

func (ri *reflectInspector) seedReflectInternals() {
	// Some packages reach into reflect internals, like go-spew.
	// It's not particularly right of them to do that,
	// and it's entirely unsupported, but try to accomodate for now.
	// At least it's enough to leave the rtype and Value types intact.
	if ri.pkg.Path() == "reflect" {
		scope := ri.pkg.Scope()
		ri.recursivelyRecordUsedForReflect(scope.Lookup("rtype").Type())
		ri.recursivelyRecordUsedForReflect(scope.Lookup("Value").Type())
	}
}

func reflectAnalysisSteps(ssaPkg *ssa.Package, function func(*ssa.Function), iface func(*types.Func)) {
	var walk func(*ssa.Function)
	walk = func(fun *ssa.Function) {
		for _, anon := range fun.AnonFuncs {
			walk(anon)
		}
		function(fun)
	}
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
						walk(m)
					} else {
						iface(obj)
					}
				}
			}

		case *ssa.Function:
			// these not only include top level functions, but also synthetic
			// functions like the initialization of global variables

			walk(x)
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
		ri.addNamedReflectParams(reflectAPIFact, methodName, reflectParams)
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
				ri.addNamedReflectParams(reflectAPIFact, reflectFuncName(im), params)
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
	if fn, ok := value.(*ssa.Function); ok {
		return []*ssa.Function{fn}
	}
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
		pos := reflectParamPosition(fun, param)
		if pos < 0 {
			continue
		}
		edge := reflectCallEdge{Caller: caller, CallerParam: pos, Callee: callee, CalleeParam: i}
		addSummary(&ri.seenEdges, &ri.result.ReflectCallEdges, edge)
	}
}

// reflectTypeForFunc is the standard library function whose result exposes the
// reflection information of its type argument. Unlike reflect.TypeOf it has no
// value whose static type could be recorded instead.
const reflectTypeForFunc = "reflect.TypeFor"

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
		ri.addNamedReflectParams(reflectTypeParamFact, name, positions)
		if flagDebug {
			log.Printf("reflect: %s reflects type parameters of %s: %v", fun, name, positions)
		}
	}
}

// The operands are fixed, but which type parameters are reflected can
// change on each pass through the package.
type instantiatedValue struct {
	fun   *ssa.Function
	name  string
	targs []types.Type
}

// recordTypeParams records the types one call or value substitutes for the
// reflected type parameters of the named generic function.
func (ri *reflectInspector) recordTypeParams(fun *ssa.Function, name string, targs []types.Type) {
	positions := ri.result.ReflectTypeParams[name]
	if len(positions) == 0 {
		return
	}
	for _, pos := range slices.Sorted(maps.Keys(positions)) {
		if pos < 0 || pos >= len(targs) {
			continue
		}
		ri.recordReflectType(fun, targs[pos])
	}
}

// instantiatedFuncTypeArgs returns the name a function is recorded under in
// [pkgCache.ReflectTypeParams] together with the type arguments it substitutes,
// or an empty name when fn is neither a generic instantiation nor a synthetic
// wrapper of a generic method.
//
// A method value or method expression reaches SSA as a $bound or $thunk
// wrapper, which is not an instance itself: its Object is the method it wraps,
// whose receiver carries the receiver's type arguments, while its own type
// arguments are the method's. Receiver arguments precede the method's own, the
// same order in which the receiver's type parameters precede the method's in
// [ssa.Function.TypeParams].
func instantiatedFuncTypeArgs(fn *ssa.Function) (string, []types.Type) {
	if origin := fn.Origin(); origin != nil {
		obj, ok := origin.Object().(*types.Func)
		if !ok || obj == nil {
			return "", nil
		}
		tparams := origin.TypeParams()
		targs := fn.TypeArgs()
		if tparams == nil || tparams.Len() == 0 || tparams.Len() != len(targs) {
			return "", nil
		}
		name, _ := stripTypeArgs(reflectFuncName(obj))
		return name, targs
	}
	if fn.Synthetic == "" {
		return "", nil
	}
	obj, ok := fn.Object().(*types.Func)
	if !ok || obj == nil {
		return "", nil
	}
	origin := obj.Origin()
	if origin == nil {
		origin = obj
	}
	targs := append(receiverTypeArgs(obj), fn.TypeArgs()...)
	if len(targs) == 0 {
		return "", nil
	}
	name, _ := stripTypeArgs(reflectFuncName(origin))
	return name, targs
}

// receiverTypeArgs returns the type arguments a method's receiver type is
// instantiated with, or nil for a receiver which is not generic.
func receiverTypeArgs(obj *types.Func) []types.Type {
	sig := obj.Signature()
	if sig == nil || sig.Recv() == nil {
		return nil
	}
	recv := sig.Recv().Type()
	if ptr, ok := recv.(*types.Pointer); ok {
		recv = ptr.Elem()
	}
	named, ok := recv.(*types.Named)
	if !ok || named.TypeArgs() == nil {
		return nil
	}
	targs := named.TypeArgs()
	args := make([]types.Type, 0, targs.Len())
	for i := range targs.Len() {
		args = append(args, targs.At(i))
	}
	return args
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
	if _, ok := val.Type().Underlying().(*types.Chan); ok {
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
	case *ssa.Index:
		// Indexing an array value held in a register, as a range over an
		// array or an array parameter does, yields an element of that
		// array. Follow the array so the values stored into its elements
		// are part of what reflection sees.
		return ri.recordArgReflected(fun, val.X, visited)
	case *ssa.IndexAddr:
		for _, ref := range *val.Referrers() {
			switch ref := ref.(type) {
			case *ssa.Store:
				if param := ri.recordArgReflected(fun, ref.Val, visited); param != nil {
					ri.markReflectedParam(param.Parent(), param)
				}
			case *ssa.Convert:
				// An address converted through unsafe.Pointer still points
				// at the same element, so follow stores through the result.
				ri.recordArgReflected(fun, ref, visited)
			}
		}
		return ri.recordArgReflected(fun, val.X, visited)
	case *ssa.Slice:
		// Slicing a backing array or another slice keeps the same elements,
		// and their addresses are derived from this value, so the values
		// stored through its index are part of what reflection sees.
		ri.recordReferrersReflected(fun, val, visited)
		return ri.recordArgReflected(fun, val.X, visited)
	case *ssa.SliceToArrayPointer:
		// Converting a slice to a pointer to its backing array keeps the
		// same elements, and their addresses are derived from the pointer,
		// so a value stored through it is part of what reflection sees.
		ri.recordReferrersReflected(fun, val, visited)
		return ri.recordArgReflected(fun, val.X, visited)
	case *ssa.Call:
		// A container whose body belongs to another package keeps the
		// interface values it was given, and whoever reflects on one of them
		// reads back the concrete type that was boxed at a call site here.
		// A sync.Map is the canonical case: Store and Load are both calls on
		// the same receiver, and only this package sees what went in.
		recv := callReceiver(&val.Call)
		ri.recordContainerStores(fun, recv, visited)
		ri.recordContainerStoreCalls(fun, recv, visited)
		// A call result can itself be a container whose fields and elements
		// this package fills, such as a slice, map or ring returned by a
		// constructor. Walk its referrers as for a locally allocated
		// container so those stores are part of what reflection sees.
		ri.recordReferrersReflected(fun, val, visited)
		// For a tuple, the Extract below selects the reflected result.
		// Following result zero here would also mark an unrelated argument.
		if _, tuple := val.Type().(*types.Tuple); !tuple {
			ri.recordReturnedParam(fun, &val.Call, 0, visited)
		}
		// A factory returning a callback carries the yielded values from the
		// parameters its callback facts name. A value arriving through an
		// iter.Seq from Collect or AppendSeq is followed below to its source.
		if _, ok := val.Type().Underlying().(*types.Signature); ok {
			if name := staticCallName(&val.Call); name != "" {
				for _, fact := range ri.callbacks[callbackResult(name, 0)] {
					if fact.Param < 0 {
						continue
					}
					if argPos := callArgPos(&val.Call, fact.Param, false); argPos >= 0 {
						ri.recordArgReflected(fun, val.Call.Args[argPos], visited)
					}
				}
			}
		}
		if name := staticCallName(&val.Call); name == "slices.AppendSeq" || name == "slices.Collect" {
			param := 0
			if name == "slices.AppendSeq" {
				param = 1
			}
			if argPos := callArgPos(&val.Call, param, false); argPos >= 0 {
				ri.recordIteratorArgumentReflected(fun, val.Call.Args[argPos], visited)
			}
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
	case *ssa.Field:
		// A field read from a non-addressable struct value, such as an
		// element of a map or a composite literal, is a Field rather than
		// a FieldAddr. The concrete type behind an interface-typed field is
		// only reachable through the struct value the field was read from.
		return ri.recordArgReflected(fun, val.X, visited)

	case *ssa.Alloc:
		/* fmt.Printf("recording val %v \n", *val.Referrers()) */
		ri.recursivelyRecordUsedForReflect(val.Type())
		ri.recordReferrersReflected(fun, val, visited)
		ri.recordPointerFieldTargets(fun, val, visited)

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
	case *ssa.Convert:
		// Pointer conversions through unsafe.Pointer, and other conversions,
		// keep the storage or value the converted operand refers to, so a
		// store reached from the result is part of what reflection sees.
		ri.recordReferrersReflected(fun, val, visited)
		return ri.recordArgReflected(fun, val.X, visited)
	case *ssa.Lookup:
		// A map lookup returns the map's element type, so the concrete value
		// behind an interface element is only reachable through the map.
		return ri.recordArgReflected(fun, val.X, visited)
	case *ssa.TypeAssert:
		// The static result already names a concrete assertion's type.
		// Follow the operand only for dynamic types the result can hold.
		if hasInterfaceData(val.AssertedType) {
			return ri.recordArgReflected(fun, val.X, visited)
		}
	case *ssa.MakeMap:
		ri.recursivelyRecordUsedForReflect(val.Type())
		// The entries of a map are written by MapUpdate, which a reflected
		// lookup reads back as values of the element type; a key of interface
		// type carries a concrete type the same way.
		if refs := val.Referrers(); refs != nil {
			for _, ref := range *refs {
				if update, ok := ref.(*ssa.MapUpdate); ok && update.Map == val {
					for _, stored := range []ssa.Value{update.Value, update.Key} {
						if param := ri.recordArgReflected(fun, stored, visited); param != nil {
							ri.markReflectedParam(param.Parent(), param)
						}
					}
				}
			}
		}
		ri.recordContainerStoreCalls(fun, val, visited)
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
		// A callee can write its parameters into a container this package
		// passed, including a package-level variable, which has no referrers.
		ri.markGlobalContainerStoreCalls(fun, val, visited)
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
		switch tuple := val.Tuple.(type) {
		case *ssa.Lookup, *ssa.UnOp, *ssa.TypeAssert:
			// Only the value, never the comma-ok boolean, can carry the
			// dynamic type of the lookup, receive or assertion.
			if val.Index == 0 {
				return ri.recordArgReflected(fun, val.Tuple, visited)
			}
		case *ssa.Select:
			// A select returns the chosen case's index, whether a receive
			// succeeded, and then one value per receive case in the order of
			// the states. A send case carries no value, so the n-th received
			// value belongs to the n-th receive case's channel.
			if index := val.Index - 2; index >= 0 {
				for _, state := range tuple.States {
					if state.Dir != types.RecvOnly {
						continue
					}
					if index == 0 {
						return ri.recordArgReflected(fun, state.Chan, visited)
					}
					index--
				}
			}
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
		// A closure reads or writes a captured variable through a FreeVar,
		// which names no operand of its own. Follow the MakeClosure sites
		// which build this function, so a value reflected inside a closure is
		// traced back to the producer in the enclosing function. The binding
		// can be a heap cell holding an enclosing function's parameter; that
		// parameter's callers are the only place the boxed concrete type
		// exists, so mark it reflected even though it does not belong to this
		// function. The FreeVar is also the address the closure stores into,
		// so its own referrers hold the values another closure wrote into the
		// same cell.
		ri.recordReferrersReflected(fun, val, visited)
		for i, freeVar := range val.Parent().FreeVars {
			if freeVar != val {
				continue
			}
			for _, bindings := range ri.closureBindings[val.Parent()] {
				if i < len(bindings) {
					if param := ri.recordArgReflected(fun, bindings[i], visited); param != nil {
						ri.markReflectedParam(param.Parent(), param)
					}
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
// channel on are followed here. A send in another package is only visible
// through the summary that package recorded.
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
			case *ssa.Send, *ssa.Select:
				channelSendStates(ref, func(chanVal, value ssa.Value) {
					if chanVal != ch {
						return
					}
					// The value can be a parameter of this function, whose
					// callers then hand their own arguments to reflection.
					if param := ri.recordArgReflected(fun, value, visited); param != nil {
						ri.markReflectedParam(fun, param)
					}
				})
			case *ssa.MakeClosure:
				if closure, ok := ref.Fn.(*ssa.Function); ok {
					walkBound(closure, ref.Bindings, ch)
				}
			case *ssa.UnOp:
				// A load of a cell or a struct keeps the channel in the value
				// it produces, whether the loaded type is the channel itself
				// or a container holding it.
				if ref.Op == token.MUL {
					walk(fun, ref)
				}
			case *ssa.ChangeType:
				// Passing the channel where only one direction is allowed
				// converts it, and the send uses the converted value.
				if _, ok := ref.Type().Underlying().(*types.Chan); ok {
					walk(fun, ref)
				}
			case *ssa.Slice:
				// A slice of a backing array keeps the channel in its
				// elements, and the slice value is passed to the callee.
				walk(fun, ref)
			case *ssa.Store:
				// A captured variable lives in a cell, so the channel is
				// stored into it before a closure loads it again. A struct
				// field or a slice element keeps it in the same position at
				// every store, so the loads of that position read it back.
				// The container itself can be handed to another package's
				// function, which sends through it.
				if ref.Val == ch {
					if cell, ok := ref.Addr.(*ssa.Alloc); ok {
						walk(fun, cell)
					}
					switch addr := ref.Addr.(type) {
					case *ssa.FieldAddr:
						walk(fun, addr.X)
					case *ssa.IndexAddr:
						walk(fun, addr.X)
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
					walk(fun, ref.Map)
				}
			case ssa.CallInstruction:
				call := ref.Common()
				callee := call.StaticCallee()
				if callee == nil {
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
					ri.markContainerStoreArguments(fun, call, callResultValue(ref), ch, true, visited)
					continue
				}
				if callee.Blocks == nil {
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

// recordContainerStoreCalls marks the arguments passed to a callee which
// records that it writes one of them into a container the call receives. A
// reflected container can be the receiver a method call reads from, while the
// write happened at another call which took the same container as an argument.
func (ri *reflectInspector) recordContainerStoreCalls(fun *ssa.Function, container ssa.Value, visited map[ssa.Value]bool) {
	if container == nil {
		return
	}
	refs := container.Referrers()
	if refs == nil {
		return
	}
	for _, ref := range *refs {
		if call, ok := ref.(ssa.CallInstruction); ok {
			ri.markContainerStoreArguments(fun, call.Common(), callResultValue(call), container, false, visited)
		}
	}
}

// recordPointerFieldTargets marks the arguments a callee writes through a
// pointer field of a struct value which holds the reflected address.
func (ri *reflectInspector) recordPointerFieldTargets(fun *ssa.Function, val ssa.Value, visited map[ssa.Value]bool) {
	refs := val.Referrers()
	if refs == nil {
		return
	}
	for _, ref := range *refs {
		store, ok := ref.(*ssa.Store)
		if !ok || store.Val != val {
			continue
		}
		field, ok := store.Addr.(*ssa.FieldAddr)
		if !ok {
			continue
		}
		pos, ok := fieldPositionOfAddr(field)
		if !ok {
			continue
		}
		ri.markPointerFieldCallArguments(fun, field.X, pos, visited)
	}
}

// markPointerFieldCallArguments walks the uses of the struct value which holds
// a reflected address in one of its fields and marks the arguments of calls
// that write through that pointer field.
func (ri *reflectInspector) markPointerFieldCallArguments(fun *ssa.Function, holder ssa.Value, pos fieldPosition, visited map[ssa.Value]bool) {
	seen := make(map[ssa.Value]bool)
	queue := []ssa.Value{holder}
	for len(queue) > 0 {
		val := queue[0]
		queue = queue[1:]
		if val == nil || seen[val] {
			continue
		}
		seen[val] = true
		refs := val.Referrers()
		if refs == nil {
			continue
		}
		for _, ref := range *refs {
			switch ref := ref.(type) {
			case *ssa.UnOp:
				if ref.Op == token.MUL {
					queue = append(queue, ref)
				}
			case *ssa.ChangeType:
				queue = append(queue, ref)
			case *ssa.ChangeInterface:
				queue = append(queue, ref)
			case *ssa.Convert:
				queue = append(queue, ref)
			case *ssa.MakeInterface:
				queue = append(queue, ref)
			case *ssa.Phi:
				queue = append(queue, ref)
			case *ssa.Store:
				if ref.Val == val {
					if _, ok := ref.Addr.(*ssa.Alloc); ok {
						queue = append(queue, ref.Addr)
					} else if _, ok := ref.Addr.(*ssa.FreeVar); ok {
						queue = append(queue, ref.Addr)
					}
				}
			case ssa.CallInstruction:
				ri.markPointerFieldCall(fun, ref.Common(), val, pos, visited)
			}
		}
	}
}

// markPointerFieldCall marks the arguments of call whose callee writes through
// the pointer field pos of the struct value holder passes as its receiver or
// container parameter.
func (ri *reflectInspector) markPointerFieldCall(fun *ssa.Function, call *ssa.CallCommon, holder ssa.Value, pos fieldPosition, visited map[ssa.Value]bool) {
	name := staticCallName(call)
	if call.IsInvoke() && call.Method != nil {
		name, _ = stripTypeArgs(reflectFuncName(call.Method))
	}
	if name == "" {
		return
	}
	for _, store := range ri.containerStores[name] {
		if store.Type != pos.typ || store.Field != pos.field {
			continue
		}
		if !callPassesContainer(call, store.Container, store.Recv, holder) {
			continue
		}
		if store.Param < 0 {
			ri.recordNamePairs(store.Names)
			continue
		}
		ri.markCallArgument(fun, call, store.Param, visited)
	}
}

// callPassesContainer reports whether call supplies holder as the receiver or
// container parameter of a container store summary.
func callPassesContainer(call *ssa.CallCommon, container int, recv bool, holder ssa.Value) bool {
	if call.IsInvoke() && recv {
		return call.Value == holder
	}
	argPos := callArgPos(call, container, recv)
	return argPos >= 0 && call.Args[argPos] == holder
}

// callResultValue returns the value a call instruction produces, or nil for a
// deferred or go call, which has no result.
func callResultValue(inst ssa.CallInstruction) ssa.Value {
	if call, ok := inst.(*ssa.Call); ok {
		return call
	}
	return nil
}

// markContainerStoreArguments marks the arguments this package passes to a
// callee's value parameters when the callee stores them into a container
// reached from one of its other parameters or its receiver, and the walked
// value is that container at this call. result is the call instruction's own
// value, which lets a returned closure's store reach the calls invoking it.
func (ri *reflectInspector) markContainerStoreArguments(fun *ssa.Function, call *ssa.CallCommon, result, container ssa.Value, channel bool, visited map[ssa.Value]bool) {
	name := staticCallName(call)
	if name == "" {
		return
	}
	for _, store := range ri.containerStores[name] {
		if store.Channel != channel {
			continue
		}
		argPos := callArgPos(call, store.Container, store.Recv)
		if argPos < 0 || call.Args[argPos] != container {
			continue
		}
		if store.Closure {
			ri.markReturnedClosureStoreArguments(fun, result, store, visited)
			continue
		}
		if store.Param < 0 {
			ri.recordNamePairs(store.Names)
			continue
		}
		ri.markCallArgument(fun, call, store.Param, visited)
	}
	if !channel {
		ri.markReceiverClosureStoreArguments(fun, call, result, container, visited)
	}
}

// markReceiverClosureStoreArguments handles a constructor which stores the
// caller's reflected container into a field of the value it returns. A method
// invoked on that returned value can return a closure which stores its own
// argument into the receiver, and the constructor's field summary connects the
// two calls without knowing the field path of the closure summary.
func (ri *reflectInspector) markReceiverClosureStoreArguments(fun *ssa.Function, call *ssa.CallCommon, result ssa.Value, container ssa.Value, visited map[ssa.Value]bool) {
	if result == nil {
		return
	}
	name := staticCallName(call)
	sig := call.Signature()
	if name == "" || sig == nil {
		return
	}
	first := len(call.Args) - sig.Params().Len()
	if first < 0 {
		return
	}
	for argPos, arg := range call.Args[first:] {
		if arg != container {
			continue
		}
		stored := false
		for _, store := range ri.result.ReflectParamStores {
			if store.Func == name && store.Param == argPos && store.Global == "" {
				stored = true
				break
			}
		}
		if !stored {
			continue
		}
		for _, method := range methodCallsOn(result) {
			methodCall := method.Common()
			methodName := staticCallName(methodCall)
			if methodName == "" {
				continue
			}
			for _, store := range ri.containerStores[methodName] {
				if !store.Closure || !store.Recv {
					continue
				}
				ri.markReturnedClosureStoreArguments(fun, callResultValue(method), store, visited)
			}
		}
	}
}

// methodCallsOn collects calls whose receiver is the given value, following
// the conversions, φ-nodes and local cells it can travel through.
func methodCallsOn(value ssa.Value) []ssa.CallInstruction {
	seen := make(map[ssa.Value]bool)
	var calls []ssa.CallInstruction
	var walk func(ssa.Value)
	walk = func(v ssa.Value) {
		if v == nil || seen[v] {
			return
		}
		seen[v] = true
		refs := v.Referrers()
		if refs == nil {
			return
		}
		for _, ref := range *refs {
			switch ref := ref.(type) {
			case ssa.CallInstruction:
				call := ref.Common()
				sig := call.Signature()
				if sig == nil || sig.Recv() == nil || len(call.Args) == 0 {
					continue
				}
				if callReceiver(call) == v {
					calls = append(calls, ref)
				}
			case *ssa.ChangeType:
				walk(ref)
			case *ssa.ChangeInterface:
				walk(ref)
			case *ssa.Phi:
				walk(ref)
			case *ssa.UnOp:
				if ref.Op == token.MUL {
					walk(ref)
				}
			case *ssa.Store:
				if ref.Val == v {
					switch ref.Addr.(type) {
					case *ssa.Alloc, *ssa.FreeVar:
						walk(ref.Addr)
					}
				}
			}
		}
	}
	walk(value)
	return calls
}

// markReturnedClosureStoreArguments marks the arguments passed to invocations
// of a factory's returned closure when that closure stores its parameter into
// a container the caller supplied to the factory.
func (ri *reflectInspector) markReturnedClosureStoreArguments(fun *ssa.Function, result ssa.Value, store reflectContainerStore, visited map[ssa.Value]bool) {
	if result == nil {
		return
	}
	for _, invoke := range returnedClosureCalls(result, store.Result) {
		if store.Param < 0 {
			ri.recordNamePairs(store.Names)
			continue
		}
		ri.markCallArgument(fun, invoke, store.Param, visited)
	}
}

// returnedClosureCalls collects the calls which invoke the function value a
// factory call returns at result index. The value can travel through a tuple
// extract, conversions, φ-nodes, a local cell and a struct field before the
// call.
func returnedClosureCalls(result ssa.Value, index int) []*ssa.CallCommon {
	seen := make(map[ssa.Value]bool)
	var calls []*ssa.CallCommon
	var walk func(ssa.Value)
	walk = func(v ssa.Value) {
		if v == nil || seen[v] {
			return
		}
		seen[v] = true
		refs := v.Referrers()
		if refs == nil {
			return
		}
		for _, ref := range *refs {
			switch ref := ref.(type) {
			case *ssa.Extract:
				if ref.Tuple == v && ref.Index == index {
					walk(ref)
				}
			case ssa.CallInstruction:
				call := ref.Common()
				if call.Value == v && !call.IsInvoke() && call.StaticCallee() == nil {
					calls = append(calls, call)
				}
			case *ssa.ChangeType:
				walk(ref)
			case *ssa.ChangeInterface:
				walk(ref)
			case *ssa.Phi:
				walk(ref)
			case *ssa.UnOp:
				if ref.Op == token.MUL {
					walk(ref)
				}
			case *ssa.FieldAddr:
				walk(ref)
			case *ssa.Store:
				if ref.Val == v {
					switch ref.Addr.(type) {
					case *ssa.Alloc, *ssa.FreeVar, *ssa.FieldAddr:
						walk(ref.Addr)
					}
				}
			}
		}
	}
	if _, tuple := result.Type().(*types.Tuple); !tuple && index != 0 {
		return nil
	}
	walk(result)
	return calls
}

// markGlobalContainerStoreCalls marks the arguments this package passes to a
// callee which stores them into a container position holding a package-level
// variable, whose calls cannot be reached through referrers.
func (ri *reflectInspector) markGlobalContainerStoreCalls(fun *ssa.Function, global *ssa.Global, visited map[ssa.Value]bool) {
	for _, call := range ri.globalCalls[global] {
		name := staticCallName(call)
		if name == "" {
			continue
		}
		for _, store := range ri.containerStores[name] {
			if store.Channel || store.Closure {
				continue
			}
			argPos := callArgPos(call, store.Container, store.Recv)
			if argPos < 0 || globalOfAddr(call.Args[argPos]) != global {
				continue
			}
			ri.markCallArgument(fun, call, store.Param, visited)
		}
	}
}

// callArgPos returns the argument index for a receiver or declared parameter.
func callArgPos(call *ssa.CallCommon, param int, recv bool) int {
	sig := call.Signature()
	if sig == nil {
		return -1
	}
	var argPos int
	if recv {
		if sig.Recv() == nil || len(call.Args) == 0 {
			return -1
		}
		argPos = 0
	} else {
		if param < 0 || param >= sig.Params().Len() {
			return -1
		}
		argPos = len(call.Args) - sig.Params().Len() + param
	}
	if argPos < 0 || argPos >= len(call.Args) {
		return -1
	}
	return argPos
}

// fmtErrorWraps reports whether a fmt.Errorf call's format may wrap one of its
// arguments with %w. A non-constant format conservatively counts as wrapping;
// a constant format without %w returns an error which holds none of the
// arguments.
func fmtErrorWraps(call *ssa.CallCommon) bool {
	pos := callArgPos(call, 0, false)
	if pos < 0 {
		return false
	}
	format, ok := call.Args[pos].(*ssa.Const)
	if !ok || format.Value == nil || format.Value.Kind() != constant.String {
		return true
	}
	return wrapsErrorFormat(constant.StringVal(format.Value))
}

func wrapsErrorFormat(format string) bool {
	for {
		_, rest, found := strings.Cut(format, "%")
		if !found {
			return false
		}
		// Skip flags, width, precision and argument indexes. Consume one
		// verb so the second percent in %% cannot start another directive.
		rest = strings.TrimLeft(rest, "+-# 0.123456789*[]")
		if rest == "" {
			return false
		}
		if rest[0] == 'w' {
			return true
		}
		format = rest[1:]
	}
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
		case *ssa.FieldAddr, *ssa.IndexAddr, *ssa.Slice, *ssa.SliceToArrayPointer,
			*ssa.UnOp, *ssa.Phi, *ssa.ChangeType, *ssa.ChangeInterface,
			*ssa.MakeInterface, *ssa.Convert:
			ri.recordArgReflected(fun, ref.(ssa.Value), visited)
		case *ssa.MakeClosure:
			// A closure captures a cell as a FreeVar, so the stores and loads
			// the closure performs on the captured variable are referrers of
			// that FreeVar rather than of the cell. Follow the free variable
			// bound to this value to reach what the closure reads and writes.
			closure, ok := ref.Fn.(*ssa.Function)
			if !ok {
				continue
			}
			for i, binding := range ref.Bindings {
				if binding == val && i < len(closure.FreeVars) {
					ri.recordArgReflected(fun, closure.FreeVars[i], visited)
				}
			}
		case *ssa.MapUpdate:
			// A write through the map reaches the map value it was loaded
			// from, and the entry is part of what reflection on that map sees.
			if ref.Map == val {
				for _, stored := range []ssa.Value{ref.Value, ref.Key} {
					if param := ri.recordArgReflected(fun, stored, visited); param != nil {
						ri.markReflectedParam(param.Parent(), param)
					}
				}
			}
		case *ssa.Store:
			// Writing into the value writes part of what reflection can see.
			// The stored value's static type may be an interface while its
			// concrete type is what reflection exposes, as in a table of
			// any values. Storing the reflected value into a local cell puts
			// it where another closure loading that cell can reflect on it.
			if param := ri.recordArgReflected(fun, ref.Val, visited); param != nil {
				ri.markReflectedParam(param.Parent(), param)
			}
			if ref.Val == val {
				switch ref.Addr.(type) {
				case *ssa.Alloc, *ssa.FreeVar:
					ri.recordArgReflected(fun, ref.Addr, visited)
				}
			}
		case ssa.CallInstruction:
			// The copy builtin fills the destination slice from the source
			// slice, so reflection on the destination sees the values
			// stored into the source.
			if builtin, ok := ref.Common().Value.(*ssa.Builtin); ok && builtin.Name() == "copy" {
				if args := ref.Common().Args; len(args) >= 2 && args[0] == val {
					if param := ri.recordArgReflected(fun, args[1], visited); param != nil {
						ri.markReflectedParam(param.Parent(), param)
					}
				}
			}
			// A callee can write its parameters into the container this
			// value is passed to, and its summary names which ones.
			ri.markContainerStoreArguments(fun, ref.Common(), callResultValue(ref), val, false, visited)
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
	case *types.TypeParam:
		// A generic function declares its body once, and the instantiation
		// which substitutes the type parameter is unknown here, so a value
		// of a type parameter can hold interface data at its call sites.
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
// [obfuscatedFieldName], whose result is consistent across packages.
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
		// A struct field's obfuscated name is the name the declaration emits.
		// An embedded field is spelled after the type or alias it embeds, which
		// is that type's name unless it hides a method of its own name; a
		// struct-shape hash would name a field the compiled source never
		// declares.
		return obfuscatedFieldName(ri.lpkg, parent, v)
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

// recordPluginTypeNames records the declared types of a package compiled into
// a plugin. The host that loads the plugin reflects over values of these types
// without listing their package, so no reflection analysis in either build can
// discover them; every declared type and its fields, methods and nested types
// has to be recoverable from the plugin's own name table. Exported variables
// and functions contribute the types their signatures expose, which can belong
// to standard packages missing from the host's graph.
func (ri *reflectInspector) recordPluginTypeNames() {
	scope := ri.pkg.Scope()
	for _, name := range scope.Names() {
		obj := scope.Lookup(name)
		_, isType := obj.(*types.TypeName)
		if !isType && !obj.Exported() {
			continue
		}
		ri.recursivelyRecordUsedForReflect(obj.Type())
	}
}

// recordUsedForReflect records the objects whose names we cannot obfuscate due to reflection.
// We currently record named types and fields.
func (ri *reflectInspector) recordUsedForReflect(obj types.Object, parent *types.Struct) {
	obfName := ri.obfuscatedObjectName(obj, parent)
	if obfName == "" {
		return
	}
	ri.recordReflectName(obfName, obj.Name())
	if fn, ok := obj.(*types.Func); ok && fn.Signature().Recv() != nil && !fn.Exported() {
		ri.recordMethodPackageOrder(fn)
	}
	if flagDebug {
		log.Printf("reflect: preserving object %s as %q -> %q", obj, obfName, obj.Name())
	}
}

// Send the full method ID to the linker so prefix-related paths are sorted
// with the method name and separator included, just like types.Object.Id.
func (ri *reflectInspector) recordMethodPackageOrder(fn *types.Func) {
	pkg := fn.Pkg()
	if pkg == nil {
		return
	}
	lpkg := ri.lpkg
	if pkg != ri.pkg {
		var ok bool
		lpkg, ok = sharedCache.ListedPackages.get(pkg.Path())
		if !ok {
			if variantPath := ri.lpkg.testVariantPath(pkg.Path()); variantPath != "" {
				lpkg, ok = sharedCache.ListedPackages.get(variantPath)
			}
		}
		if !ok {
			return
		}
	}
	key := reflectPkgOrderPrefix + lpkg.obfuscatedImportPath() + ":" + fn.Name()
	// cmd/compile records a main package's methods under the package
	// identity "main", not its module path, and plain Go's types.Object.Id
	// ordering follows that identity. A test variant or an ordinary library
	// keeps its import path.
	orderPath := lpkg.baseImportPath()
	if lpkg.Name == "main" && lpkg.ForTest == "" {
		orderPath = "main"
	}
	ri.result.ReflectObjectNames[key] = orderPath + "." + fn.Name()
}

func (ri *reflectInspector) recordReflectName(obfName, name string) {
	if !ri.result.ReflectedObjects[obfName] {
		ri.result.ReflectedObjects[obfName] = true
		ri.work.changed(reflectFact{kind: reflectObjectFact, name: obfName})
	}
	ri.result.ReflectObjectNames[obfName] = name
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
