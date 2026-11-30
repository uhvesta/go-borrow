package borrowck

import (
	"fmt"
	"go/token"
	"go/types"
	"sort"

	"github.com/uhvesta/go-borrow/ir"
)

type loanState struct {
	origins      map[ir.LocalID]map[ir.LoanID]struct{}
	issuedLoans  map[ir.LoanID]struct{}
	paramOrigins map[ir.LocalID]map[ir.LocalID]struct{}
}

func newLoanState() loanState {
	return loanState{
		origins:      make(map[ir.LocalID]map[ir.LoanID]struct{}),
		issuedLoans:  make(map[ir.LoanID]struct{}),
		paramOrigins: make(map[ir.LocalID]map[ir.LocalID]struct{}),
	}
}

func cloneLoanState(s loanState) loanState {
	dst := loanState{
		origins:      make(map[ir.LocalID]map[ir.LoanID]struct{}, len(s.origins)),
		issuedLoans:  make(map[ir.LoanID]struct{}, len(s.issuedLoans)),
		paramOrigins: make(map[ir.LocalID]map[ir.LocalID]struct{}, len(s.paramOrigins)),
	}
	for local, loans := range s.origins {
		dst.origins[local] = copyLoanSet(loans)
	}
	for id := range s.issuedLoans {
		dst.issuedLoans[id] = struct{}{}
	}
	for local, params := range s.paramOrigins {
		dst.paramOrigins[local] = copyLocalSet(params)
	}
	return dst
}

func copyLoanSet(src map[ir.LoanID]struct{}) map[ir.LoanID]struct{} {
	dst := make(map[ir.LoanID]struct{}, len(src))
	for k := range src {
		dst[k] = struct{}{}
	}
	return dst
}

func loanSetEqual(a, b map[ir.LoanID]struct{}) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			return false
		}
	}
	return true
}

func loanStateEqual(a, b loanState) bool {
	if !loanSetEqual(a.issuedLoans, b.issuedLoans) {
		return false
	}
	if len(a.origins) != len(b.origins) || len(a.paramOrigins) != len(b.paramOrigins) {
		return false
	}
	for local, loansA := range a.origins {
		loansB, ok := b.origins[local]
		if !ok || !loanSetEqual(loansA, loansB) {
			return false
		}
	}
	for local, paramsA := range a.paramOrigins {
		paramsB, ok := b.paramOrigins[local]
		if !ok || !localSetEqual(paramsA, paramsB) {
			return false
		}
	}
	return true
}

func joinLoanState(a, b loanState) loanState {
	res := cloneLoanState(a)
	for id := range b.issuedLoans {
		res.issuedLoans[id] = struct{}{}
	}
	for local, loansB := range b.origins {
		if _, ok := res.origins[local]; !ok {
			res.origins[local] = copyLoanSet(loansB)
		} else {
			for id := range loansB {
				res.origins[local][id] = struct{}{}
			}
		}
	}
	for local, paramsB := range b.paramOrigins {
		if _, ok := res.paramOrigins[local]; !ok {
			res.paramOrigins[local] = copyLocalSet(paramsB)
		} else {
			for id := range paramsB {
				res.paramOrigins[local][id] = struct{}{}
			}
		}
	}
	return res
}

func killLoansOfBase(st *loanState, fn *ir.Function, base ir.LocalID) {
	for id := range st.issuedLoans {
		if int(id) >= 0 && int(id) < len(fn.Loans) {
			if fn.Loans[id].Borrowed.Base == base {
				delete(st.issuedLoans, id)
			}
		}
	}
}

func applyLoanStmt(st *loanState, fn *ir.Function, stmt ir.Stmt) {
	switch s := stmt.(type) {
	case *ir.StmtBorrow:
		orig := map[ir.LoanID]struct{}{s.LoanID: {}}
		// P46: Borrowing a whole wrapper local (e.g. `o := own.New(x.Borrow()); m := o.BorrowMut()`)
		// also transitively carries any inner borrow origins held by `o`.
		if len(s.Borrowed.Projections) == 0 {
			for id := range st.origins[s.Borrowed.Base] {
				orig[id] = struct{}{}
			}
		}
		st.origins[s.Target] = orig
		st.issuedLoans[s.LoanID] = struct{}{}
		if srcPO := st.paramOrigins[s.Borrowed.Base]; len(srcPO) > 0 {
			st.paramOrigins[s.Target] = copyLocalSet(srcPO)
		} else {
			delete(st.paramOrigins, s.Target)
		}
	case *ir.StmtReborrow:
		var orig map[ir.LoanID]struct{}
		if s.Merge && len(st.origins[s.Target]) > 0 {
			orig = copyLoanSet(st.origins[s.Target])
		} else {
			orig = make(map[ir.LoanID]struct{})
		}
		if !s.DerefInner && s.Target != s.Source && s.LoanID >= 0 {
			orig[s.LoanID] = struct{}{}
			st.issuedLoans[s.LoanID] = struct{}{}
		}
		// P93 / P110: When DerefInner unwraps Ref[Ref[T]].Deref() or Mut[Ref[T]].Deref()
		// (i.e. s.Source itself is a KindRef/KindMut), strip the entire outer reborrow
		// chain targeting the holder (e.g. rr2 -> rr -> h) without stripping inner loans
		// wrapped inside h (e.g. h := own.New(x.Borrow())). When s.Source is KindOwned
		// (`box.Get()` on `Own[Ref[T]]`), preserve all inner loans directly.
		var derefOuterTargets map[ir.LocalID]bool
		if s.DerefInner && int(s.Source) >= 0 && int(s.Source) < len(fn.Locals) &&
			(fn.Locals[s.Source].Kind == ir.KindRef || fn.Locals[s.Source].Kind == ir.KindMut) {
			derefOuterTargets = map[ir.LocalID]bool{s.Source: true}
			for changed := true; changed; {
				changed = false
				for id := range st.origins[s.Source] {
					if int(id) < 0 || int(id) >= len(fn.Loans) {
						continue
					}
					loan := fn.Loans[id]
					if derefOuterTargets[loan.Target] {
						bBase := loan.Borrowed.Base
						if int(bBase) >= 0 && int(bBase) < len(fn.Locals) {
							bk := fn.Locals[bBase].Kind
							if (bk == ir.KindRef || bk == ir.KindMut) && !derefOuterTargets[bBase] {
								derefOuterTargets[bBase] = true
								changed = true
							}
						}
					}
				}
			}
		}
		for id := range st.origins[s.Source] {
			if s.DerefInner && int(id) >= 0 && int(id) < len(fn.Loans) && derefOuterTargets[fn.Loans[id].Target] {
				continue
			}
			orig[id] = struct{}{}
		}
		if !s.Merge {
			// P85: Self-reassignment via reborrow call (`m = idMut(m.ReborrowMut())`)
			// replaces `m` with a new borrow derived from `m`'s underlying owner;
			// strip any intermediate loans that borrowed `s.Target` itself.
			for id := range orig {
				if int(id) >= 0 && int(id) < len(fn.Loans) && fn.Loans[id].Borrowed.Base == s.Target {
					delete(orig, id)
				}
			}
			killLoansOfBase(st, fn, s.Target)
		}
		st.origins[s.Target] = orig

		var po map[ir.LocalID]struct{}
		if s.Merge && len(st.paramOrigins[s.Target]) > 0 {
			po = copyLocalSet(st.paramOrigins[s.Target])
		} else {
			po = make(map[ir.LocalID]struct{})
		}
		for pid := range st.paramOrigins[s.Source] {
			po[pid] = struct{}{}
		}
		if len(po) > 0 {
			st.paramOrigins[s.Target] = po
		} else {
			delete(st.paramOrigins, s.Target)
		}
		// P96: When writing a borrow through a mutable reference (e.g. `m.Set(x.Borrow())`
		// where `m := o.BorrowMut()`), also propagate `s.Source`'s borrow origins into
		// every owner local borrowed by `s.Target` so `o` retains `x`'s loan after `m` dies.
		if s.WriteThrough && len(st.origins[s.Source]) > 0 {
			for lid := range st.origins[s.Target] {
				if int(lid) < 0 || int(lid) >= len(fn.Loans) {
					continue
				}
				owner := fn.Loans[lid].Borrowed.Base
				if owner == s.Target || int(owner) < 0 || int(owner) >= len(fn.Locals) {
					continue
				}
				if st.origins[owner] == nil {
					st.origins[owner] = make(map[ir.LoanID]struct{})
				}
				for srcLid := range st.origins[s.Source] {
					st.origins[owner][srcLid] = struct{}{}
				}
				if len(st.paramOrigins[s.Source]) > 0 {
					if st.paramOrigins[owner] == nil {
						st.paramOrigins[owner] = make(map[ir.LocalID]struct{})
					}
					for pid := range st.paramOrigins[s.Source] {
						st.paramOrigins[owner][pid] = struct{}{}
					}
				}
			}
		}
	case *ir.StmtAssign:
		if !s.InitOnly {
			if srcOrig := st.origins[s.Source.Base]; len(srcOrig) > 0 {
				if len(s.Target.Projections) > 0 && len(st.origins[s.Target.Base]) > 0 {
					// P97: Writing to a projected field/alias (`h.$alias = b`) must merge
					// origins into `h` rather than overwriting sibling field borrows.
					merged := copyLoanSet(st.origins[s.Target.Base])
					for lid := range srcOrig {
						merged[lid] = struct{}{}
					}
					st.origins[s.Target.Base] = merged
				} else {
					st.origins[s.Target.Base] = copyLoanSet(srcOrig)
				}
				if s.IsMove && len(s.Source.Projections) == 0 && s.Source.Base != s.Target.Base {
					delete(st.origins, s.Source.Base)
				}
			} else if len(s.Target.Projections) == 0 {
				delete(st.origins, s.Target.Base)
			}
			if srcPO := st.paramOrigins[s.Source.Base]; len(srcPO) > 0 {
				if len(s.Target.Projections) > 0 && len(st.paramOrigins[s.Target.Base]) > 0 {
					merged := copyLocalSet(st.paramOrigins[s.Target.Base])
					for pid := range srcPO {
						merged[pid] = struct{}{}
					}
					st.paramOrigins[s.Target.Base] = merged
				} else {
					st.paramOrigins[s.Target.Base] = copyLocalSet(srcPO)
				}
				if s.IsMove && len(s.Source.Projections) == 0 && s.Source.Base != s.Target.Base {
					delete(st.paramOrigins, s.Source.Base)
				}
			} else if len(s.Target.Projections) == 0 {
				delete(st.paramOrigins, s.Target.Base)
			}
		} else if len(s.Target.Projections) == 0 {
			delete(st.origins, s.Target.Base)
			delete(st.paramOrigins, s.Target.Base)
		}
		if len(s.Target.Projections) == 0 {
			killLoansOfBase(st, fn, s.Target.Base)
		}
	case *ir.StmtInit:
		if len(s.Target.Projections) == 0 {
			delete(st.origins, s.Target.Base)
			delete(st.paramOrigins, s.Target.Base)
			killLoansOfBase(st, fn, s.Target.Base)
		}
	case *ir.StmtStorageDead:
		delete(st.origins, s.Local)
		delete(st.paramOrigins, s.Local)
		// P100: Do not kill loans of s.Local that are still referenced by another
		// live outer local (e.g. loop-local `x` borrowed by outer `r` and mutated
		// via outer closure/method value after loop exit).
		referenced := make(map[ir.LoanID]bool)
		for _, lids := range st.origins {
			for lid := range lids {
				referenced[lid] = true
			}
		}
		for lid := range st.issuedLoans {
			if int(lid) >= 0 && int(lid) < len(fn.Loans) && fn.Loans[lid].Borrowed.Base == s.Local && !referenced[lid] {
				delete(st.issuedLoans, lid)
			}
		}
	}
}

type activeLoan struct {
	loan   ir.Loan
	holder ir.LocalID
}

// activeLoansAt returns all loans that are issued at point p and referenced by
// at least one local live at entry to p. Results are sorted deterministically by LoanID.
func activeLoansAt(fn *ir.Function, st loanState, live *LivenessResult, p ir.Point) []activeLoan {
	liveSet := live.LiveIn[p]
	if len(liveSet) == 0 || len(st.issuedLoans) == 0 {
		return nil
	}

	// Collect live locals in deterministic order.
	liveLocals := make([]ir.LocalID, 0, len(liveSet))
	for id := range liveSet {
		liveLocals = append(liveLocals, id)
	}
	sort.Slice(liveLocals, func(i, j int) bool { return liveLocals[i] < liveLocals[j] })

	activeByID := make(map[ir.LoanID]ir.LocalID)
	for _, v := range liveLocals {
		for lid := range st.origins[v] {
			if _, issued := st.issuedLoans[lid]; !issued {
				continue
			}
			if _, exists := activeByID[lid]; !exists {
				activeByID[lid] = v
			}
		}
	}

	if len(activeByID) == 0 {
		return nil
	}

	ids := make([]ir.LoanID, 0, len(activeByID))
	for lid := range activeByID {
		ids = append(ids, lid)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	res := make([]activeLoan, 0, len(ids))
	for _, lid := range ids {
		if int(lid) >= 0 && int(lid) < len(fn.Loans) {
			res = append(res, activeLoan{
				loan:   fn.Loans[lid],
				holder: activeByID[lid],
			})
		}
	}
	return res
}

// checkLoans runs Pass 3: origin propagation, loan conflict checking,
// dangling borrow detection, and goroutine capture validation.
func checkLoans(fn *ir.Function, live *LivenessResult) []Diagnostic {
	if fn == nil || len(fn.Blocks) == 0 {
		return nil
	}

	// Track which LoanIDs were created by StmtReborrow.
	reborrowLoans := make(map[ir.LoanID]bool)
	for _, b := range fn.Blocks {
		for _, stmt := range b.Stmts {
			if rb, ok := stmt.(*ir.StmtReborrow); ok {
				reborrowLoans[rb.LoanID] = true
			}
		}
	}

	blockIn := make(map[ir.BlockID]loanState, len(fn.Blocks))
	blockOut := make(map[ir.BlockID]loanState, len(fn.Blocks))
	visited := make(map[ir.BlockID]bool, len(fn.Blocks))

	// Phase 1: Forward fixed-point iteration over reachable blocks.
	worklist := []ir.BlockID{fn.Entry}
	inQueue := map[ir.BlockID]bool{fn.Entry: true}

	for len(worklist) > 0 {
		bid := worklist[0]
		worklist = worklist[1:]
		delete(inQueue, bid)

		if int(bid) < 0 || int(bid) >= len(fn.Blocks) {
			continue
		}
		b := fn.Blocks[bid]

		var in loanState
		if bid == fn.Entry {
			in = newLoanState()
			for _, l := range fn.Locals {
				if l.IsParam {
					in.paramOrigins[l.ID] = map[ir.LocalID]struct{}{l.ID: {}}
				}
			}
			for _, pred := range b.Preds {
				if visited[pred] {
					in = joinLoanState(in, blockOut[pred])
				}
			}
		} else {
			first := true
			for _, pred := range b.Preds {
				if !visited[pred] {
					continue
				}
				if first {
					in = cloneLoanState(blockOut[pred])
					first = false
				} else {
					in = joinLoanState(in, blockOut[pred])
				}
			}
			if first {
				continue
			}
		}

		if visited[bid] && loanStateEqual(blockIn[bid], in) {
			continue
		}

		blockIn[bid] = in
		cur := cloneLoanState(in)
		for _, stmt := range b.Stmts {
			applyLoanStmt(&cur, fn, stmt)
		}
		blockOut[bid] = cur
		visited[bid] = true

		if b.Term != nil {
			for _, succ := range b.Term.Successors() {
				if !inQueue[succ] {
					worklist = append(worklist, succ)
					inQueue[succ] = true
				}
			}
		}
	}

	// Phase 2: Single checking pass after fixed-point convergence.
	type diagKey struct {
		code string
		pos  token.Pos
	}
	seen := make(map[diagKey]bool)
	var diags []Diagnostic

	emit := func(d Diagnostic) {
		k := diagKey{code: d.Code, pos: d.Pos}
		if d.Pos.IsValid() && seen[k] {
			return
		}
		if d.Pos.IsValid() {
			seen[k] = true
		}
		diags = append(diags, d)
	}

	loanNotes := func(al activeLoan, pt ir.Point) []Note {
		var notes []Note
		if al.loan.Pos.IsValid() {
			kindWord := "immutable"
			if al.loan.Kind == ir.BorrowMut {
				kindWord = "mutable"
			}
			notes = append(notes, Note{
				Pos:     al.loan.Pos,
				Message: fmt.Sprintf("%s borrow created here", kindWord),
			})
		}
		if usePos := live.NextUsePos(fn, pt, al.holder); usePos.IsValid() {
			notes = append(notes, Note{
				Pos:     usePos,
				Message: "borrow later used here",
			})
		}
		return notes
	}

	for _, b := range fn.Blocks {
		if !visited[b.ID] {
			continue
		}
		cur := cloneLoanState(blockIn[b.ID])

		for idx, stmt := range b.Stmts {
			pt := ir.Point{Block: b.ID, StmtIdx: idx}
			active := activeLoansAt(fn, cur, live, pt)

			switch s := stmt.(type) {
			case *ir.StmtBorrow:
				if int(s.Target) >= 0 && int(s.Target) < len(fn.Locals) && fn.Locals[s.Target].IsGlobal {
					if int(s.Borrowed.Base) >= 0 && int(s.Borrowed.Base) < len(fn.Locals) && !fn.Locals[s.Borrowed.Base].IsGlobal {
						emit(Diagnostic{
							Code:     ErrDanglingBorrow,
							Severity: "error",
							Pos:      s.Pos,
							FuncName: fn.Name,
							Message:  fmt.Sprintf("cannot store borrow of %q into package global %q", s.Borrowed.Format(fn), fn.Locals[s.Target].Name),
						})
					}
				}
				if s.Kind == ir.BorrowMut && int(s.Borrowed.Base) >= 0 && int(s.Borrowed.Base) < len(fn.Locals) {
					baseLocal := fn.Locals[s.Borrowed.Base]
					baseKind := baseLocal.Kind
					isReadOnlyRef := baseKind == ir.KindRef && !baseLocal.IsContainer
					isSharedDeref := baseKind == ir.KindShared && len(s.Borrowed.Projections) > 0 && s.Borrowed.Projections[0].Kind == ir.ProjDeref
					if isReadOnlyRef || isSharedDeref {
						emit(Diagnostic{
							Code:     ErrMutateWhileBorrowed,
							Severity: "error",
							Pos:      s.Pos,
							FuncName: fn.Name,
							Message:  fmt.Sprintf("cannot mutate through read-only shared reference %q", s.Borrowed.Format(fn)),
						})
						break
					}
				}
				for _, al := range active {
					if !ir.PlacesConflict(al.loan.Borrowed, s.Borrowed) {
						continue
					}
					if s.Kind == ir.BorrowMut || al.loan.Kind == ir.BorrowMut {
						var msg string
						switch {
						case s.Kind == ir.BorrowMut && al.loan.Kind == ir.BorrowMut:
							msg = fmt.Sprintf("cannot borrow %q as mutable more than once at a time", s.Borrowed.Format(fn))
						case s.Kind == ir.BorrowMut:
							msg = fmt.Sprintf("cannot borrow %q as mutable because it is also borrowed as immutable", s.Borrowed.Format(fn))
						default:
							msg = fmt.Sprintf("cannot borrow %q as immutable because it is also borrowed as mutable", s.Borrowed.Format(fn))
						}
						emit(Diagnostic{
							Code:     ErrBorrowConflict,
							Severity: "error",
							Pos:      s.Pos,
							FuncName: fn.Name,
							Message:  msg,
							Notes:    loanNotes(al, pt),
						})
						break
					}
				}

			case *ir.StmtReborrow:
				if int(s.Source) >= 0 && int(s.Source) < len(fn.Locals) {
					srcPlace := ir.LocalPlace(s.Source)
					for _, f := range s.Fields {
						srcPlace = srcPlace.WithField(f)
					}
					if s.Kind == ir.BorrowMut && fn.Locals[s.Source].Kind == ir.KindRef {
						emit(Diagnostic{
							Code:     ErrMutateWhileBorrowed,
							Severity: "error",
							Pos:      s.Pos,
							FuncName: fn.Name,
							Message:  fmt.Sprintf("cannot mutably reborrow read-only shared reference %q", srcPlace.Format(fn)),
						})
						break
					}
					for _, al := range active {
						if s.Merge && al.holder == s.Target {
							continue
						}
						if !ir.PlacesConflict(al.loan.Borrowed, srcPlace) {
							continue
						}
						if s.Kind == ir.BorrowMut || al.loan.Kind == ir.BorrowMut {
							var msg string
							switch {
							case s.Kind == ir.BorrowMut && al.loan.Kind == ir.BorrowMut:
								msg = fmt.Sprintf("cannot borrow %q as mutable more than once at a time", srcPlace.Format(fn))
							case s.Kind == ir.BorrowMut:
								msg = fmt.Sprintf("cannot borrow %q as mutable because it is also borrowed as immutable", srcPlace.Format(fn))
							default:
								msg = fmt.Sprintf("cannot borrow %q as immutable because it is also borrowed as mutable", srcPlace.Format(fn))
							}
							emit(Diagnostic{
								Code:     ErrBorrowConflict,
								Severity: "error",
								Pos:      s.Pos,
								FuncName: fn.Name,
								Message:  msg,
								Notes:    loanNotes(al, pt),
							})
							break
						}
					}
					// P117: Storing a non-global borrow into a package-level global
					// variable (directly, via parallel/multi-RHS assign, append, copy,
					// or wrapped in own.New/own.NewShared) escapes the borrow past the
					// lifetime of the borrowed local or parameter.
					if int(s.Target) >= 0 && int(s.Target) < len(fn.Locals) && fn.Locals[s.Target].IsGlobal {
						emitGlobalBorrowEscape(fn, cur, reborrowLoans, s.Target, s.Source, s.Pos, emit)
					} else if s.WriteThrough && int(s.Target) >= 0 && int(s.Target) < len(fn.Locals) {
						// P95: Storing a borrow of a local variable (or consumed owned param)
						// into a mutable out-parameter (`dst.Set(local.Borrow())`, `dst[0] = ...`,
						// `*dst = ...`, `v.R = ...`) escapes past function return.
						escapesToParam := fn.Locals[s.Target].IsParam
						if !escapesToParam {
							for lid := range cur.origins[s.Target] {
								if int(lid) >= 0 && int(lid) < len(fn.Loans) {
									ob := fn.Loans[lid].Borrowed.Base
									if int(ob) >= 0 && int(ob) < len(fn.Locals) && fn.Locals[ob].IsParam && !isConsumedOwnedParam(fn.Locals[ob]) {
										escapesToParam = true
										break
									}
								}
							}
						}
						if escapesToParam {
							srcOrig := cur.origins[s.Source]
							if len(srcOrig) > 0 {
								lids := make([]ir.LoanID, 0, len(srcOrig))
								for lid := range srcOrig {
									lids = append(lids, lid)
								}
								sort.Slice(lids, func(i, j int) bool { return lids[i] < lids[j] })
								for _, lid := range lids {
									if int(lid) < 0 || int(lid) >= len(fn.Loans) {
										continue
									}
									loan := fn.Loans[lid]
									if int(loan.Borrowed.Base) < 0 || int(loan.Borrowed.Base) >= len(fn.Locals) {
										continue
									}
									borrowedLocal := fn.Locals[loan.Borrowed.Base]
									if reborrowLoans[lid] && (borrowedLocal.Kind == ir.KindRef || borrowedLocal.Kind == ir.KindMut) {
										continue
									}
									if !borrowedLocal.IsParam || isConsumedOwnedParam(borrowedLocal) {
										var notes []Note
										if loan.Pos.IsValid() {
											notes = append(notes, Note{
												Pos:     loan.Pos,
												Message: "borrow created here",
											})
										}
										emit(Diagnostic{
											Code:     ErrDanglingBorrow,
											Severity: "error",
											Pos:      s.Pos,
											FuncName: fn.Name,
											Message:  fmt.Sprintf("cannot store borrow of local variable %q into parameter %q", loan.Borrowed.Format(fn), fn.Locals[s.Target].Name),
											Notes:    notes,
										})
										break
									}
								}
							}
						}
					}
				}

			case *ir.StmtWrite:
				if int(s.Place.Base) >= 0 && int(s.Place.Base) < len(fn.Locals) {
					baseLocal := fn.Locals[s.Place.Base]
					baseKind := baseLocal.Kind
					isReadOnlyRef := baseKind == ir.KindRef && !baseLocal.IsContainer
					isSharedDerefWrite := baseKind == ir.KindShared && len(s.Place.Projections) > 0 && s.Place.Projections[0].Kind == ir.ProjDeref
					if isReadOnlyRef || isSharedDerefWrite {
						emit(Diagnostic{
							Code:     ErrMutateWhileBorrowed,
							Severity: "error",
							Pos:      s.Pos,
							FuncName: fn.Name,
							Message:  fmt.Sprintf("cannot mutate through read-only shared reference %q", s.Place.Format(fn)),
						})
						break
					}
				}
				for _, al := range active {
					if ir.PlacesConflict(al.loan.Borrowed, s.Place) {
						emit(Diagnostic{
							Code:     ErrMutateWhileBorrowed,
							Severity: "error",
							Pos:      s.Pos,
							FuncName: fn.Name,
							Message:  fmt.Sprintf("cannot mutate %q while it is borrowed", s.Place.Format(fn)),
							Notes:    loanNotes(al, pt),
						})
						break
					}
				}

			case *ir.StmtRead:
				for _, al := range active {
					if al.loan.Kind == ir.BorrowMut && ir.PlacesConflict(al.loan.Borrowed, s.Place) {
						emit(Diagnostic{
							Code:     ErrReadWhileMutBorrowed,
							Severity: "error",
							Pos:      s.Pos,
							FuncName: fn.Name,
							Message:  fmt.Sprintf("cannot read %q while it is mutably borrowed", s.Place.Format(fn)),
							Notes:    loanNotes(al, pt),
						})
						break
					}
				}

			case *ir.StmtMove:
				if int(s.Place.Base) >= 0 && int(s.Place.Base) < len(fn.Locals) {
					baseLocal := fn.Locals[s.Place.Base]
					if baseLocal.Kind == ir.KindRef && !baseLocal.IsContainer {
						emit(Diagnostic{
							Code:     ErrMutateWhileBorrowed,
							Severity: "error",
							Pos:      s.Pos,
							FuncName: fn.Name,
							Message:  fmt.Sprintf("cannot move through read-only shared reference %q", s.Place.Format(fn)),
						})
					} else if isBorrowedOwnPointer(fn, cur, s.Place) {
						emit(Diagnostic{
							Code:     ErrMoveWhileBorrowed,
							Severity: "error",
							Pos:      s.Pos,
							FuncName: fn.Name,
							Message:  fmt.Sprintf("cannot move %q behind borrowed pointer", s.Place.Format(fn)),
						})
					}
				}
				for _, al := range active {
					if ir.PlacesConflict(al.loan.Borrowed, s.Place) {
						emit(Diagnostic{
							Code:     ErrMoveWhileBorrowed,
							Severity: "error",
							Pos:      s.Pos,
							FuncName: fn.Name,
							Message:  fmt.Sprintf("cannot move %q while it is borrowed", s.Place.Format(fn)),
							Notes:    loanNotes(al, pt),
						})
						break
					}
				}

			case *ir.StmtDrop:
				if !s.Deferred {
					if int(s.Place.Base) >= 0 && int(s.Place.Base) < len(fn.Locals) {
						baseLocal := fn.Locals[s.Place.Base]
						if baseLocal.Kind == ir.KindRef && !baseLocal.IsContainer {
							emit(Diagnostic{
								Code:     ErrMutateWhileBorrowed,
								Severity: "error",
								Pos:      s.Pos,
								FuncName: fn.Name,
								Message:  fmt.Sprintf("cannot drop through read-only shared reference %q", s.Place.Format(fn)),
							})
						} else if isBorrowedOwnPointer(fn, cur, s.Place) {
							emit(Diagnostic{
								Code:     ErrMoveWhileBorrowed,
								Severity: "error",
								Pos:      s.Pos,
								FuncName: fn.Name,
								Message:  fmt.Sprintf("cannot drop %q behind borrowed pointer", s.Place.Format(fn)),
							})
						}
					}
					for _, al := range active {
						if ir.PlacesConflict(al.loan.Borrowed, s.Place) {
							emit(Diagnostic{
								Code:     ErrMoveWhileBorrowed,
								Severity: "error",
								Pos:      s.Pos,
								FuncName: fn.Name,
								Message:  fmt.Sprintf("cannot drop %q while it is borrowed", s.Place.Format(fn)),
								Notes:    loanNotes(al, pt),
							})
							break
						}
					}
				}

			case *ir.StmtInit:
				for _, al := range active {
					if ir.PlacesConflict(al.loan.Borrowed, s.Target) {
						emit(Diagnostic{
							Code:     ErrMutateWhileBorrowed,
							Severity: "error",
							Pos:      s.Pos,
							FuncName: fn.Name,
							Message:  fmt.Sprintf("cannot assign to %q while it is borrowed", s.Target.Format(fn)),
							Notes:    loanNotes(al, pt),
						})
						break
					}
				}

			case *ir.StmtAssign:
				if !s.InitOnly && s.IsMove {
					if isBorrowedOwnPointer(fn, cur, s.Source) {
						emit(Diagnostic{
							Code:     ErrMoveWhileBorrowed,
							Severity: "error",
							Pos:      s.Pos,
							FuncName: fn.Name,
							Message:  fmt.Sprintf("cannot move %q behind borrowed pointer", s.Source.Format(fn)),
						})
					}
					for _, al := range active {
						if ir.PlacesConflict(al.loan.Borrowed, s.Source) {
							emit(Diagnostic{
								Code:     ErrMoveWhileBorrowed,
								Severity: "error",
								Pos:      s.Pos,
								FuncName: fn.Name,
								Message:  fmt.Sprintf("cannot move %q while it is borrowed", s.Source.Format(fn)),
								Notes:    loanNotes(al, pt),
							})
							break
						}
					}
				} else if !s.InitOnly {
					for _, al := range active {
						if al.loan.Kind == ir.BorrowMut && ir.PlacesConflict(al.loan.Borrowed, s.Source) {
							emit(Diagnostic{
								Code:     ErrReadWhileMutBorrowed,
								Severity: "error",
								Pos:      s.Pos,
								FuncName: fn.Name,
								Message:  fmt.Sprintf("cannot read %q while it is mutably borrowed", s.Source.Format(fn)),
								Notes:    loanNotes(al, pt),
							})
							break
						}
					}
				}
				if !s.InitOnly && int(s.Target.Base) >= 0 && int(s.Target.Base) < len(fn.Locals) && fn.Locals[s.Target.Base].IsGlobal {
					canCarry := len(s.Source.Projections) == 0
					if !canCarry {
						if ft := ir.ResolvePlaceType(fn, s.Source); ft != nil && ir.TypeCanHoldBorrow(ft) {
							canCarry = true
						}
					}
					if canCarry {
						emitGlobalBorrowEscape(fn, cur, reborrowLoans, s.Target.Base, s.Source.Base, s.Pos, emit)
					}
				}
				if !s.InitOnly {
					isRefRebind := len(s.Target.Projections) == 0 && int(s.Target.Base) >= 0 && int(s.Target.Base) < len(fn.Locals) &&
						(fn.Locals[s.Target.Base].Kind == ir.KindRef || fn.Locals[s.Target.Base].Kind == ir.KindMut)
					for _, al := range active {
						// P164_b: Rebinding a whole KindRef/KindMut variable (e.g.
						// `mx, my = my.ReborrowMut(), mx.ReborrowMut()`) updates the
						// reference variable itself without mutating its old referent,
						// so reborrow loans targeting the old referent do not conflict.
						if isRefRebind && reborrowLoans[al.loan.ID] && al.loan.Borrowed.Base == s.Target.Base {
							continue
						}
						if ir.PlacesConflict(al.loan.Borrowed, s.Target) {
							emit(Diagnostic{
								Code:     ErrMutateWhileBorrowed,
								Severity: "error",
								Pos:      s.Pos,
								FuncName: fn.Name,
								Message:  fmt.Sprintf("cannot assign to %q while it is borrowed", s.Target.Format(fn)),
								Notes:    loanNotes(al, pt),
							})
							break
						}
					}
				}

			case *ir.StmtReturn:
				for retIdx, v := range s.Values {
					// P55: Moving an owned/mut local out via `return x` while a
					// deferred borrow of `x` is still live conflicts with E006.
					if int(v.Base) >= 0 && int(v.Base) < len(fn.Locals) {
						vk := fn.Locals[v.Base].Kind
						if vk == ir.KindOwned || vk == ir.KindMut {
							for _, al := range active {
								if ir.PlacesConflict(al.loan.Borrowed, v) {
									emit(Diagnostic{
										Code:     ErrMoveWhileBorrowed,
										Severity: "error",
										Pos:      s.Pos,
										FuncName: fn.Name,
										Message:  fmt.Sprintf("cannot return %q while it is borrowed", v.Format(fn)),
										Notes:    loanNotes(al, pt),
									})
									break
								}
							}
						}
					}
					// P107: Skip base-local borrow origins when returning a projected
					// field that cannot itself hold a borrow (e.g. `return m.Owned`).
					skipProjOrig := false
					if len(v.Projections) > 0 {
						if ft := ir.ResolvePlaceType(fn, v); ft != nil && !ir.TypeCanHoldBorrow(ft) {
							skipProjOrig = true
						}
					}
					orig := cur.origins[v.Base]
					if !skipProjOrig && len(orig) > 0 {
						lids := make([]ir.LoanID, 0, len(orig))
						for lid := range orig {
							lids = append(lids, lid)
						}
						sort.Slice(lids, func(i, j int) bool { return lids[i] < lids[j] })

						for _, lid := range lids {
							if int(lid) < 0 || int(lid) >= len(fn.Loans) {
								continue
							}
							loan := fn.Loans[lid]
							if int(loan.Borrowed.Base) < 0 || int(loan.Borrowed.Base) >= len(fn.Locals) {
								continue
							}
							borrowedLocal := fn.Locals[loan.Borrowed.Base]
							// Reborrow loans targeting a reference local delegate to their
							// underlying root loans (already propagated into cur.origins).
							if reborrowLoans[lid] && (borrowedLocal.Kind == ir.KindRef || borrowedLocal.Kind == ir.KindMut) {
								continue
							}
							if !borrowedLocal.IsParam {
								var notes []Note
								if loan.Pos.IsValid() {
									notes = append(notes, Note{
										Pos:     loan.Pos,
										Message: "borrow created here",
									})
								}
								emit(Diagnostic{
									Code:     ErrDanglingBorrow,
									Severity: "error",
									Pos:      s.Pos,
									FuncName: fn.Name,
									Message:  fmt.Sprintf("cannot return borrow of local variable %q", loan.Borrowed.Format(fn)),
									Notes:    notes,
								})
								break
							}
							if isConsumedOwnedParam(borrowedLocal) {
								var notes []Note
								if loan.Pos.IsValid() {
									notes = append(notes, Note{
										Pos:     loan.Pos,
										Message: "borrow created here",
									})
								}
								emit(Diagnostic{
									Code:     ErrDanglingBorrow,
									Severity: "error",
									Pos:      s.Pos,
									FuncName: fn.Name,
									Message:  fmt.Sprintf("cannot return borrow of owned parameter %q consumed by value", loan.Borrowed.Format(fn)),
									Notes:    notes,
								})
								break
							}
						}
					}

					// Verify return expression against any declared borrows_from origin
					// (e.g. `//borrow:params=ref,ref returns=ref:param:0`).
					if expectedParam, hasExpected := fn.DeclaredReturnOrigins[retIdx]; hasExpected {
						actualParams := cur.paramOrigins[v.Base]
						if len(actualParams) > 0 {
							pids := make([]ir.LocalID, 0, len(actualParams))
							for pid := range actualParams {
								pids = append(pids, pid)
							}
							sort.Slice(pids, func(i, j int) bool { return pids[i] < pids[j] })
							for _, pid := range pids {
								if pid != expectedParam {
									actualName := fmt.Sprintf("_%d", pid)
									if int(pid) >= 0 && int(pid) < len(fn.Locals) && fn.Locals[pid].Name != "" {
										actualName = fn.Locals[pid].Name
									}
									expectedName := fmt.Sprintf("_%d", expectedParam)
									if int(expectedParam) >= 0 && int(expectedParam) < len(fn.Locals) && fn.Locals[expectedParam].Name != "" {
										expectedName = fn.Locals[expectedParam].Name
									}
									emit(Diagnostic{
										Code:     ErrDanglingBorrow,
										Severity: "error",
										Pos:      s.Pos,
										FuncName: fn.Name,
										Message:  fmt.Sprintf("returned borrow originates from parameter %q, violating declared borrows_from origin %q", actualName, expectedName),
									})
									break
								}
							}
						}
					}
					// P70: Reject upgrading a read-only `ref` parameter/receiver into a
					// declared `returns=mut` return value (`//borrow:params=ref returns=mut:param:0`).
					if fn.DeclaredReturnMut[retIdx] && int(v.Base) >= 0 && int(v.Base) < len(fn.Locals) {
						isReadOnlyUpgrade := fn.Locals[v.Base].Kind == ir.KindRef && !fn.Locals[v.Base].IsContainer
						if !isReadOnlyUpgrade {
							for pid := range cur.paramOrigins[v.Base] {
								if int(pid) >= 0 && int(pid) < len(fn.Locals) && fn.Locals[pid].Kind == ir.KindRef && !fn.Locals[pid].IsContainer {
									isReadOnlyUpgrade = true
									break
								}
							}
						}
						if isReadOnlyUpgrade {
							emit(Diagnostic{
								Code:     ErrMutateWhileBorrowed,
								Severity: "error",
								Pos:      s.Pos,
								FuncName: fn.Name,
								Message:  fmt.Sprintf("cannot return read-only shared reference %q as mutable", v.Format(fn)),
							})
						}
					}
				}

			case *ir.StmtSpawn:
				for _, capPlace := range s.Captured {
					if int(capPlace.Base) < 0 || int(capPlace.Base) >= len(fn.Locals) {
						continue
					}
					local := fn.Locals[capPlace.Base]
					// P47 / P107: Any local holding active borrow origins (including
					// `own.Shared[own.Ref[T]]` or `own.Own[own.Ref[T]]`) cannot
					// escape to a goroutine, channel, Mutex, or package global.
					// For projected field captures (`go consumeOwn(m.Owned)`), only
					// inspect base borrow origins if the projected field can carry a borrow.
					holdsBorrow := false
					if len(capPlace.Projections) > 0 {
						if ft := ir.ResolvePlaceType(fn, capPlace); ft != nil && ir.TypeCanHoldBorrow(ft) {
							holdsBorrow = local.Kind == ir.KindRef || local.Kind == ir.KindMut || len(cur.origins[capPlace.Base]) > 0
						}
					} else {
						holdsBorrow = local.Kind == ir.KindRef || local.Kind == ir.KindMut || len(cur.origins[capPlace.Base]) > 0
					}
					if holdsBorrow {
						code := ErrGoroutineBorrowEscape
						msg := fmt.Sprintf("cannot capture borrowed reference %q in goroutine", capPlace.Format(fn))
						if s.ViaChannel {
							msg = fmt.Sprintf("cannot send borrowed reference %q over channel", capPlace.Format(fn))
						} else if s.EscapeCallee == "package global" {
							code = ErrDanglingBorrow
							msg = fmt.Sprintf("cannot escape borrowed reference %q into package global", capPlace.Format(fn))
						} else if s.EscapeCallee != "" {
							msg = fmt.Sprintf("cannot pass borrowed reference %q to escaping parameter of %s", capPlace.Format(fn), s.EscapeCallee)
						}
						emit(Diagnostic{
							Code:     code,
							Severity: "error",
							Pos:      s.Pos,
							FuncName: fn.Name,
							Message:  msg,
						})
					}
					if local.Kind == ir.KindOwned {
						for _, al := range active {
							if ir.PlacesConflict(al.loan.Borrowed, capPlace) {
								emit(Diagnostic{
									Code:     ErrMoveWhileBorrowed,
									Severity: "error",
									Pos:      s.Pos,
									FuncName: fn.Name,
									Message:  fmt.Sprintf("cannot move %q into goroutine while it is borrowed", capPlace.Format(fn)),
									Notes:    loanNotes(al, pt),
								})
								break
							}
						}
						if len(capPlace.Projections) == 0 && live.IsLiveOut(pt, capPlace.Base) {
							var notes []Note
							if usePos := live.NextUsePos(fn, pt, capPlace.Base); usePos.IsValid() {
								notes = append(notes, Note{
									Pos:     usePos,
									Message: "value later used here",
								})
							}
							emit(Diagnostic{
								Code:     ErrGoroutineBorrowEscape,
								Severity: "error",
								Pos:      s.Pos,
								FuncName: fn.Name,
								Message:  fmt.Sprintf("cannot share owned value %q across goroutines; still used after spawn", capPlace.Format(fn)),
								Notes:    notes,
							})
						}
					}
				}
				for _, mutPlace := range s.Mutated {
					if int(mutPlace.Base) < 0 || int(mutPlace.Base) >= len(fn.Locals) {
						continue
					}
					if fn.Locals[mutPlace.Base].Kind == ir.KindCopy && live.IsLiveOut(pt, mutPlace.Base) {
						var notes []Note
						if usePos := live.NextUsePos(fn, pt, mutPlace.Base); usePos.IsValid() {
							notes = append(notes, Note{
								Pos:     usePos,
								Message: "value later used here",
							})
						}
						emit(Diagnostic{
							Code:     ErrGoroutineBorrowEscape,
							Severity: "error",
							Pos:      s.Pos,
							FuncName: fn.Name,
							Message:  fmt.Sprintf("cannot mutate unowned pointer/slice/map %q in goroutine while still used after spawn; wrap shared mutable state in own.Mutex[T] or own.RWMutex[T]", mutPlace.Format(fn)),
							Notes:    notes,
						})
					}
				}

			case *ir.StmtShallowCopy:
				emit(Diagnostic{
					Code:     ErrShallowCopyAlias,
					Severity: "error",
					Pos:      s.Pos,
					FuncName: fn.Name,
					Message:  fmt.Sprintf("cannot shallow-copy non-copyable inner type %q from %q; use own.With / own.WithMut or borrow a field instead", s.TypeName, s.Place.Format(fn)),
				})

			case *ir.StmtRawPtrEscape:
				emit(Diagnostic{
					Code:     ErrRawPointerEscape,
					Severity: "error",
					Pos:      s.Pos,
					FuncName: fn.Name,
					Message:  fmt.Sprintf("cannot escape raw pointer from %q; mutate fields in-place or use own.WithMut", s.Place.Format(fn)),
				})
			}

			applyLoanStmt(&cur, fn, stmt)
		}
	}

	return diags
}

// isConsumedOwnedParam reports whether a function parameter is owned/consumed
// by the callee (e.g. an own.Own[T] passed by value or a parameter declared
// with mode="move"), meaning any borrow created from it dangles on return.
func isConsumedOwnedParam(l ir.Local) bool {
	if !l.IsParam || l.IsCapturedOuter {
		return false
	}
	if l.ConsumedParam {
		return true
	}
	if l.Kind != ir.KindOwned || l.Type == nil {
		return false
	}
	if _, isPtr := types.Unalias(l.Type).(*types.Pointer); isPtr {
		return false
	}
	return true
}

// isBorrowedOwnPointer reports whether place p is a borrowed `*own.Own[T]`
// pointer — either a local borrow `p := &x` (P71) or a non-move `*own.Own[T]`
// function / `own.WithMut` callback parameter (P104) — so moving or dropping
// through `p` would destroy the caller's or outer owner behind the borrow.
// Plain pointers like `p := &y` (`*int`) return false (P105).
func isBorrowedOwnPointer(fn *ir.Function, st loanState, p ir.Place) bool {
	if int(p.Base) < 0 || int(p.Base) >= len(fn.Locals) {
		return false
	}
	baseLocal := fn.Locals[p.Base]
	// P135_b: Moving or dropping an own.Own[T] obtained via `mo.Ptr()` on
	// `own.Mut[own.Own[T]]` (`mo.*`) moves out from behind a mutable borrow.
	if len(p.Projections) == 1 && p.Projections[0].Kind == ir.ProjDeref && baseLocal.Kind == ir.KindMut {
		return true
	}
	if len(p.Projections) != 0 {
		return false
	}
	if baseLocal.Type == nil {
		return false
	}
	ptr, isPtr := types.Unalias(baseLocal.Type).(*types.Pointer)
	if !isPtr {
		return false
	}
	elemType := types.Unalias(ptr.Elem())
	// P105: Only apply to pointers whose pointee is a move-only `own.Own[T]`.
	if !ir.IsOwnType(elemType) {
		return false
	}
	// P104: Any `*own.Own[T]` parameter (unless explicitly annotated mode="move")
	// or `own.WithMut` / `own.WithMutDo` callback parameter borrows the caller's Own.
	if baseLocal.IsParam && !baseLocal.ConsumedParam {
		return true
	}
	orig := st.origins[p.Base]
	if len(orig) == 0 {
		return false
	}
	for lid := range orig {
		if int(lid) < 0 || int(lid) >= len(fn.Loans) {
			continue
		}
		loan := fn.Loans[lid]
		if borrowedType := ir.ResolvePlaceType(fn, loan.Borrowed); borrowedType != nil {
			if types.Identical(elemType, types.Unalias(borrowedType)) {
				return true
			}
		}
	}
	return false
}

func emitGlobalBorrowEscape(fn *ir.Function, st loanState, reborrowLoans map[ir.LoanID]bool, target, src ir.LocalID, pos token.Pos, emit func(Diagnostic)) {
	if int(src) < 0 || int(src) >= len(fn.Locals) || int(target) < 0 || int(target) >= len(fn.Locals) {
		return
	}
	srcOrig := st.origins[src]
	if len(srcOrig) > 0 {
		lids := make([]ir.LoanID, 0, len(srcOrig))
		for lid := range srcOrig {
			lids = append(lids, lid)
		}
		sort.Slice(lids, func(i, j int) bool { return lids[i] < lids[j] })
		for _, lid := range lids {
			if int(lid) < 0 || int(lid) >= len(fn.Loans) {
				continue
			}
			loan := fn.Loans[lid]
			if int(loan.Borrowed.Base) < 0 || int(loan.Borrowed.Base) >= len(fn.Locals) {
				continue
			}
			borrowedLocal := fn.Locals[loan.Borrowed.Base]
			if reborrowLoans[lid] && (borrowedLocal.Kind == ir.KindRef || borrowedLocal.Kind == ir.KindMut) {
				continue
			}
			if !borrowedLocal.IsGlobal {
				var notes []Note
				if loan.Pos.IsValid() {
					notes = append(notes, Note{
						Pos:     loan.Pos,
						Message: "borrow created here",
					})
				}
				emit(Diagnostic{
					Code:     ErrDanglingBorrow,
					Severity: "error",
					Pos:      pos,
					FuncName: fn.Name,
					Message:  fmt.Sprintf("cannot store borrow of %q into package global %q", loan.Borrowed.Format(fn), fn.Locals[target].Name),
					Notes:    notes,
				})
				return
			}
		}
	}
	srcLocal := fn.Locals[src]
	if !srcLocal.IsGlobal && (srcLocal.Kind == ir.KindRef || srcLocal.Kind == ir.KindMut) {
		emit(Diagnostic{
			Code:     ErrDanglingBorrow,
			Severity: "error",
			Pos:      pos,
			FuncName: fn.Name,
			Message:  fmt.Sprintf("cannot store non-static reference %q into package global %q", srcLocal.Name, fn.Locals[target].Name),
		})
	}
}
