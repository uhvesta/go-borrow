package ir

import (
	"fmt"
	"go/token"
	"go/types"
	"strings"
)

// LocalID uniquely identifies a local variable or temporary within a Function.
type LocalID int

// BlockID uniquely identifies a BasicBlock within a Function.
type BlockID int

// LoanID uniquely identifies a borrow creation site within a Function.
type LoanID int

// OwnershipKind classifies the ownership semantics of a local variable.
type OwnershipKind uint8

const (
	KindCopy   OwnershipKind = iota // Freely copyable value (primitives, copy structs, etc.)
	KindOwned                       // Move-only owned value (own.Own[T] or schema-owned type)
	KindRef                         // Shared immutable borrow (own.Ref[T] or schema-returned ref)
	KindMut                         // Exclusive mutable borrow (own.Mut[T] or schema-returned mut)
	KindShared                      // Thread-safe shared handle (own.Shared[T] or schema-shared type)
)

func (k OwnershipKind) String() string {
	switch k {
	case KindCopy:
		return "copy"
	case KindOwned:
		return "owned"
	case KindRef:
		return "ref"
	case KindMut:
		return "mut"
	case KindShared:
		return "shared"
	default:
		return "unknown"
	}
}

// BorrowKind distinguishes shared (immutable) borrows from exclusive (mutable) borrows.
type BorrowKind uint8

const (
	BorrowShared BorrowKind = iota
	BorrowMut
)

func (k BorrowKind) String() string {
	if k == BorrowMut {
		return "mut"
	}
	return "shared"
}

// Local represents a variable, parameter, or compiler-introduced temporary in a Function.
type Local struct {
	ID             LocalID
	Name           string
	Type           types.Type
	Kind           OwnershipKind
	IsParam         bool
	IsGlobal        bool // true for package-level global variables (requires 'static borrows)
	IsCapturedOuter bool // true for outer variables captured by a closure
	ConsumedParam   bool // true when parameter is declared mode="move" (callee consumes it)
	IsTemp         bool
	MustDrop       bool
	MustDropFields []string // struct fields initialized with locally-acquired MustDrop resources
	HasRef         bool     // true for copy-kind locals whose Go type contains a slice/map/ptr/chan/func/interface
	IsContainer    bool     // true for local structs/slices/maps/arrays holding Ref/Mut values (not a read-only ref handle itself)
	DropMethods    []string
	Pos            token.Pos
}

// ProjectionKind classifies a step along a Place access path.
type ProjectionKind uint8

const (
	ProjField ProjectionKind = iota
	ProjDeref
	ProjIndex
)

// Projection is a single access-path step (struct field, pointer deref, or slice/array index).
type Projection struct {
	Kind  ProjectionKind
	Field string // valid when Kind == ProjField
}

// Place represents a concrete memory location (base local + optional projections).
type Place struct {
	Base        LocalID
	Projections []Projection
}

// LocalPlace constructs a Place with no projections.
func LocalPlace(id LocalID) Place {
	return Place{Base: id}
}

// WithField returns a new Place with a field projection appended.
func (p Place) WithField(name string) Place {
	projs := make([]Projection, len(p.Projections)+1)
	copy(projs, p.Projections)
	projs[len(p.Projections)] = Projection{Kind: ProjField, Field: name}
	return Place{Base: p.Base, Projections: projs}
}

// WithDeref returns a new Place with a dereference projection appended.
func (p Place) WithDeref() Place {
	projs := make([]Projection, len(p.Projections)+1)
	copy(projs, p.Projections)
	projs[len(p.Projections)] = Projection{Kind: ProjDeref}
	return Place{Base: p.Base, Projections: projs}
}

// WithIndex returns a new Place with an index projection appended.
func (p Place) WithIndex() Place {
	projs := make([]Projection, len(p.Projections)+1)
	copy(projs, p.Projections)
	projs[len(p.Projections)] = Projection{Kind: ProjIndex}
	return Place{Base: p.Base, Projections: projs}
}

// Key returns a canonical string representation suitable as a map key.
func (p Place) Key() string {
	var b strings.Builder
	fmt.Fprintf(&b, "_%d", p.Base)
	for _, proj := range p.Projections {
		switch proj.Kind {
		case ProjField:
			b.WriteByte('.')
			b.WriteString(proj.Field)
		case ProjDeref:
			b.WriteString(".*")
		case ProjIndex:
			b.WriteString("[]")
		}
	}
	return b.String()
}

// Format returns a human-readable representation using local names from fn.
func (p Place) Format(fn *Function) string {
	name := fmt.Sprintf("_%d", p.Base)
	if fn != nil && int(p.Base) >= 0 && int(p.Base) < len(fn.Locals) {
		if fn.Locals[p.Base].Name != "" {
			name = fn.Locals[p.Base].Name
		}
	}
	var b strings.Builder
	b.WriteString(name)
	for _, proj := range p.Projections {
		switch proj.Kind {
		case ProjField:
			b.WriteByte('.')
			b.WriteString(proj.Field)
		case ProjDeref:
			b.WriteString(".*")
		case ProjIndex:
			b.WriteString("[_]")
		}
	}
	return b.String()
}

// PlacesConflict reports whether two places refer to overlapping memory locations.
// Disjoint struct fields (e.g. s.A and s.B) do NOT conflict.
// Index projections conservatively conflict with each other on the same prefix.
func PlacesConflict(a, b Place) bool {
	if a.Base != b.Base {
		return false
	}
	minLen := len(a.Projections)
	if len(b.Projections) < minLen {
		minLen = len(b.Projections)
	}
	for i := 0; i < minLen; i++ {
		pa, pb := a.Projections[i], b.Projections[i]
		if pa.Kind != pb.Kind {
			// Different projection kinds on the same prefix conservatively conflict.
			return true
		}
		if pa.Kind == ProjField && pa.Field != pb.Field {
			return false
		}
	}
	// One is a prefix of the other (or equal).
	return true
}

// IsPrefixOf reports whether a is a prefix of (or equal to) b.
func (a Place) IsPrefixOf(b Place) bool {
	if a.Base != b.Base || len(a.Projections) > len(b.Projections) {
		return false
	}
	for i := range a.Projections {
		if a.Projections[i] != b.Projections[i] {
			return false
		}
	}
	return true
}

// Point uniquely locates a statement within a Function's CFG.
type Point struct {
	Block   BlockID
	StmtIdx int
}

// Loan records metadata for a borrow created in a Function.
type Loan struct {
	ID       LoanID
	Kind     BorrowKind
	Borrowed Place
	Target   LocalID
	Point    Point
	Pos      token.Pos
}

// Stmt is a single CFG statement in a BasicBlock.
type Stmt interface {
	stmtNode()
	Position() token.Pos
}

// StmtAssign represents `Target = Source` (either a move, copy, or reference alias).
type StmtAssign struct {
	Target   Place
	Source   Place
	IsMove   bool
	InitOnly bool // true for initial declaration from a fresh rvalue (e.g. own.New(...))
	Pos      token.Pos
}

func (*StmtAssign) stmtNode()           {}
func (s *StmtAssign) Position() token.Pos { return s.Pos }

// StmtInit initializes Target with a fresh owned/copy value (e.g., own.New, os.Open, literal).
// When IsNil is true, Target is assigned nil (overwriting any live resource without creating a new live handle).
type StmtInit struct {
	Target Place
	IsNil  bool
	Pos    token.Pos
}

func (*StmtInit) stmtNode()           {}
func (s *StmtInit) Position() token.Pos { return s.Pos }

// StmtBorrow creates a shared or mutable loan of Borrowed, binding it to Target.
type StmtBorrow struct {
	LoanID   LoanID
	Target   LocalID
	Borrowed Place
	Kind     BorrowKind
	Pos      token.Pos
}

func (*StmtBorrow) stmtNode()           {}
func (s *StmtBorrow) Position() token.Pos { return s.Pos }

// StmtReborrow derives a new borrow Target from an existing borrow Source (e.g. r.Reborrow(), m.AsRef()).
// When Merge is true, the derived loans are unioned into Target's existing origins rather than replacing them.
// When DerefInner is true (e.g. Ref[Ref[T]].Deref(), Own[Ref[T]].Get()), only inner borrow origins
// are propagated without tying Target to a loan on Source's immediate container.
type StmtReborrow struct {
	LoanID       LoanID
	Target       LocalID
	Source       LocalID
	Fields       []string // optional projected field path on Source (e.g. BorrowFieldMut(m.ReborrowMut(), &p.In.A))
	Kind         BorrowKind
	Merge        bool
	DerefInner   bool
	WriteThrough bool // propagate Source's borrow origins into Target's borrowed owners & reject escaping local borrows into params (P95/P96)
	Pos          token.Pos
}

func (*StmtReborrow) stmtNode()           {}
func (s *StmtReborrow) Position() token.Pos { return s.Pos }

// StmtRead records a direct read of Place.
type StmtRead struct {
	Place Place
	Pos   token.Pos
}

func (*StmtRead) stmtNode()           {}
func (s *StmtRead) Position() token.Pos { return s.Pos }

// StmtWrite records a direct mutation of Place.
type StmtWrite struct {
	Place Place
	Pos   token.Pos
}

func (*StmtWrite) stmtNode()           {}
func (s *StmtWrite) Position() token.Pos { return s.Pos }

// StmtDrop consumes or closes Place (e.g., Drop(), Close(), or deferred Close()).
type StmtDrop struct {
	Place        Place
	Explicit     bool
	Deferred     bool
	ByRefCapture bool // true when deferred via closure or pointer-receiver on value struct capturing variable by reference
	Conditional  bool // true when deferred drop only executes conditionally (flags double-drop without satisfying MustDrop, P101)
	Reason       string
	Pos          token.Pos
}

func (*StmtDrop) stmtNode()           {}
func (s *StmtDrop) Position() token.Pos { return s.Pos }

// StmtMove consumes Place (e.g., passed by value as Own[T] or moved into a move-receiver method).
type StmtMove struct {
	Place  Place
	Reason string
	Pos    token.Pos
}

func (*StmtMove) stmtNode()           {}
func (s *StmtMove) Position() token.Pos { return s.Pos }

// StmtSpawn represents a `go` statement, channel send (ViaChannel), or call to
// a schema parameter with escapes=true (EscapeCallee) that escapes places.
type StmtSpawn struct {
	Captured      []Place
	ByRefCaptured []Place // owned locals captured by reference in `go func() { ... }()` (cannot be reassigned after spawn)
	Mutated       []Place // unowned raw pointers/slices/maps mutated inside the spawned goroutine
	ViaChannel    bool
	EscapeCallee  string
	Pos           token.Pos
}

func (*StmtSpawn) stmtNode()           {}
func (s *StmtSpawn) Position() token.Pos { return s.Pos }

// StmtReturn returns values from the function (used to detect dangling borrows of locals).
type StmtReturn struct {
	Values []Place
	Pos    token.Pos
}

func (*StmtReturn) stmtNode()           {}
func (s *StmtReturn) Position() token.Pos { return s.Pos }

// StmtStorageDead marks the end of a local's lexical scope.
type StmtStorageDead struct {
	Local LocalID
	Pos   token.Pos
}

func (*StmtStorageDead) stmtNode()           {}
func (s *StmtStorageDead) Position() token.Pos { return s.Pos }

// StmtShallowCopy records a shallow value copy of a non-copyable inner type
// (containing a slice, map, pointer, chan, func, or interface) from an Own/Ref/Mut handle.
type StmtShallowCopy struct {
	Place    Place
	TypeName string
	Pos      token.Pos
}

func (*StmtShallowCopy) stmtNode()           {}
func (s *StmtShallowCopy) Position() token.Pos { return s.Pos }

// StmtRawPtrEscape records an escaping raw pointer extracted via Mut[T].Ptr().
type StmtRawPtrEscape struct {
	Place Place
	Pos   token.Pos
}

func (*StmtRawPtrEscape) stmtNode()           {}
func (s *StmtRawPtrEscape) Position() token.Pos { return s.Pos }

// GenericBoundKind classifies a violated ownership requirement at a generic instantiation.
type GenericBoundKind uint8

const (
	GenericCopyRequired      GenericBoundKind = iota // Generic body duplicates/copies type parameter
	GenericMustDropLeak                              // Generic body drops/ignores must-drop type parameter
	GenericValueCopyRequired                         // Generic body shallow-copies type parameter out of Own/Ref/Mut/Shared via Deref/Get
	GenericStaticRequired                            // Generic body escapes type parameter to a package global, channel, or goroutine
)

// StmtGenericBoundError records a generic instantiation whose concrete type argument
// violates the copyability or drop requirement inferred from the generic function body.
type StmtGenericBoundError struct {
	Kind      GenericBoundKind
	FuncName  string
	TypeParam string
	TypeArg   string
	Pos       token.Pos
}

func (*StmtGenericBoundError) stmtNode()           {}
func (s *StmtGenericBoundError) Position() token.Pos { return s.Pos }

// Terminator ends a BasicBlock and specifies control-flow successors.
type Terminator interface {
	termNode()
	Successors() []BlockID
}

// TermGoto transfers control unconditionally to Target.
type TermGoto struct {
	Target BlockID
}

func (*TermGoto) termNode()              {}
func (t *TermGoto) Successors() []BlockID { return []BlockID{t.Target} }

// TermBranch transfers control conditionally to True or False.
type TermBranch struct {
	True  BlockID
	False BlockID
}

func (*TermBranch) termNode()              {}
func (t *TermBranch) Successors() []BlockID { return []BlockID{t.True, t.False} }

// TermSwitch transfers control to one of multiple targets.
type TermSwitch struct {
	Targets []BlockID
}

func (*TermSwitch) termNode()              {}
func (t *TermSwitch) Successors() []BlockID { return t.Targets }

// TermReturn exits the function normally.
type TermReturn struct{}

func (*TermReturn) termNode()              {}
func (t *TermReturn) Successors() []BlockID { return nil }

// TermUnreachable marks unreachable control flow (e.g. after panic).
type TermUnreachable struct{}

func (*TermUnreachable) termNode()              {}
func (t *TermUnreachable) Successors() []BlockID { return nil }

// BasicBlock is a straight-line sequence of statements ending in a Terminator.
type BasicBlock struct {
	ID    BlockID
	Label string
	Stmts []Stmt
	Term  Terminator
	Preds []BlockID
}

// Function is the CFG IR representation of a single Go function or method.
type Function struct {
	Name                  string
	Pos                   token.Pos
	Fset                  *token.FileSet
	Locals                []Local
	Blocks                []*BasicBlock
	Loans                 []Loan
	Entry                 BlockID
	DeclaredReturnOrigins map[int]LocalID // return index -> declared borrows_from receiver/param LocalID
	DeclaredReturnMut     map[int]bool    // return index -> declared returns=mut (cannot upgrade ref param/receiver)
	IsSingleCallClosure   bool            // true for IIFE or scoped callback closures invoked at most once
}

// NewFunction initializes a Function with an entry basic block.
func NewFunction(name string, pos token.Pos, fset *token.FileSet) *Function {
	fn := &Function{
		Name:  name,
		Pos:   pos,
		Fset:  fset,
		Entry: 0,
	}
	fn.NewBlock("entry")
	return fn
}

// NewLocal adds a local variable and returns its LocalID.
func (f *Function) NewLocal(l Local) LocalID {
	l.ID = LocalID(len(f.Locals))
	f.Locals = append(f.Locals, l)
	return l.ID
}

// NewBlock creates a new BasicBlock and returns its BlockID.
func (f *Function) NewBlock(label string) BlockID {
	id := BlockID(len(f.Blocks))
	f.Blocks = append(f.Blocks, &BasicBlock{
		ID:    id,
		Label: label,
	})
	return id
}

// AddLoan registers a loan and returns its LoanID.
func (f *Function) AddLoan(l Loan) LoanID {
	l.ID = LoanID(len(f.Loans))
	f.Loans = append(f.Loans, l)
	return l.ID
}

// BuildPredecessors populates Preds on every BasicBlock from block terminators.
func (f *Function) BuildPredecessors() {
	for _, b := range f.Blocks {
		b.Preds = nil
	}
	for _, b := range f.Blocks {
		if b.Term == nil {
			continue
		}
		for _, succ := range b.Term.Successors() {
			if int(succ) >= 0 && int(succ) < len(f.Blocks) {
				f.Blocks[succ].Preds = append(f.Blocks[succ].Preds, b.ID)
			}
		}
	}
}

// ContainsRefType reports whether t is or recursively contains a Go reference
// type (slice, map, pointer, chan, func, interface, or unsafe.Pointer) whose
// shallow value copy would create an untracked alias to shared mutable state.
// Primitives (including string), type parameters, and structs/arrays composed
// solely of value types return false.
func ContainsRefType(t types.Type) bool {
	return containsRefTypeVisited(t, make(map[types.Type]bool))
}

func containsRefTypeVisited(t types.Type, visited map[types.Type]bool) bool {
	if t == nil {
		return false
	}
	t = types.Unalias(t)
	if _, isTP := t.(*types.TypeParam); isTP {
		return false
	}
	if visited[t] {
		return false
	}
	visited[t] = true

	switch u := t.Underlying().(type) {
	case *types.Slice, *types.Map, *types.Pointer, *types.Chan, *types.Signature, *types.Interface:
		return true
	case *types.Basic:
		return u.Kind() == types.UnsafePointer
	case *types.Array:
		return containsRefTypeVisited(u.Elem(), visited)
	case *types.Tuple:
		for i := 0; i < u.Len(); i++ {
			if containsRefTypeVisited(u.At(i).Type(), visited) {
				return true
			}
		}
		return false
	case *types.Struct:
		for i := 0; i < u.NumFields(); i++ {
			if containsRefTypeVisited(u.Field(i).Type(), visited) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// TypeCanHoldBorrow reports whether a value of type t can carry a borrow origin
// (e.g. own.Ref, own.Mut, raw slice/map/pointer/interface/func, or a wrapper/struct
// containing one). Pure owned handles like own.Own[int] or own.Own[[]int] return
// false because their inner data is owned, not borrowed from a sibling field (P107).
func TypeCanHoldBorrow(t types.Type) bool {
	return typeCanHoldBorrowVisited(t, make(map[types.Type]bool))
}

func typeCanHoldBorrowVisited(t types.Type, visited map[types.Type]bool) bool {
	if t == nil {
		return false
	}
	t = types.Unalias(t)
	if visited[t] {
		return false
	}
	visited[t] = true
	if named, ok := t.(*types.Named); ok {
		if pkgPath, typeName, _ := namedTypeInfo(named); isOwnPkgPath(pkgPath) {
			switch typeName {
			case "Ref", "Mut":
				return true
			case "Own", "Shared", "Mutex", "RWMutex":
				if named.TypeArgs() != nil && named.TypeArgs().Len() > 0 {
					return typeCanHoldBorrowVisited(named.TypeArgs().At(0), visited)
				}
				return false
			}
		}
		if named.TypeArgs() != nil {
			for i := 0; i < named.TypeArgs().Len(); i++ {
				if typeCanHoldBorrowVisited(named.TypeArgs().At(i), visited) {
					return true
				}
			}
		}
	}
	switch u := t.Underlying().(type) {
	case *types.Slice, *types.Map, *types.Pointer, *types.Chan, *types.Signature, *types.Interface:
		return true
	case *types.Basic:
		return u.Kind() == types.UnsafePointer
	case *types.Array:
		return typeCanHoldBorrowVisited(u.Elem(), visited)
	case *types.Struct:
		for i := 0; i < u.NumFields(); i++ {
			if typeCanHoldBorrowVisited(u.Field(i).Type(), visited) {
				return true
			}
		}
	case *types.Tuple:
		for i := 0; i < u.Len(); i++ {
			if typeCanHoldBorrowVisited(u.At(i).Type(), visited) {
				return true
			}
		}
	}
	return false
}

// IsOwnType reports whether t is `own.Own[T]` (not a pointer to it).
func IsOwnType(t types.Type) bool {
	if t == nil {
		return false
	}
	pkgPath, typeName, isPtr := namedTypeInfo(types.Unalias(t))
	return !isPtr && isOwnPkgPath(pkgPath) && typeName == "Own"
}
