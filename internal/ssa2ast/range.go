package ssa2ast

import "go/types"

// RangeType returns the underlying string or map type of an ssa.Range
// operand. Even when the loop ignores the key or value, the map iterator
// needs both types, which ssa.Next may omit.
func RangeType(t types.Type) types.Type {
	if _, ok := types.Unalias(t).(*types.TypeParam); !ok {
		return t.Underlying()
	}

	// A constraint may intersect several unions. Visit candidate types
	// and let go/types check which one covers the entire type set.
	seen := make(map[types.Type]bool)
	var find func(types.Type) types.Type
	find = func(candidate types.Type) types.Type {
		u := candidate.Underlying()
		if seen[u] {
			return nil
		}
		seen[u] = true
		switch u := u.(type) {
		case *types.Interface:
			for i := range u.NumEmbeddeds() {
				if typ := find(u.EmbeddedType(i)); typ != nil {
					return typ
				}
			}
		case *types.Union:
			for i := range u.Len() {
				if typ := find(u.Term(i).Type()); typ != nil {
					return typ
				}
			}
		case *types.Map, *types.Basic:
			union := types.NewUnion([]*types.Term{types.NewTerm(true, u)})
			if types.Satisfies(t, types.NewInterfaceType(nil, []types.Type{union}).Complete()) {
				return u
			}
		}
		return nil
	}
	return find(t)
}
