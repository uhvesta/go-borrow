package ir

import (
	"fmt"
	"strings"
)

// FormatFunction renders a human-readable dump of the CFG IR for debugging and CLI inspection.
func FormatFunction(fn *Function) string {
	var b strings.Builder
	fmt.Fprintf(&b, "fn %s {\n", fn.Name)
	for _, loc := range fn.Locals {
		flags := ""
		if loc.IsParam {
			flags += " [param]"
		}
		if loc.MustDrop {
			flags += " [must_drop]"
		}
		typeStr := "<untyped>"
		if loc.Type != nil {
			typeStr = loc.Type.String()
		}
		fmt.Fprintf(&b, "  local _%d (%s): %s [%s]%s\n", loc.ID, loc.Name, typeStr, loc.Kind, flags)
	}
	for _, bb := range fn.Blocks {
		fmt.Fprintf(&b, "\n  bb%d (%s):\n", bb.ID, bb.Label)
		for i, stmt := range bb.Stmts {
			fmt.Fprintf(&b, "    [%d] %s\n", i, FormatStmt(fn, stmt))
		}
		fmt.Fprintf(&b, "    -> %s\n", FormatTerm(bb.Term))
	}
	b.WriteString("}\n")
	return b.String()
}

// FormatStmt renders a single IR statement.
func FormatStmt(fn *Function, stmt Stmt) string {
	switch s := stmt.(type) {
	case *StmtInit:
		return fmt.Sprintf("init %s", s.Target.Format(fn))
	case *StmtAssign:
		op := "copy"
		if s.IsMove {
			op = "move"
		}
		return fmt.Sprintf("%s = %s %s", s.Target.Format(fn), op, s.Source.Format(fn))
	case *StmtBorrow:
		return fmt.Sprintf("%s = &%s %s (loan L%d)", LocalPlace(s.Target).Format(fn), s.Kind, s.Borrowed.Format(fn), s.LoanID)
	case *StmtReborrow:
		return fmt.Sprintf("%s = reborrow(%s) %s (loan L%d)", LocalPlace(s.Target).Format(fn), s.Kind, LocalPlace(s.Source).Format(fn), s.LoanID)
	case *StmtRead:
		return fmt.Sprintf("read %s", s.Place.Format(fn))
	case *StmtWrite:
		return fmt.Sprintf("write %s", s.Place.Format(fn))
	case *StmtDrop:
		tag := "drop"
		if s.Deferred {
			tag = "defer_drop"
		}
		if s.Reason != "" {
			return fmt.Sprintf("%s %s (%s)", tag, s.Place.Format(fn), s.Reason)
		}
		return fmt.Sprintf("%s %s", tag, s.Place.Format(fn))
	case *StmtMove:
		if s.Reason != "" {
			return fmt.Sprintf("move %s (%s)", s.Place.Format(fn), s.Reason)
		}
		return fmt.Sprintf("move %s", s.Place.Format(fn))
	case *StmtSpawn:
		parts := make([]string, len(s.Captured))
		for i, p := range s.Captured {
			parts[i] = p.Format(fn)
		}
		return fmt.Sprintf("spawn [%s]", strings.Join(parts, ", "))
	case *StmtReturn:
		parts := make([]string, len(s.Values))
		for i, p := range s.Values {
			parts[i] = p.Format(fn)
		}
		return fmt.Sprintf("return (%s)", strings.Join(parts, ", "))
	case *StmtStorageDead:
		return fmt.Sprintf("storage_dead %s", LocalPlace(s.Local).Format(fn))
	case *StmtShallowCopy:
		return fmt.Sprintf("shallow_copy %s (%s)", s.Place.Format(fn), s.TypeName)
	case *StmtRawPtrEscape:
		return fmt.Sprintf("raw_ptr_escape %s", s.Place.Format(fn))
	case *StmtGenericBoundError:
		return fmt.Sprintf("generic_bound_error %s[%s=%s]", s.FuncName, s.TypeParam, s.TypeArg)
	default:
		return fmt.Sprintf("<%T>", stmt)
	}
}

// FormatTerm renders a BasicBlock terminator.
func FormatTerm(term Terminator) string {
	switch t := term.(type) {
	case nil:
		return "<nil>"
	case *TermGoto:
		return fmt.Sprintf("goto bb%d", t.Target)
	case *TermBranch:
		return fmt.Sprintf("branch bb%d, bb%d", t.True, t.False)
	case *TermSwitch:
		parts := make([]string, len(t.Targets))
		for i, id := range t.Targets {
			parts[i] = fmt.Sprintf("bb%d", id)
		}
		return fmt.Sprintf("switch [%s]", strings.Join(parts, ", "))
	case *TermReturn:
		return "return"
	case *TermUnreachable:
		return "unreachable"
	default:
		return fmt.Sprintf("<%T>", term)
	}
}
