package borrowck

import (
	"go/token"

	"github.com/uhvesta/go-borrow/ir"
)

// LivenessResult holds the results of backward CFG liveness analysis.
type LivenessResult struct {
	LiveIn   map[ir.Point]map[ir.LocalID]struct{}
	LiveOut  map[ir.Point]map[ir.LocalID]struct{}
	BlockIn  map[ir.BlockID]map[ir.LocalID]struct{}
	BlockOut map[ir.BlockID]map[ir.LocalID]struct{}
}

// IsLiveIn reports whether local is live immediately before the statement at p.
func (l *LivenessResult) IsLiveIn(p ir.Point, id ir.LocalID) bool {
	if l == nil {
		return false
	}
	_, ok := l.LiveIn[p][id]
	return ok
}

// IsLiveOut reports whether local is live immediately after the statement at p.
func (l *LivenessResult) IsLiveOut(p ir.Point, id ir.LocalID) bool {
	if l == nil {
		return false
	}
	_, ok := l.LiveOut[p][id]
	return ok
}

// NextUsePos returns the source position of the nearest subsequent use of id
// reachable after point p (stopping along paths where id is killed).
func (l *LivenessResult) NextUsePos(fn *ir.Function, p ir.Point, id ir.LocalID) token.Pos {
	if fn == nil || int(p.Block) < 0 || int(p.Block) >= len(fn.Blocks) {
		return token.NoPos
	}

	// First scan remaining statements in the same block after p.StmtIdx.
	blk := fn.Blocks[p.Block]
	for i := p.StmtIdx + 1; i < len(blk.Stmts); i++ {
		uses, kills := stmtUseKill(blk.Stmts[i])
		if containsLocal(uses, id) {
			return blk.Stmts[i].Position()
		}
		if containsLocal(kills, id) {
			return token.NoPos
		}
	}

	// BFS across successor blocks.
	if blk.Term == nil {
		return token.NoPos
	}
	visited := make(map[ir.BlockID]bool)
	queue := append([]ir.BlockID(nil), blk.Term.Successors()...)
	for len(queue) > 0 {
		bid := queue[0]
		queue = queue[1:]
		if visited[bid] || int(bid) < 0 || int(bid) >= len(fn.Blocks) {
			continue
		}
		visited[bid] = true

		b := fn.Blocks[bid]
		killed := false
		for _, stmt := range b.Stmts {
			uses, kills := stmtUseKill(stmt)
			if containsLocal(uses, id) {
				return stmt.Position()
			}
			if containsLocal(kills, id) {
				killed = true
				break
			}
		}
		if !killed && b.Term != nil {
			queue = append(queue, b.Term.Successors()...)
		}
	}

	return token.NoPos
}

// LastUsePos returns the greatest valid source position where id is used in fn.
func (l *LivenessResult) LastUsePos(fn *ir.Function, id ir.LocalID) token.Pos {
	if fn == nil {
		return token.NoPos
	}
	var last token.Pos
	for _, b := range fn.Blocks {
		for _, stmt := range b.Stmts {
			uses, _ := stmtUseKill(stmt)
			if containsLocal(uses, id) {
				if pos := stmt.Position(); pos.IsValid() && pos > last {
					last = pos
				}
			}
		}
	}
	return last
}

// computeLiveness runs a standard backward fixed-point dataflow analysis on fn.
func computeLiveness(fn *ir.Function) *LivenessResult {
	res := &LivenessResult{
		LiveIn:   make(map[ir.Point]map[ir.LocalID]struct{}),
		LiveOut:  make(map[ir.Point]map[ir.LocalID]struct{}),
		BlockIn:  make(map[ir.BlockID]map[ir.LocalID]struct{}, len(fn.Blocks)),
		BlockOut: make(map[ir.BlockID]map[ir.LocalID]struct{}, len(fn.Blocks)),
	}

	for _, b := range fn.Blocks {
		res.BlockIn[b.ID] = make(map[ir.LocalID]struct{})
		res.BlockOut[b.ID] = make(map[ir.LocalID]struct{})
	}

	changed := true
	for changed {
		changed = false
		for i := len(fn.Blocks) - 1; i >= 0; i-- {
			b := fn.Blocks[i]

			// BlockOut = union of BlockIn of all successors.
			out := make(map[ir.LocalID]struct{})
			if b.Term != nil {
				for _, succ := range b.Term.Successors() {
					if int(succ) >= 0 && int(succ) < len(fn.Blocks) {
						for id := range res.BlockIn[succ] {
							out[id] = struct{}{}
						}
					}
				}
			}
			res.BlockOut[b.ID] = out

			// Propagate backward through statements in the block.
			cur := copyLocalSet(out)
			for j := len(b.Stmts) - 1; j >= 0; j-- {
				pt := ir.Point{Block: b.ID, StmtIdx: j}
				res.LiveOut[pt] = copyLocalSet(cur)

				uses, kills := stmtUseKill(b.Stmts[j])
				for _, k := range kills {
					delete(cur, k)
				}
				for _, u := range uses {
					cur[u] = struct{}{}
				}

				res.LiveIn[pt] = copyLocalSet(cur)
			}

			if !localSetEqual(res.BlockIn[b.ID], cur) {
				res.BlockIn[b.ID] = cur
				changed = true
			}
		}
	}

	return res
}

// stmtUseKill returns the locals used and killed by a single IR statement.
func stmtUseKill(stmt ir.Stmt) (uses []ir.LocalID, kills []ir.LocalID) {
	switch s := stmt.(type) {
	case *ir.StmtAssign:
		if !s.InitOnly {
			uses = append(uses, s.Source.Base)
		}
		if len(s.Target.Projections) == 0 {
			kills = append(kills, s.Target.Base)
		} else {
			uses = append(uses, s.Target.Base)
		}
	case *ir.StmtInit:
		if len(s.Target.Projections) == 0 {
			kills = append(kills, s.Target.Base)
		} else {
			uses = append(uses, s.Target.Base)
		}
	case *ir.StmtBorrow:
		uses = append(uses, s.Borrowed.Base)
		kills = append(kills, s.Target)
	case *ir.StmtReborrow:
		uses = append(uses, s.Source)
		if !s.Merge {
			kills = append(kills, s.Target)
		}
	case *ir.StmtRead:
		uses = append(uses, s.Place.Base)
	case *ir.StmtWrite:
		uses = append(uses, s.Place.Base)
	case *ir.StmtDrop:
		uses = append(uses, s.Place.Base)
	case *ir.StmtMove:
		uses = append(uses, s.Place.Base)
	case *ir.StmtSpawn:
		for _, c := range s.Captured {
			uses = append(uses, c.Base)
		}
	case *ir.StmtReturn:
		for _, v := range s.Values {
			uses = append(uses, v.Base)
		}
	case *ir.StmtStorageDead:
		kills = append(kills, s.Local)
	case *ir.StmtShallowCopy:
		uses = append(uses, s.Place.Base)
	case *ir.StmtRawPtrEscape:
		uses = append(uses, s.Place.Base)
	}
	return uses, kills
}

func containsLocal(list []ir.LocalID, id ir.LocalID) bool {
	for _, x := range list {
		if x == id {
			return true
		}
	}
	return false
}

func copyLocalSet(src map[ir.LocalID]struct{}) map[ir.LocalID]struct{} {
	dst := make(map[ir.LocalID]struct{}, len(src))
	for k := range src {
		dst[k] = struct{}{}
	}
	return dst
}

func localSetEqual(a, b map[ir.LocalID]struct{}) bool {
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
