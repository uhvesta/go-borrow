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

type deferredPlaceDrop struct {
	place  ir.Place
	reason string
}

type moveState struct {
	places                map[string]placeState
	deferredDrop          map[ir.LocalID]bool
	deferredDropPlaces    map[string]bool              // projected places covered by a defer (e.g. defer b.F1.Close())
	mayDeferredDrop       map[ir.LocalID]string        // non-empty deferred drop reason when a defer drop may run on exit
	mayDeferredDropPlaces map[string]deferredPlaceDrop // projected places with a scheduled deferred drop (P101)
	deferredByRef         map[ir.LocalID]string        // deferred drop from a closure or ptr-recv value struct capturing local by reference
	spawnedByRef          map[ir.LocalID]token.Pos
	aliases               map[ir.LocalID]map[ir.LocalID]struct{}
}

func newMoveState() moveState {
	return moveState{
		places:                make(map[string]placeState),
		deferredDrop:          make(map[ir.LocalID]bool),
		deferredDropPlaces:    make(map[string]bool),
		mayDeferredDrop:       make(map[ir.LocalID]string),
		mayDeferredDropPlaces: make(map[string]deferredPlaceDrop),
		deferredByRef:         make(map[ir.LocalID]string),
		spawnedByRef:          make(map[ir.LocalID]token.Pos),
		aliases:               make(map[ir.LocalID]map[ir.LocalID]struct{}),
	}
}

func cloneMoveState(s moveState) moveState {
	dst := moveState{
		places:                make(map[string]placeState, len(s.places)),
		deferredDrop:          make(map[ir.LocalID]bool, len(s.deferredDrop)),
		deferredDropPlaces:    make(map[string]bool, len(s.deferredDropPlaces)),
		mayDeferredDrop:       make(map[ir.LocalID]string, len(s.mayDeferredDrop)),
		mayDeferredDropPlaces: make(map[string]deferredPlaceDrop, len(s.mayDeferredDropPlaces)),
		deferredByRef:         make(map[ir.LocalID]string, len(s.deferredByRef)),
		spawnedByRef:          make(map[ir.LocalID]token.Pos, len(s.spawnedByRef)),
		aliases:               make(map[ir.LocalID]map[ir.LocalID]struct{}, len(s.aliases)),
	}
	for k, v := range s.places {
		dst.places[k] = v
	}
	for k, v := range s.deferredDrop {
		dst.deferredDrop[k] = v
	}
	for k, v := range s.deferredDropPlaces {
		dst.deferredDropPlaces[k] = v
	}
	for k, v := range s.mayDeferredDrop {
		dst.mayDeferredDrop[k] = v
	}
	for k, v := range s.mayDeferredDropPlaces {
		dst.mayDeferredDropPlaces[k] = v
	}
	for k, v := range s.deferredByRef {
		dst.deferredByRef[k] = v
	}
	for k, v := range s.spawnedByRef {
		dst.spawnedByRef[k] = v
	}
	for k, set := range s.aliases {
		dst.aliases[k] = copyLocalSet(set)
	}
	return dst
}

func moveStateEqual(a, b moveState) bool {
	if len(a.places) != len(b.places) || len(a.deferredDrop) != len(b.deferredDrop) || len(a.deferredDropPlaces) != len(b.deferredDropPlaces) || len(a.mayDeferredDrop) != len(b.mayDeferredDrop) || len(a.mayDeferredDropPlaces) != len(b.mayDeferredDropPlaces) || len(a.deferredByRef) != len(b.deferredByRef) || len(a.spawnedByRef) != len(b.spawnedByRef) || len(a.aliases) != len(b.aliases) {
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
	for k, va := range a.deferredDropPlaces {
		if vb, ok := b.deferredDropPlaces[k]; !ok || va != vb {
			return false
		}
	}
	for k, va := range a.mayDeferredDrop {
		if vb, ok := b.mayDeferredDrop[k]; !ok || va != vb {
			return false
		}
	}
	for k, va := range a.mayDeferredDropPlaces {
		if vb, ok := b.mayDeferredDropPlaces[k]; !ok || va.reason != vb.reason {
			return false
		}
	}
	for k, va := range a.deferredByRef {
		if vb, ok := b.deferredByRef[k]; !ok || va != vb {
			return false
		}
	}
	for k, va := range a.spawnedByRef {
		if vb, ok := b.spawnedByRef[k]; !ok || va != vb {
			return false
		}
	}
	for k, setA := range a.aliases {
		setB, ok := b.aliases[k]
		if !ok || !localSetEqual(setA, setB) {
			return false
		}
	}
	return true
}

func isLocalMayBeLive(s moveState, id ir.LocalID) bool {
	ps, ok := s.places[ir.LocalPlace(id).Key()]
	return ok && ps.mayBeLive
}

func isPlaceKeyMayBeLive(s moveState, key string) bool {
	ps, ok := s.places[key]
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
	deferPlaceKeys := make(map[string]struct{}, len(a.deferredDropPlaces)+len(b.deferredDropPlaces))
	for k := range a.deferredDropPlaces {
		deferPlaceKeys[k] = struct{}{}
	}
	for k := range b.deferredDropPlaces {
		deferPlaceKeys[k] = struct{}{}
	}
	for k := range deferPlaceKeys {
		aCov := a.deferredDropPlaces[k] || !isPlaceKeyMayBeLive(a, k)
		bCov := b.deferredDropPlaces[k] || !isPlaceKeyMayBeLive(b, k)
		if aCov && bCov && (a.deferredDropPlaces[k] || b.deferredDropPlaces[k]) {
			res.deferredDropPlaces[k] = true
		}
	}
	for id, v := range a.mayDeferredDrop {
		if v != "" {
			res.mayDeferredDrop[id] = v
		}
	}
	for id, v := range b.mayDeferredDrop {
		if v != "" && res.mayDeferredDrop[id] == "" {
			res.mayDeferredDrop[id] = v
		}
	}
	for k, v := range a.mayDeferredDropPlaces {
		res.mayDeferredDropPlaces[k] = v
	}
	for k, v := range b.mayDeferredDropPlaces {
		if _, ok := res.mayDeferredDropPlaces[k]; !ok {
			res.mayDeferredDropPlaces[k] = v
		}
	}
	for id, v := range a.deferredByRef {
		if v != "" {
			res.deferredByRef[id] = v
		}
	}
	for id, v := range b.deferredByRef {
		if v != "" && res.deferredByRef[id] == "" {
			res.deferredByRef[id] = v
		}
	}
	for id, pos := range a.spawnedByRef {
		res.spawnedByRef[id] = pos
	}
	for id, pos := range b.spawnedByRef {
		if _, ok := res.spawnedByRef[id]; !ok {
			res.spawnedByRef[id] = pos
		}
	}
	for id, set := range a.aliases {
		res.aliases[id] = copyLocalSet(set)
	}
	for id, set := range b.aliases {
		if _, ok := res.aliases[id]; !ok {
			res.aliases[id] = copyLocalSet(set)
		} else {
			for peer := range set {
				res.aliases[id][peer] = struct{}{}
			}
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

func clearAliases(s *moveState, id ir.LocalID) {
	peers, ok := s.aliases[id]
	if !ok {
		return
	}
	for peer := range peers {
		if pset, exists := s.aliases[peer]; exists {
			delete(pset, id)
			if len(pset) == 0 {
				delete(s.aliases, peer)
			}
		}
	}
	delete(s.aliases, id)
}

func addAlias(s *moveState, dst, src ir.LocalID) {
	if dst == src {
		return
	}
	group := []ir.LocalID{src}
	for peer := range s.aliases[src] {
		if peer != dst {
			group = append(group, peer)
		}
	}
	if _, ok := s.aliases[dst]; !ok {
		s.aliases[dst] = make(map[ir.LocalID]struct{}, len(group))
	}
	for _, member := range group {
		s.aliases[dst][member] = struct{}{}
		if _, ok := s.aliases[member]; !ok {
			s.aliases[member] = make(map[ir.LocalID]struct{}, 1)
		}
		s.aliases[member][dst] = struct{}{}
	}
}

func markInit(s *moveState, p ir.Place) {
	// Clear any descendant sub-places covered by p (e.g. reinitializing `o.In`
	// after `o.In.A.Drop()`, P86).
	for k, ps := range s.places {
		if k != p.Key() && p.IsPrefixOf(ps.place) {
			delete(s.places, k)
			delete(s.deferredDropPlaces, k)
			delete(s.mayDeferredDropPlaces, k)
		}
	}
	if len(p.Projections) == 0 {
		// Re-initializing the whole local clears prior value-captured deferred
		// drops. A by-reference closure or ptr-recv value-struct defer still
		// observes the reassigned variable on exit, so keep mayDeferredDrop.
		if s.deferredByRef[p.Base] == "" {
			delete(s.deferredDrop, p.Base)
			delete(s.mayDeferredDrop, p.Base)
		} else {
			s.deferredDrop[p.Base] = true
			s.mayDeferredDrop[p.Base] = s.deferredByRef[p.Base]
		}
		clearAliases(s, p.Base)
	} else {
		delete(s.deferredDropPlaces, p.Key())
		delete(s.mayDeferredDropPlaces, p.Key())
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

func isOwnedOrMutLocal(fn *ir.Function, id ir.LocalID) bool {
	if int(id) < 0 || int(id) >= len(fn.Locals) {
		return false
	}
	k := fn.Locals[id].Kind
	return k == ir.KindOwned || k == ir.KindMut
}

func applyMoveStmt(s *moveState, fn *ir.Function, stmt ir.Stmt) {
	switch st := stmt.(type) {
	case *ir.StmtInit:
		if st.IsNil {
			markMoved(s, st.Target, st.Pos, "assigned nil")
		} else {
			markInit(s, st.Target)
		}
	case *ir.StmtAssign:
		if !st.InitOnly && st.IsMove {
			markMoved(s, st.Source, st.Pos, "moved")
		}
		if len(st.Target.Projections) == 0 || st.Target.Projections[len(st.Target.Projections)-1].Kind == ir.ProjField {
			markInit(s, st.Target)
		}
		if !st.InitOnly && !st.IsMove && st.Source.Base != st.Target.Base {
			if int(st.Source.Base) >= 0 && int(st.Source.Base) < len(fn.Locals) && fn.Locals[st.Source.Base].HasRef {
				addAlias(s, st.Target.Base, st.Source.Base)
			}
		}
	case *ir.StmtMove:
		reason := st.Reason
		if reason == "" {
			reason = "moved"
		}
		markMoved(s, st.Place, st.Pos, reason)
		if (st.Reason == "own.NewShared()" || st.Reason == "own.New()" || st.Reason == "own.NewMutex()" || st.Reason == "own.NewRWMutex()" || st.Reason == "Set()" || st.Reason == "Replace()") && len(st.Place.Projections) == 0 {
			if peers, ok := s.aliases[st.Place.Base]; ok {
				peerIDs := make([]ir.LocalID, 0, len(peers))
				for pid := range peers {
					peerIDs = append(peerIDs, pid)
				}
				sort.Slice(peerIDs, func(i, j int) bool { return peerIDs[i] < peerIDs[j] })
				for _, pid := range peerIDs {
					markMoved(s, ir.LocalPlace(pid), st.Pos, "aliased by "+st.Reason)
				}
			}
		}
	case *ir.StmtDrop:
		if st.Deferred {
			reason := st.Reason
			if reason == "" {
				reason = "defer drop"
			}
			if len(st.Place.Projections) == 0 {
				if !st.Conditional {
					s.deferredDrop[st.Place.Base] = true
				}
				s.mayDeferredDrop[st.Place.Base] = reason
				if st.ByRefCapture {
					s.deferredByRef[st.Place.Base] = reason
				}
			} else {
				if !st.Conditional {
					s.deferredDropPlaces[st.Place.Key()] = true
				}
				s.mayDeferredDropPlaces[st.Place.Key()] = deferredPlaceDrop{
					place:  st.Place,
					reason: reason,
				}
			}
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
			if isOwnedOrMutLocal(fn, v.Base) {
				markMoved(s, v, st.Pos, "returned")
			}
		}
	case *ir.StmtSpawn:
		if !st.ViaChannel && st.EscapeCallee == "" {
			for _, capPlace := range st.Captured {
				if len(capPlace.Projections) > 0 {
					// P83: Moving a disjoint struct field into `go consume(p.A)`
					// moves only that field so sibling `p.B` remains usable.
					markMoved(s, capPlace, st.Pos, "go call")
				} else if isOwnedLocal(fn, capPlace.Base) {
					// Ownership transferred to the spawned goroutine satisfies MustDrop
					// while loanck reports E009 if the caller uses capPlace afterward.
					s.deferredDrop[capPlace.Base] = true
				}
			}
			for _, byRef := range st.ByRefCaptured {
				s.spawnedByRef[byRef.Base] = st.Pos
			}
		}
	case *ir.StmtStorageDead:
		for k, ps := range s.places {
			if ps.place.Base == st.Local {
				delete(s.places, k)
				delete(s.deferredDropPlaces, k)
				delete(s.mayDeferredDropPlaces, k)
			}
		}
		for k, dp := range s.mayDeferredDropPlaces {
			if dp.place.Base == st.Local {
				delete(s.mayDeferredDropPlaces, k)
			}
		}
		delete(s.deferredDrop, st.Local)
		delete(s.mayDeferredDrop, st.Local)
		delete(s.deferredByRef, st.Local)
		delete(s.spawnedByRef, st.Local)
		clearAliases(s, st.Local)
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
		if !l.MustDrop || (l.IsParam && !l.ConsumedParam) || l.IsTemp {
			return
		}
		if isLocalMayBeLive(cur, l.ID) && (!cur.deferredDrop[l.ID] || cur.deferredByRef[l.ID] != "") {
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

	checkSpawnedByRefWrite := func(cur moveState, target ir.Place, pos token.Pos) {
		if spawnPos, ok := cur.spawnedByRef[target.Base]; ok {
			var notes []Note
			if spawnPos.IsValid() {
				notes = append(notes, Note{
					Pos:     spawnPos,
					Message: "captured by reference in goroutine here",
				})
			}
			emit(Diagnostic{
				Code:     ErrGoroutineBorrowEscape,
				Severity: "error",
				Pos:      pos,
				FuncName: fn.Name,
				Message:  fmt.Sprintf("cannot mutate or reassign %q after capturing it by reference in a goroutine", target.Format(fn)),
				Notes:    notes,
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
				checkSpawnedByRefWrite(cur, st.Target, st.Pos)
				checkOverwriteMustDrop(cur, st.Target, st.Pos)
			case *ir.StmtAssign:
				checkSpawnedByRefWrite(cur, st.Target, st.Pos)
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
					if st.IsMove && cur.mayDeferredDrop[st.Source.Base] != "" {
						emit(Diagnostic{
							Code:     ErrUseAfterMove,
							Severity: "error",
							Pos:      st.Pos,
							FuncName: fn.Name,
							Message:  fmt.Sprintf("cannot move %q: a deferred drop will close it on function exit", st.Source.Format(fn)),
						})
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
				} else if findDeferredDropConflict(cur, st.Place) != "" {
					emit(Diagnostic{
						Code:     ErrUseAfterMove,
						Severity: "error",
						Pos:      st.Pos,
						FuncName: fn.Name,
						Message:  fmt.Sprintf("cannot move %q: a deferred drop will close it on function exit", st.Place.Format(fn)),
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
				} else if defReason := findDeferredDropConflict(cur, st.Place); defReason != "" && !isIdempotentDeferRollbackCommit(defReason, st.Reason) {
					emit(Diagnostic{
						Code:     ErrDoubleMove,
						Severity: "error",
						Pos:      st.Pos,
						FuncName: fn.Name,
						Message:  fmt.Sprintf("cannot drop %q: a deferred drop is already scheduled", st.Place.Format(fn)),
					})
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
				checkSpawnedByRefWrite(cur, st.Place, st.Pos)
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
			case *ir.StmtReborrow:
				srcPlace := ir.LocalPlace(st.Source)
				for _, f := range st.Fields {
					srcPlace = srcPlace.WithField(f)
				}
				if ps, moved := findMovedConflict(cur, srcPlace); moved {
					emit(Diagnostic{
						Code:     ErrUseAfterMove,
						Severity: "error",
						Pos:      st.Pos,
						FuncName: fn.Name,
						Message:  fmt.Sprintf("cannot reborrow moved value %q", srcPlace.Format(fn)),
						Notes:    makeMoveNote(ps),
					})
				}
			case *ir.StmtSpawn:
				for _, capPlace := range st.Captured {
					if ps, moved := findMovedConflict(cur, capPlace); moved {
						emit(Diagnostic{
							Code:     ErrUseAfterMove,
							Severity: "error",
							Pos:      st.Pos,
							FuncName: fn.Name,
							Message:  fmt.Sprintf("cannot capture moved value %q in goroutine", capPlace.Format(fn)),
							Notes:    makeMoveNote(ps),
						})
					} else if !st.ViaChannel && st.EscapeCallee == "" && cur.mayDeferredDrop[capPlace.Base] != "" {
						emit(Diagnostic{
							Code:     ErrGoroutineBorrowEscape,
							Severity: "error",
							Pos:      st.Pos,
							FuncName: fn.Name,
							Message:  fmt.Sprintf("cannot capture %q in goroutine while a deferred drop will close it on return", capPlace.Format(fn)),
						})
					}
				}
			case *ir.StmtGenericBoundError:
				switch st.Kind {
				case ir.GenericCopyRequired:
					emit(Diagnostic{
						Code:     ErrDoubleMove,
						Severity: "error",
						Pos:      st.Pos,
						FuncName: fn.Name,
						Message:  fmt.Sprintf("cannot instantiate generic function %q with non-copyable type %q: type parameter %q is duplicated", st.FuncName, st.TypeArg, st.TypeParam),
					})
				case ir.GenericValueCopyRequired:
					emit(Diagnostic{
						Code:     ErrShallowCopyAlias,
						Severity: "error",
						Pos:      st.Pos,
						FuncName: fn.Name,
						Message:  fmt.Sprintf("cannot instantiate generic function %q with non-copyable type %q: type parameter %q is shallow-copied via Deref/Get", st.FuncName, st.TypeArg, st.TypeParam),
					})
				case ir.GenericMustDropLeak:
					if opts.StrictDrops {
						emit(Diagnostic{
							Code:     ErrMustDropLeak,
							Severity: "error",
							Pos:      st.Pos,
							FuncName: fn.Name,
							Message:  fmt.Sprintf("cannot pass must-drop resource %q to generic function %q: type parameter %q is dropped without closing", st.TypeArg, st.FuncName, st.TypeParam),
						})
					}
				case ir.GenericStaticRequired:
					emit(Diagnostic{
						Code:     ErrGoroutineBorrowEscape,
						Severity: "error",
						Pos:      st.Pos,
						FuncName: fn.Name,
						Message:  fmt.Sprintf("cannot instantiate generic function %q with borrowed type %q: type parameter %q escapes to a global, channel, or goroutine", st.FuncName, st.TypeArg, st.TypeParam),
					})
				}
			case *ir.StmtStorageDead:
				if opts.StrictDrops && int(st.Local) >= 0 && int(st.Local) < len(fn.Locals) {
					l := fn.Locals[st.Local]
					if l.MustDrop && (!l.IsParam || l.ConsumedParam) && !l.IsTemp && isLocalMayBeLive(cur, l.ID) && !cur.deferredDrop[l.ID] && !seenLeakLocal[l.ID] {
						seenLeakLocal[l.ID] = true
						name := l.Name
						if name == "" {
							name = fmt.Sprintf("_%d", l.ID)
						}
						emit(Diagnostic{
							Code:     ErrMustDropLeak,
							Severity: "error",
							Pos:      st.Pos,
							FuncName: fn.Name,
							Message:  fmt.Sprintf("unclosed resource %q: must be closed, dropped, moved, or returned before leaving scope", name),
						})
					}
				}
			case *ir.StmtReturn:
				retState := cloneMoveState(cur)
				for _, v := range st.Values {
					if ps, moved := findMovedConflict(retState, v); moved {
						if ps.status == statusMoved && (ps.reason == "unacquired on error path" || ps.reason == "assigned nil") {
							continue
						}
						if ps.reason == "returned" && ps.pos == st.Pos {
							emit(Diagnostic{
								Code:     ErrDoubleMove,
								Severity: "error",
								Pos:      st.Pos,
								FuncName: fn.Name,
								Message:  fmt.Sprintf("cannot return %q more than once", v.Format(fn)),
								Notes:    makeMoveNote(ps),
							})
						} else {
							emit(Diagnostic{
								Code:     ErrUseAfterMove,
								Severity: "error",
								Pos:      st.Pos,
								FuncName: fn.Name,
								Message:  fmt.Sprintf("cannot return moved value %q", v.Format(fn)),
								Notes:    makeMoveNote(ps),
							})
						}
						continue
					}
					if findDeferredDropConflict(cur, v) != "" {
						emit(Diagnostic{
							Code:     ErrUseAfterMove,
							Severity: "error",
							Pos:      st.Pos,
							FuncName: fn.Name,
							Message:  fmt.Sprintf("cannot return %q because a deferred drop will close it before returning to caller", v.Format(fn)),
						})
						continue
					}
					if isOwnedOrMutLocal(fn, v.Base) {
						markMoved(&retState, v, st.Pos, "returned")
					}
				}
			}

			applyMoveStmt(&cur, fn, stmt)
		}

		// Check MustDrop locals, consumed MustDrop parameters, and struct fields at TermReturn blocks.
		if opts.StrictDrops {
			if _, isRet := b.Term.(*ir.TermReturn); isRet {
				for _, l := range fn.Locals {
					if l.IsParam && !l.ConsumedParam {
						continue
					}
					if l.MustDrop && !seenLeakLocal[l.ID] {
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
					for _, fieldName := range l.MustDropFields {
						fp := ir.LocalPlace(l.ID).WithField(fieldName)
						if isPlaceKeyMayBeLive(cur, fp.Key()) && !cur.deferredDrop[l.ID] && !cur.deferredDropPlaces[fp.Key()] {
							pos := l.Pos
							if !pos.IsValid() {
								pos = fn.Pos
							}
							emit(Diagnostic{
								Code:     ErrMustDropLeak,
								Severity: "error",
								Pos:      pos,
								FuncName: fn.Name,
								Message:  fmt.Sprintf("owned resource %q must be closed, dropped, moved, or returned on every exit path", fp.Format(fn)),
							})
						}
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

// isIdempotentDeferRollbackCommit recognizes Go's idiomatic `defer tx.Rollback()`
// followed by `tx.Commit()`, where Rollback is a documented no-op after Commit.
func isIdempotentDeferRollbackCommit(deferReason, explicitReason string) bool {
	return deferReason == "defer Rollback()" && explicitReason == "Commit()"
}

// findDeferredDropConflict returns the deferred drop reason if place p (or a
// prefix/descendant of p) already has a scheduled deferred drop (P101).
func findDeferredDropConflict(s moveState, p ir.Place) string {
	if r := s.mayDeferredDrop[p.Base]; r != "" {
		return r
	}
	if dp, ok := s.mayDeferredDropPlaces[p.Key()]; ok && dp.reason != "" {
		return dp.reason
	}
	for _, dp := range s.mayDeferredDropPlaces {
		if dp.reason != "" && ir.PlacesConflict(dp.place, p) {
			return dp.reason
		}
	}
	return ""
}
