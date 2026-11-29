package borrowck

import (
	"fmt"
	"go/token"
	"sort"

	"github.com/uhvesta/go-borrow/ir"
)

type initStatus uint8

const (
	statusUninit initStatus = iota
	statusInit
	statusMoved
	statusMaybeMoved
)

type placeState struct {
	status    initStatus
	mayBeLive bool // true if initialized and unmoved along at least one path
	place     ir.Place
	pos       token.Pos
	reason    string
}

type moveState struct {
	places       map[string]placeState
	deferredDrop map[ir.LocalID]bool
}

func newMoveState() moveState {
	return moveState{
		places:       make(map[string]placeState),
		deferredDrop: make(map[ir.LocalID]bool),
	}
}

func cloneMoveState(s moveState) moveState {
	dst := moveState{
		places:       make(map[string]placeState, len(s.places)),
		deferredDrop: make(map[ir.LocalID]bool, len(s.deferredDrop)),
	}
	for k, v := range s.places {
		dst.places[k] = v
	}
	for k, v := range s.deferredDrop {
		dst.deferredDrop[k] = v
	}
	return dst
}

func moveStateEqual(a, b moveState) bool {
	if len(a.places) != len(b.places) || len(a.deferredDrop) != len(b.deferredDrop) {
		return false
	}
	for k, va := range a.places {
		vb, ok := b.places[k]
		if !ok || va.status != vb.status || va.mayBeLive != vb.mayBeLive || va.pos != vb.pos || va.reason != vb.reason {
			return false
		}
	}
	for k, va := range a.deferredDrop {
		if vb, ok := b.deferredDrop[k]; !ok || va != vb {
			return false
		}
	}
	return true
}

func isLocalMayBeLive(s moveState, id ir.LocalID) bool {
	ps, ok := s.places[ir.LocalPlace(id).Key()]
	return ok && ps.mayBeLive
}

func joinMoveState(a, b moveState) moveState {
	res := newMoveState()

	// Union of all tracked places.
	keys := make(map[string]struct{}, len(a.places)+len(b.places))
	for k := range a.places {
		keys[k] = struct{}{}
	}
	for k := range b.places {
		keys[k] = struct{}{}
	}

	for k := range keys {
		sa, okA := a.places[k]
		sb, okB := b.places[k]
		if !okA {
			sa = placeState{status: statusUninit, place: sb.place}
		}
		if !okB {
			sb = placeState{status: statusUninit, place: sa.place}
		}
		res.places[k] = joinPlaceState(sa, sb)
	}

	// Join deferred drops: a local is covered by a deferred drop if every path
	// on which it is initialized has deferred it (and at least one path did).
	deferIDs := make(map[ir.LocalID]struct{}, len(a.deferredDrop)+len(b.deferredDrop))
	for id := range a.deferredDrop {
		deferIDs[id] = struct{}{}
	}
	for id := range b.deferredDrop {
		deferIDs[id] = struct{}{}
	}
	for id := range deferIDs {
		aCovered := a.deferredDrop[id] || !isLocalMayBeLive(a, id)
		bCovered := b.deferredDrop[id] || !isLocalMayBeLive(b, id)
		if aCovered && bCovered && (a.deferredDrop[id] || b.deferredDrop[id]) {
			res.deferredDrop[id] = true
		}
	}

	return res
}

func joinPlaceState(a, b placeState) placeState {
	mayLive := a.mayBeLive || b.mayBeLive

	if a.status == b.status {
		out := a
		if a.status == statusMoved || a.status == statusMaybeMoved {
			// Prefer deterministic earlier valid position.
			if b.pos.IsValid() && (!a.pos.IsValid() || b.pos < a.pos) {
				out = b
			}
		}
		out.mayBeLive = mayLive
		return out
	}

	// Any join involving MaybeMoved yields MaybeMoved.
	if a.status == statusMaybeMoved {
		out := a
		out.mayBeLive = mayLive
		return out
	}
	if b.status == statusMaybeMoved {
		out := b
		out.mayBeLive = mayLive
		return out
	}

	// Moved joined with Init or Uninit yields MaybeMoved, preserving move info.
	if a.status == statusMoved {
		return placeState{
			status:    statusMaybeMoved,
			mayBeLive: mayLive,
			place:     a.place,
			pos:       a.pos,
			reason:    a.reason,
		}
	}
	if b.status == statusMoved {
		return placeState{
			status:    statusMaybeMoved,
			mayBeLive: mayLive,
			place:     b.place,
			pos:       b.pos,
			reason:    b.reason,
		}
	}

	// Init joined with Uninit -> Init (we do not report uninit reads).
	if a.status == statusInit {
		out := a
		out.mayBeLive = mayLive
		return out
	}
	out := b
	out.mayBeLive = mayLive
	return out
}

func markInit(s *moveState, p ir.Place) {
	if len(p.Projections) == 0 {
		// Re-initializing the whole local clears sub-place states and prior deferred drop.
		for k, ps := range s.places {
			if ps.place.Base == p.Base && len(ps.place.Projections) > 0 {
				delete(s.places, k)
			}
		}
		delete(s.deferredDrop, p.Base)
	}
	s.places[p.Key()] = placeState{
		status:    statusInit,
		mayBeLive: true,
		place:     p,
	}
}

func markMoved(s *moveState, p ir.Place, pos token.Pos, reason string) {
	// Remove any sub-places covered by p so p governs them.
	for k, ps := range s.places {
		if k != p.Key() && p.IsPrefixOf(ps.place) {
			delete(s.places, k)
		}
	}
	s.places[p.Key()] = placeState{
		status:    statusMoved,
		mayBeLive: false,
		place:     p,
		pos:       pos,
		reason:    reason,
	}
}

func findMovedConflict(s moveState, p ir.Place) (placeState, bool) {
	if ps, ok := s.places[p.Key()]; ok {
		if ps.status == statusMoved || ps.status == statusMaybeMoved {
			return ps, true
		}
	}
	keys := make([]string, 0, len(s.places))
	for k := range s.places {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		ps := s.places[k]
		if ps.status != statusMoved && ps.status != statusMaybeMoved {
			continue
		}
		if ir.PlacesConflict(ps.place, p) {
			return ps, true
		}
	}
	return placeState{}, false
}

func isOwnedLocal(fn *ir.Function, id ir.LocalID) bool {
	return int(id) >= 0 && int(id) < len(fn.Locals) && fn.Locals[id].Kind == ir.KindOwned
}

func applyMoveStmt(s *moveState, fn *ir.Function, stmt ir.Stmt) {
	switch st := stmt.(type) {
	case *ir.StmtInit:
		markInit(s, st.Target)
	case *ir.StmtAssign:
		if !st.InitOnly && st.IsMove {
			markMoved(s, st.Source, st.Pos, "moved")
		}
		if len(st.Target.Projections) == 0 {
			markInit(s, st.Target)
		}
	case *ir.StmtMove:
		reason := st.Reason
		if reason == "" {
			reason = "moved"
		}
		markMoved(s, st.Place, st.Pos, reason)
	case *ir.StmtDrop:
		if st.Deferred {
			s.deferredDrop[st.Place.Base] = true
		} else {
			reason := st.Reason
			if reason == "" {
				reason = "dropped"
			}
			markMoved(s, st.Place, st.Pos, reason)
		}
	case *ir.StmtBorrow:
		markInit(s, ir.LocalPlace(st.Target))
	case *ir.StmtReborrow:
		markInit(s, ir.LocalPlace(st.Target))
	case *ir.StmtReturn:
		for _, v := range st.Values {
			if isOwnedLocal(fn, v.Base) {
				markMoved(s, v, st.Pos, "returned")
			}
		}
	case *ir.StmtStorageDead:
		for k, ps := range s.places {
			if ps.place.Base == st.Local {
				delete(s.places, k)
			}
		}
		delete(s.deferredDrop, st.Local)
	}
}

// checkMoves runs Pass 2: forward CFG move, initialization, and must-drop analysis.
func checkMoves(fn *ir.Function, opts Options) []Diagnostic {
	if fn == nil || len(fn.Blocks) == 0 {
		return nil
	}

	// Build entry state: parameters start Initialized.
	entryState := newMoveState()
	for _, l := range fn.Locals {
		if l.IsParam {
			markInit(&entryState, ir.LocalPlace(l.ID))
		}
	}

	blockIn := make(map[ir.BlockID]moveState, len(fn.Blocks))
	blockOut := make(map[ir.BlockID]moveState, len(fn.Blocks))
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

		var in moveState
		if bid == fn.Entry {
			in = cloneMoveState(entryState)
			// Also merge any back-edges into entry if present.
			for _, pred := range b.Preds {
				if visited[pred] {
					in = joinMoveState(in, blockOut[pred])
				}
			}
		} else {
			first := true
			for _, pred := range b.Preds {
				if !visited[pred] {
					continue
				}
				if first {
					in = cloneMoveState(blockOut[pred])
					first = false
				} else {
					in = joinMoveState(in, blockOut[pred])
				}
			}
			if first {
				continue
			}
		}

		if visited[bid] && moveStateEqual(blockIn[bid], in) {
			continue
		}

		blockIn[bid] = in
		cur := cloneMoveState(in)
		for _, stmt := range b.Stmts {
			applyMoveStmt(&cur, fn, stmt)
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

	// Phase 2: Single diagnostic checking pass after fixed-point convergence.
	type diagKey struct {
		code string
		pos  token.Pos
	}
	seen := make(map[diagKey]bool)
	seenLeakLocal := make(map[ir.LocalID]bool)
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

	makeMoveNote := func(ps placeState) []Note {
		if !ps.pos.IsValid() {
			return nil
		}
		reason := ps.reason
		if reason == "" {
			reason = "moved"
		}
		prefix := "value"
		if ps.status == statusMaybeMoved {
			prefix = "value possibly"
		}
		return []Note{{
			Pos:     ps.pos,
			Message: fmt.Sprintf("%s %s here", prefix, reason),
		}}
	}

	checkOverwriteMustDrop := func(cur moveState, target ir.Place, pos token.Pos) {
		if !opts.StrictDrops || len(target.Projections) > 0 {
			return
		}
		if int(target.Base) < 0 || int(target.Base) >= len(fn.Locals) {
			return
		}
		l := fn.Locals[target.Base]
		if !l.MustDrop || l.IsParam || l.IsTemp {
			return
		}
		if isLocalMayBeLive(cur, l.ID) && !cur.deferredDrop[l.ID] {
			name := l.Name
			if name == "" {
				name = fmt.Sprintf("_%d", l.ID)
			}
			emit(Diagnostic{
				Code:     ErrMustDropLeak,
				Severity: "error",
				Pos:      pos,
				FuncName: fn.Name,
				Message:  fmt.Sprintf("cannot overwrite unclosed resource %q before closing, dropping, moving, or returning it", name),
			})
		}
	}

	for _, b := range fn.Blocks {
		if !visited[b.ID] {
			continue
		}
		cur := cloneMoveState(blockIn[b.ID])

		for _, stmt := range b.Stmts {
			switch st := stmt.(type) {
			case *ir.StmtInit:
				checkOverwriteMustDrop(cur, st.Target, st.Pos)
			case *ir.StmtAssign:
				if !st.InitOnly {
					if ps, moved := findMovedConflict(cur, st.Source); moved {
						if st.IsMove {
							emit(Diagnostic{
								Code:     ErrDoubleMove,
								Severity: "error",
								Pos:      st.Pos,
								FuncName: fn.Name,
								Message:  fmt.Sprintf("cannot move %q: value was already %s", st.Source.Format(fn), moveVerb(ps)),
								Notes:    makeMoveNote(ps),
							})
						} else {
							emit(Diagnostic{
								Code:     ErrUseAfterMove,
								Severity: "error",
								Pos:      st.Pos,
								FuncName: fn.Name,
								Message:  fmt.Sprintf("use of moved value %q", st.Source.Format(fn)),
								Notes:    makeMoveNote(ps),
							})
						}
					}
					if !(len(st.Source.Projections) == 0 && st.Source.Base == st.Target.Base) {
						checkOverwriteMustDrop(cur, st.Target, st.Pos)
					}
				}
			case *ir.StmtMove:
				if ps, moved := findMovedConflict(cur, st.Place); moved {
					emit(Diagnostic{
						Code:     ErrDoubleMove,
						Severity: "error",
						Pos:      st.Pos,
						FuncName: fn.Name,
						Message:  fmt.Sprintf("cannot move %q: value was already %s", st.Place.Format(fn), moveVerb(ps)),
						Notes:    makeMoveNote(ps),
					})
				}
			case *ir.StmtDrop:
				if ps, moved := findMovedConflict(cur, st.Place); moved {
					if st.Deferred {
						emit(Diagnostic{
							Code:     ErrUseAfterMove,
							Severity: "error",
							Pos:      st.Pos,
							FuncName: fn.Name,
							Message:  fmt.Sprintf("use of moved value %q in deferred drop", st.Place.Format(fn)),
							Notes:    makeMoveNote(ps),
						})
					} else {
						emit(Diagnostic{
							Code:     ErrDoubleMove,
							Severity: "error",
							Pos:      st.Pos,
							FuncName: fn.Name,
							Message:  fmt.Sprintf("cannot drop %q: value was already %s", st.Place.Format(fn), moveVerb(ps)),
							Notes:    makeMoveNote(ps),
						})
					}
				}
			case *ir.StmtRead:
				if ps, moved := findMovedConflict(cur, st.Place); moved {
					emit(Diagnostic{
						Code:     ErrUseAfterMove,
						Severity: "error",
						Pos:      st.Pos,
						FuncName: fn.Name,
						Message:  fmt.Sprintf("use of moved value %q", st.Place.Format(fn)),
						Notes:    makeMoveNote(ps),
					})
				}
			case *ir.StmtWrite:
				if ps, moved := findMovedConflict(cur, st.Place); moved {
					emit(Diagnostic{
						Code:     ErrUseAfterMove,
						Severity: "error",
						Pos:      st.Pos,
						FuncName: fn.Name,
						Message:  fmt.Sprintf("cannot mutate moved value %q", st.Place.Format(fn)),
						Notes:    makeMoveNote(ps),
					})
				}
			case *ir.StmtBorrow:
				if ps, moved := findMovedConflict(cur, st.Borrowed); moved {
					emit(Diagnostic{
						Code:     ErrUseAfterMove,
						Severity: "error",
						Pos:      st.Pos,
						FuncName: fn.Name,
						Message:  fmt.Sprintf("cannot borrow moved value %q", st.Borrowed.Format(fn)),
						Notes:    makeMoveNote(ps),
					})
				}
			case *ir.StmtReturn:
				for _, v := range st.Values {
					if ps, moved := findMovedConflict(cur, v); moved {
						emit(Diagnostic{
							Code:     ErrUseAfterMove,
							Severity: "error",
							Pos:      st.Pos,
							FuncName: fn.Name,
							Message:  fmt.Sprintf("cannot return moved value %q", v.Format(fn)),
							Notes:    makeMoveNote(ps),
						})
					}
				}
			}

			applyMoveStmt(&cur, fn, stmt)
		}

		// Check MustDrop locals at TermReturn blocks when StrictDrops is enabled.
		if opts.StrictDrops {
			if _, isRet := b.Term.(*ir.TermReturn); isRet {
				for _, l := range fn.Locals {
					if !l.MustDrop || l.IsParam || seenLeakLocal[l.ID] {
						continue
					}
					if isLocalMayBeLive(cur, l.ID) && !cur.deferredDrop[l.ID] {
						seenLeakLocal[l.ID] = true
						pos := l.Pos
						if !pos.IsValid() {
							pos = fn.Pos
						}
						name := l.Name
						if name == "" {
							name = fmt.Sprintf("_%d", l.ID)
						}
						var notes []Note
						if ps, ok := cur.places[ir.LocalPlace(l.ID).Key()]; ok && ps.status == statusMaybeMoved {
							notes = makeMoveNote(ps)
						}
						diags = append(diags, Diagnostic{
							Code:     ErrMustDropLeak,
							Severity: "error",
							Pos:      pos,
							FuncName: fn.Name,
							Message:  fmt.Sprintf("owned resource %q must be closed, dropped, moved, or returned on every exit path", name),
							Notes:    notes,
						})
					}
				}
			}
		}
	}

	return diags
}

func moveVerb(ps placeState) string {
	verb := ps.reason
	if verb == "" {
		verb = "moved"
	}
	if ps.status == statusMaybeMoved {
		return "possibly " + verb
	}
	return verb
}
