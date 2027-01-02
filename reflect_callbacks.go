package main

import (
	"go/token"
	"go/types"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/tools/go/ssa"
)

// A returned closure (in particular an iterator) has no declared name. Link
// its calls to the factory result, keeping unrelated iterators separate.
func callbackResult(factory string, index int) string {
	if factory == "" {
		return ""
	}
	return factory + "#" + strconv.Itoa(index)
}

// returnedClosure names a function literal that a factory returns at result
// index Result. A closure has no declared name, so its container stores are
// summarized under the factory it comes from.
type returnedClosure struct {
	Func   string
	Result int
}

// indexReturnedClosures records, for every function literal this package
// returns, the factory result it is returned from.
func (ri *reflectInspector) indexReturnedClosures(ssaPkg *ssa.Package) {
	ri.returnedClosures = make(map[*ssa.Function][]returnedClosure)
	scanPackageInstrs(ssaPkg, func(fun *ssa.Function, inst ssa.Instruction) {
		ret, ok := inst.(*ssa.Return)
		if !ok {
			return
		}
		name := declaredFuncName(fun)
		if name == "" {
			return
		}
		for i, value := range ret.Results {
			if _, ok := value.Type().Underlying().(*types.Signature); !ok {
				continue
			}
			for _, closure := range localCallees(value) {
				ri.returnedClosures[closure] = appendUnique(
					ri.returnedClosures[closure], []returnedClosure{{Func: name, Result: i}})
			}
		}
	})
}

func returnedCallbackKey(v ssa.Value) string {
	for {
		switch x := v.(type) {
		case *ssa.ChangeType:
			v = x.X
		case *ssa.Call:
			return callbackResult(staticCallName(&x.Call), 0)
		case *ssa.Extract:
			if producer, ok := x.Tuple.(*ssa.Call); ok {
				return callbackResult(staticCallName(&producer.Call), x.Index)
			}
			return ""
		default:
			return ""
		}
	}
}

// returnedFactoryCall returns the call which produced a returned callback, so
// a callback fact of that factory can resolve its parameter position there
// rather than at the invocation of the returned closure.
func returnedFactoryCall(v ssa.Value) *ssa.CallCommon {
	for {
		switch x := v.(type) {
		case *ssa.ChangeType:
			v = x.X
		case *ssa.Call:
			return &x.Call
		case *ssa.Extract:
			if producer, ok := x.Tuple.(*ssa.Call); ok {
				return &producer.Call
			}
			return nil
		default:
			return nil
		}
	}
}

// isFactoryCallbackKey reports whether a callback fact is keyed by the result
// of a factory function rather than by a named helper.
func isFactoryCallbackKey(name string) bool {
	return strings.ContainsRune(name, '#')
}

// The slices and maps packages do not depend on reflect, so their callback
// summaries are not computed. Seed the iterator factories whose yielded values
// derive from their container parameter.
func stdlibIteratorCallbacks() []reflectCallback {
	return []reflectCallback{
		{Func: "slices.Values#0", Callback: 0, Arg: 0, Param: 0},
		{Func: "slices.All#0", Callback: 0, Arg: 1, Param: 0},
		{Func: "slices.Backward#0", Callback: 0, Arg: 1, Param: 0},
		{Func: "maps.Keys#0", Callback: 0, Arg: 0, Param: 0},
		{Func: "maps.Values#0", Callback: 0, Arg: 0, Param: 0},
		{Func: "maps.All#0", Callback: 0, Arg: 0, Param: 0},
		{Func: "maps.All#0", Callback: 0, Arg: 1, Param: 0},
	}
}

// callbackParam traces a callable back to a parameter, recording field
// indices and collection elements from the parameter outwards. A struct
// parameter may be spilled to an allocation before taking a field address.
func callbackParam(v ssa.Value) (*ssa.Parameter, string) {
	var path string
	seen := make(map[ssa.Value]bool)
	for v != nil && !seen[v] {
		seen[v] = true
		switch x := v.(type) {
		case *ssa.Parameter:
			return x, path
		case *ssa.ChangeType:
			v = x.X
		case *ssa.UnOp:
			if x.Op != token.MUL {
				return nil, ""
			}
			v = x.X
		case *ssa.FieldAddr:
			path = strconv.Itoa(x.Field) + "/" + path
			v = x.X
		case *ssa.Field:
			path = strconv.Itoa(x.Field) + "/" + path
			v = x.X
		case *ssa.IndexAddr:
			path = "i/" + path
			v = x.X
		case *ssa.Lookup:
			path = "m/" + path
			v = x.X
		case *ssa.Alloc:
			v = nil
			for _, ref := range *x.Referrers() {
				if store, ok := ref.(*ssa.Store); ok && store.Addr == x {
					v = store.Val
					break
				}
			}
		default:
			return nil, ""
		}
	}
	return nil, ""
}

// callbackValues walks the corresponding argument in the other direction.
// As with container stores, all elements of a map or slice may contribute.
func callbackValues(v ssa.Value, path string) []*ssa.Function {
	if path == "" {
		return localCallees(v)
	}
	type position struct {
		value ssa.Value
		path  string
	}
	seen := make(map[position]bool)
	var out []*ssa.Function
	var visit func(ssa.Value, string)
	visit = func(v ssa.Value, path string) {
		key := position{v, path}
		if seen[key] {
			return
		}
		seen[key] = true
		if path == "" {
			out = append(out, localCallees(v)...)
		}
		switch x := v.(type) {
		case *ssa.ChangeType:
			visit(x.X, path)
		case *ssa.UnOp:
			if x.Op == token.MUL {
				visit(x.X, path)
			}
		case *ssa.Phi:
			for _, edge := range x.Edges {
				visit(edge, path)
			}
		case *ssa.Slice:
			visit(x.X, path)
		}
		refs := v.Referrers()
		if refs == nil {
			return
		}
		step, rest, _ := strings.Cut(path, "/")
		for _, ref := range *refs {
			switch x := ref.(type) {
			case *ssa.Store:
				if x.Addr == v {
					visit(x.Val, path)
				}
			case *ssa.FieldAddr:
				if strconv.Itoa(x.Field) == step {
					visit(x, rest)
				}
			case *ssa.MapUpdate:
				if x.Map == v && step == "m" {
					visit(x.Value, rest)
				}
			case *ssa.IndexAddr:
				if x.X == v && step == "i" {
					visit(x, rest)
				}
			}
		}
	}
	visit(v, path)
	return out
}

// Record private and instantiated types where their declarations are
// available. An importing package may have no type information for a value
// constructed inside the callee. Keep these records separate until we know
// that the caller reflects on the value.
func (ri *reflectInspector) concreteValueNames(arg ssa.Value, names map[types.Type]string) string {
	for {
		switch x := arg.(type) {
		case *ssa.MakeInterface:
			arg = x.X
		case *ssa.ChangeInterface:
			arg = x.X
		default:
			return ri.concreteTypeNames(arg.Type(), names)
		}
	}
}

func (ri *reflectInspector) concreteTypeNames(t types.Type, names map[types.Type]string) string {
	if _, ok := t.Underlying().(*types.Interface); ok {
		return ""
	}
	if data, ok := names[t]; ok {
		return data
	}
	scratch := reflectInspector{
		pkg: ri.pkg, lpkg: ri.lpkg,
		walkedInstantiations: make(map[types.Type]bool),
		result: pkgCache{
			ReflectedObjects:   make(map[string]bool),
			ReflectObjectNames: make(map[string]string),
		},
	}
	scratch.recursivelyRecordUsedForReflect(t)
	names[t] = reflectNamePairs(scratch.result.ReflectObjectNames)
	return names[t]
}

// indexCallbacks collects direct invocations, then follows calls which pass
// a parameter on to another helper. Only the eventual call site knows which
// callback body to consult, so these summaries do not mark any names yet.
func (ri *reflectInspector) indexCallbacks(pkg *ssa.Package) {
	type invocation struct {
		fn   *ssa.Function
		fact reflectCallback
		args []ssa.Value
	}
	var calls []invocation
	results := make(map[*ssa.Function][]string)
	keyOwners := make(map[string]*ssa.Function)
	scanPackageInstrs(pkg, func(fn *ssa.Function, instr ssa.Instruction) {
		switch instr := instr.(type) {
		case *ssa.Return:
			for i, value := range instr.Results {
				if _, ok := value.Type().Underlying().(*types.Signature); !ok {
					continue
				}
				if key := callbackResult(declaredFuncName(fn), i); key != "" {
					keyOwners[key] = fn
					for _, closure := range localCallees(value) {
						results[closure] = append(results[closure], key)
					}
				}
			}
		case ssa.CallInstruction:
			call := instr.Common()
			if len(call.Args) == 0 || call.IsInvoke() || call.StaticCallee() != nil {
				return
			}
			p, path := callbackParam(call.Value)
			if p == nil {
				return
			}
			if pos := reflectParamPosition(fn, p); pos >= 0 {
				calls = append(calls, invocation{fn, reflectCallback{Callback: pos, Path: path}, call.Args})
			}
		}
	})

	ri.callbacks = make(map[string][]reflectCallback)
	ri.localCallbacks = make(map[*ssa.Function][]reflectCallback)
	seen := make(map[reflectCallback]bool)
	type localCallback struct {
		fn   *ssa.Function
		fact reflectCallback
	}
	localSeen := make(map[localCallback]bool)
	names := make(map[types.Type]string)
	// A recursive helper can pass h.Next to itself. Do not grow an
	// unbounded path by following that forwarding cycle.
	active := make(map[string]bool)
	var add func(reflectCallback)
	var addLocal func(*ssa.Function, reflectCallback)
	source := func(owner *ssa.Function, fact reflectCallback, arg ssa.Value, local bool) {
		for _, pos := range ri.paramSources(owner, arg) {
			fact.Param = pos
			if local {
				addLocal(owner, fact)
			} else {
				add(fact)
			}
		}
		if data := ri.concreteValueNames(arg, names); data != "" {
			fact.Param, fact.Names = -1, data
			if local {
				addLocal(owner, fact)
			} else {
				add(fact)
			}
		}
	}
	addLocal = func(fn *ssa.Function, fact reflectCallback) {
		key := localCallback{fn, fact}
		if localSeen[key] {
			return
		}
		localSeen[key] = true
		ri.localCallbacks[fn] = append(ri.localCallbacks[fn], fact)
	}
	add = func(fact reflectCallback) {
		if seen[fact] || active[fact.Func] {
			return
		}
		seen[fact] = true
		ri.result.ReflectCallbacks = append(ri.result.ReflectCallbacks, fact)
		ri.callbacks[fact.Func] = append(ri.callbacks[fact.Func], fact)
		active[fact.Func] = true
		for _, call := range ri.calleeCallSites[fact.Func] {
			first := len(call.Args) - call.Signature().Params().Len()
			if first < 0 {
				continue
			}
			args := call.Args[first:]
			if fact.Callback >= len(args) {
				continue
			}
			p, prefix := callbackParam(args[fact.Callback])
			if p == nil {
				continue
			}
			fn := p.Parent()
			next := fact
			next.Func = declaredFuncName(fn)
			next.Callback = reflectParamPosition(fn, p)
			if next.Func == "" || next.Callback < 0 {
				continue
			}
			next.Path = prefix + fact.Path
			if fact.Param < 0 {
				add(next)
			} else if fact.Param < len(args) {
				source(fn, next, args[fact.Param], false)
			}
		}
		delete(active, fact.Func)
	}
	imported := ri.result.ReflectCallbacks
	ri.result.ReflectCallbacks = nil
	for _, fact := range imported {
		add(fact)
	}
	// runtime is skipped by reflection analysis and AddCleanup invokes its
	// cleanup callback asynchronously through the GC rather than directly in
	// Go SSA, so seed the flow from arg (param 2) into cleanup's param 0.
	add(reflectCallback{Func: "runtime.AddCleanup", Callback: 1, Arg: 0, Param: 2})
	for _, fact := range stdlibIteratorCallbacks() {
		if !slices.Contains(ri.callbacks[fact.Func], fact) {
			ri.callbacks[fact.Func] = append(ri.callbacks[fact.Func], fact)
		}
	}
	for _, call := range calls {
		keys := results[call.fn]
		if name := declaredFuncName(call.fn); name != "" {
			keys = append(keys, name)
		}
		if len(keys) == 0 {
			if declaredFuncName(call.fn) == "" {
				for i, arg := range call.args {
					fact := call.fact
					fact.Arg = i
					source(call.fn, fact, arg, true)
				}
			}
			continue
		}
		for _, key := range keys {
			owner := call.fn
			if factory, ok := keyOwners[key]; ok {
				owner = factory
			}
			fact := call.fact
			fact.Func = key
			for i, arg := range call.args {
				fact.Arg = i
				source(owner, fact, arg, false)
			}
		}
	}

}

// isIteratorInvocation reports whether a call invokes an iter.Seq-style
// iterator: one callback parameter returning bool and no results.
func isIteratorInvocation(sig *types.Signature) bool {
	if sig == nil || sig.Results().Len() != 0 || sig.Params().Len() != 1 {
		return false
	}
	cb, ok := sig.Params().At(0).Type().Underlying().(*types.Signature)
	if !ok || cb.Params().Len() == 0 || cb.Results().Len() != 1 {
		return false
	}
	basic, ok := cb.Results().At(0).Type().Underlying().(*types.Basic)
	return ok && basic.Kind() == types.Bool
}

// A use depends on the reflected positions of one specific callback. Register
// the dependency during extraction so a later discovery reschedules the caller.
type callbackUse struct {
	fact    reflectCallback
	target  reflectFact
	factory *ssa.CallCommon
	source  ssa.Value
}

func (ri *reflectInspector) callbackUses(call *ssa.CallCommon, site *reflectCallSite, step int) []callbackUse {
	var uses []callbackUse
	key := site.name
	var factory *ssa.CallCommon
	if call.StaticCallee() == nil {
		key = returnedCallbackKey(call.Value)
		factory = returnedFactoryCall(call.Value)
	}
	facts := append([]reflectCallback(nil), ri.callbacks[key]...)
	for _, local := range localCallees(call.Value) {
		facts = append(facts, ri.localCallbacks[local]...)
	}
	for _, fact := range facts {
		if isFactoryCallbackKey(fact.Func) && factory == nil {
			continue
		}
		index := site.firstParam + fact.Callback
		if index < 0 || index >= len(site.args) {
			continue
		}
		for _, fn := range callbackValues(site.args[index], fact.Path) {
			target := reflectFact{kind: reflectLocalFact, local: fn}
			if name := declaredFuncName(fn); name != "" {
				target = reflectFact{kind: reflectAPIFact, name: name}
			}
			ri.work.watch(target, step)
			useFactory := factory
			if !isFactoryCallbackKey(fact.Func) {
				useFactory = nil
			}
			uses = append(uses, callbackUse{fact, target, useFactory, nil})
		}
	}
	if call.StaticCallee() == nil && !call.IsInvoke() && isIteratorInvocation(call.Signature()) {
		index := site.firstParam
		if index >= 0 && index < len(site.args) {
			for _, fn := range callbackValues(site.args[index], "") {
				target := reflectFact{kind: reflectLocalFact, local: fn}
				if name := declaredFuncName(fn); name != "" {
					target = reflectFact{kind: reflectAPIFact, name: name}
				}
				for i := range fn.Signature.Params().Len() {
					if !hasInterfaceData(fn.Signature.Params().At(i).Type()) {
						continue
					}
					ri.work.watch(target, step)
					uses = append(uses, callbackUse{
						fact:   reflectCallback{Arg: i},
						target: target,
						source: call.Value,
					})
				}
			}
		}
	}
	return uses
}

func (ri *reflectInspector) callbackArgReflected(use callbackUse) bool {
	positions := ri.result.ReflectAPIs[use.target.name]
	if use.target.local != nil {
		positions = ri.localReflectAPIs[use.target.local]
	}
	return positions[use.fact.Arg]
}

func (ri *reflectInspector) reflectedCallbackParam(use callbackUse) int {
	if !ri.callbackArgReflected(use) {
		return -1
	}
	fact := use.fact
	if fact.Param < 0 {
		ri.recordNamePairs(fact.Names)
	}
	return fact.Param
}

// recordNamePairs restores the archived name pairs of a concrete type a
// callee recorded for a value which only exists at its own declaration site.
func (ri *reflectInspector) recordNamePairs(data string) {
	for data != "" {
		obf, rest, _ := strings.Cut(data, "\n")
		name, rest, _ := strings.Cut(rest, "\n")
		ri.recordReflectName(obf, name)
		data = rest
	}
}
