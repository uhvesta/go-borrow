package ir

import (
	"fmt"
	"go/ast"
	"go/token"
	"sort"
	"strconv"
	"strings"

	"github.com/uhvesta/go-borrow/schema"
)

// ExtractDirectives scans Go AST files for inline `//borrow:` (or `// borrow:`)
// doc comment directives on type, function, and method declarations, validates
// them, and merges the resulting specifications into reg under pkgPath.
//
// Supported directives:
//
// On type declarations (`type Foo ...`):
//
//	//borrow:owned [must_drop] [drop=Close[,Rollback]]
//	//borrow:copy
//	//borrow:shared
//
// On function and method declarations (`func Foo(...)` / `func (r *T) Bar(...)`):
//
//	//borrow:[recv=ref|mut|move|copy] [params=mode1,mode2,...] [returns=ret1,ret2,...]
//
// A trailing `...` on the last parameter mode (e.g. `params=copy,ref...`) marks
// that parameter as variadic. Return entries may specify a borrow origin using
// `<mode>:receiver` or `<mode>:param:<index>` (e.g. `returns=ref:param:0,copy`).
func ExtractDirectives(pkgPath string, files []*ast.File, reg *schema.Registry) error {
	if reg == nil {
		return fmt.Errorf("extracting directives: schema registry is nil")
	}
	f, err := ParseDirectives(pkgPath, files)
	if err != nil {
		return err
	}
	if len(f.Packages) == 0 {
		return nil
	}
	tomlBytes := encodeSchemaFileTOML(f)
	if err := reg.LoadTOMLBytes(tomlBytes); err != nil {
		return fmt.Errorf("merging extracted directives for %q: %w", pkgPath, err)
	}
	return nil
}

// ExtractFileDirectives is a convenience wrapper around ExtractDirectives for a
// single AST file.
func ExtractFileDirectives(pkgPath string, file *ast.File, reg *schema.Registry) error {
	if file == nil {
		return nil
	}
	return ExtractDirectives(pkgPath, []*ast.File{file}, reg)
}

// ParseDirectives extracts and validates inline `//borrow:` doc comment
// directives from files into a schema.File for pkgPath. If no directives are
// present, the returned File has an empty Packages map.
func ParseDirectives(pkgPath string, files []*ast.File) (*schema.File, error) {
	pkgSpec := schema.PackageSpec{
		Types:     make(map[string]schema.TypeSpec),
		Functions: make(map[string]schema.FuncSpec),
		Methods:   make(map[string]schema.FuncSpec),
	}

	for _, file := range files {
		if file == nil {
			continue
		}
		for _, decl := range file.Decls {
			switch d := decl.(type) {
			case *ast.GenDecl:
				if d.Tok != token.TYPE {
					continue
				}
				if err := extractTypeDeclDirectives(pkgPath, d, &pkgSpec); err != nil {
					return nil, err
				}
			case *ast.FuncDecl:
				if err := extractFuncDeclDirectives(pkgPath, d, &pkgSpec); err != nil {
					return nil, err
				}
			}
		}
	}

	out := &schema.File{
		Version:  "1",
		Packages: make(map[string]schema.PackageSpec),
	}
	if len(pkgSpec.Types) == 0 && len(pkgSpec.Functions) == 0 && len(pkgSpec.Methods) == 0 {
		return out, nil
	}
	if strings.TrimSpace(pkgPath) == "" {
		return nil, fmt.Errorf("extracting directives: package path must not be empty")
	}
	out.Packages[pkgPath] = pkgSpec
	if err := schema.Validate(out); err != nil {
		return nil, err
	}
	return out, nil
}

func extractTypeDeclDirectives(pkgPath string, gd *ast.GenDecl, pkgSpec *schema.PackageSpec) error {
	groupTokens := directiveTokens(gd.Doc)
	if len(gd.Specs) > 1 && len(groupTokens) > 0 {
		return fmt.Errorf("package %q: //borrow: directive on grouped type declaration must be placed on individual type specs", pkgPath)
	}

	for _, spec := range gd.Specs {
		ts, ok := spec.(*ast.TypeSpec)
		if !ok || ts.Name == nil {
			continue
		}
		var tokens []string
		if len(gd.Specs) == 1 {
			tokens = append(tokens, groupTokens...)
		}
		tokens = append(tokens, directiveTokens(ts.Doc)...)
		if len(tokens) == 0 {
			continue
		}
		typeSpec, err := parseTypeDirective(pkgPath, ts.Name.Name, tokens)
		if err != nil {
			return err
		}
		pkgSpec.Types[ts.Name.Name] = typeSpec
	}
	return nil
}

func extractFuncDeclDirectives(pkgPath string, fd *ast.FuncDecl, pkgSpec *schema.PackageSpec) error {
	if fd == nil || fd.Name == nil {
		return nil
	}
	tokens := directiveTokens(fd.Doc)
	if len(tokens) == 0 {
		return nil
	}

	isMethod := fd.Recv != nil && len(fd.Recv.List) > 0
	name := funcName(fd)
	label := "func " + name
	if isMethod {
		label = "method " + name
	}

	fs, err := parseFuncDirective(pkgPath, label, tokens, isMethod)
	if err != nil {
		return err
	}
	if isMethod {
		pkgSpec.Methods[name] = fs
	} else {
		pkgSpec.Functions[name] = fs
	}
	return nil
}

// directiveTokens extracts all whitespace-separated directive tokens from
// `//borrow:...` or `// borrow:...` lines within cg.
func directiveTokens(cg *ast.CommentGroup) []string {
	if cg == nil {
		return nil
	}
	var tokens []string
	for _, c := range cg.List {
		if c == nil || !strings.HasPrefix(c.Text, "//") {
			continue
		}
		body := strings.TrimLeft(c.Text[2:], " \t")
		if !strings.HasPrefix(body, "borrow:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(body, "borrow:"))
		if payload == "" {
			continue
		}
		tokens = append(tokens, strings.Fields(payload)...)
	}
	return tokens
}

func parseTypeDirective(pkgPath, typeName string, tokens []string) (schema.TypeSpec, error) {
	var ts schema.TypeSpec
	for _, tok := range tokens {
		switch {
		case tok == "owned" || tok == "copy" || tok == "shared":
			if ts.Mode != "" {
				return ts, fmt.Errorf("package %q type %q: duplicate ownership mode %q (already %q)", pkgPath, typeName, tok, ts.Mode)
			}
			ts.Mode = schema.Mode(tok)

		case strings.HasPrefix(tok, "mode="):
			val := strings.TrimPrefix(tok, "mode=")
			if val != "owned" && val != "copy" && val != "shared" {
				return ts, fmt.Errorf("package %q type %q: invalid type mode %q (expected owned, copy, or shared)", pkgPath, typeName, val)
			}
			if ts.Mode != "" {
				return ts, fmt.Errorf("package %q type %q: duplicate ownership mode %q (already %q)", pkgPath, typeName, val, ts.Mode)
			}
			ts.Mode = schema.Mode(val)

		case tok == "must_drop":
			ts.MustDrop = true

		case strings.HasPrefix(tok, "must_drop="):
			val := strings.TrimPrefix(tok, "must_drop=")
			b, err := strconv.ParseBool(val)
			if err != nil {
				return ts, fmt.Errorf("package %q type %q: invalid must_drop value %q", pkgPath, typeName, val)
			}
			ts.MustDrop = b

		case strings.HasPrefix(tok, "drop=") || strings.HasPrefix(tok, "drop_methods="):
			val := strings.TrimPrefix(tok, "drop=")
			if strings.HasPrefix(tok, "drop_methods=") {
				val = strings.TrimPrefix(tok, "drop_methods=")
			}
			if val == "" {
				return ts, fmt.Errorf("package %q type %q: drop directive must list at least one method name", pkgPath, typeName)
			}
			parts := strings.Split(val, ",")
			for _, p := range parts {
				if strings.TrimSpace(p) == "" {
					return ts, fmt.Errorf("package %q type %q: empty method name in %q", pkgPath, typeName, tok)
				}
				ts.DropMethods = append(ts.DropMethods, p)
			}

		default:
			return ts, fmt.Errorf("package %q type %q: unrecognized //borrow: token %q", pkgPath, typeName, tok)
		}
	}

	if ts.Mode == "" {
		return ts, fmt.Errorf("package %q type %q: missing ownership mode (expected owned, copy, or shared)", pkgPath, typeName)
	}
	return ts, nil
}

func parseFuncDirective(pkgPath, label string, tokens []string, isMethod bool) (schema.FuncSpec, error) {
	var fs schema.FuncSpec
	for _, tok := range tokens {
		key, val, ok := strings.Cut(tok, "=")
		if !ok {
			return fs, fmt.Errorf("package %q %s: unrecognized //borrow: token %q (expected key=value)", pkgPath, label, tok)
		}
		switch key {
		case "recv", "receiver":
			if !isMethod {
				return fs, fmt.Errorf("package %q %s: recv directive is only valid on methods", pkgPath, label)
			}
			mode := schema.Mode(val)
			switch mode {
			case schema.ModeRef, schema.ModeMut, schema.ModeMove, schema.ModeCopy:
				fs.Receiver = mode
			default:
				return fs, fmt.Errorf("package %q %s: invalid receiver mode %q (expected ref, mut, move, or copy)", pkgPath, label, val)
			}

		case "params":
			if val == "" {
				return fs, fmt.Errorf("package %q %s: params directive must not be empty", pkgPath, label)
			}
			items := strings.Split(val, ",")
			params := make([]schema.ParamSpec, len(items))
			for i, item := range items {
				if item == "" {
					return fs, fmt.Errorf("package %q %s: empty param mode at index %d", pkgPath, label, i)
				}
				variadic := false
				modeStr := item
				if strings.HasSuffix(modeStr, "...") {
					variadic = true
					modeStr = strings.TrimSuffix(modeStr, "...")
				}
				mode := schema.Mode(modeStr)
				if !mode.IsValid() {
					return fs, fmt.Errorf("package %q %s param[%d]: invalid mode %q", pkgPath, label, i, modeStr)
				}
				if variadic && i != len(items)-1 {
					return fs, fmt.Errorf("package %q %s param[%d]: only the last parameter may be variadic", pkgPath, label, i)
				}
				params[i] = schema.ParamSpec{
					Mode:     mode,
					Variadic: variadic,
				}
			}
			fs.Params = params

		case "returns":
			if val == "" {
				return fs, fmt.Errorf("package %q %s: returns directive must not be empty", pkgPath, label)
			}
			items := strings.Split(val, ",")
			returns := make([]schema.ReturnSpec, len(items))
			for i, item := range items {
				if item == "" {
					return fs, fmt.Errorf("package %q %s: empty return mode at index %d", pkgPath, label, i)
				}
				modeStr, borrowsFrom, hasOrigin := strings.Cut(item, ":")
				mode := schema.Mode(modeStr)
				if !mode.IsValid() {
					return fs, fmt.Errorf("package %q %s return[%d]: invalid mode %q", pkgPath, label, i, modeStr)
				}
				if hasOrigin && borrowsFrom == "" {
					return fs, fmt.Errorf("package %q %s return[%d]: missing borrow origin after ':' in %q", pkgPath, label, i, item)
				}
				returns[i] = schema.ReturnSpec{
					Mode:        mode,
					BorrowsFrom: borrowsFrom,
				}
			}
			fs.Returns = returns

		default:
			return fs, fmt.Errorf("package %q %s: unrecognized //borrow: key %q", pkgPath, label, key)
		}
	}
	return fs, nil
}

// encodeSchemaFileTOML serializes a schema.File into canonical TOML suitable
// for schema.Registry.LoadTOMLBytes.
func encodeSchemaFileTOML(f *schema.File) []byte {
	var sb strings.Builder
	sb.WriteString("version = ")
	sb.WriteString(strconv.Quote(f.Version))
	sb.WriteString("\n")

	pkgPaths := make([]string, 0, len(f.Packages))
	for p := range f.Packages {
		pkgPaths = append(pkgPaths, p)
	}
	sort.Strings(pkgPaths)

	for _, pkgPath := range pkgPaths {
		pkg := f.Packages[pkgPath]
		qPkg := strconv.Quote(pkgPath)

		typeNames := make([]string, 0, len(pkg.Types))
		for name := range pkg.Types {
			typeNames = append(typeNames, name)
		}
		sort.Strings(typeNames)
		for _, name := range typeNames {
			ts := pkg.Types[name]
			fmt.Fprintf(&sb, "\n[packages.%s.types.%s]\n", qPkg, strconv.Quote(name))
			fmt.Fprintf(&sb, "mode = %s\n", strconv.Quote(string(ts.Mode)))
			if ts.MustDrop {
				sb.WriteString("must_drop = true\n")
			}
			if len(ts.DropMethods) > 0 {
				sb.WriteString("drop_methods = [")
				for i, dm := range ts.DropMethods {
					if i > 0 {
						sb.WriteString(", ")
					}
					sb.WriteString(strconv.Quote(dm))
				}
				sb.WriteString("]\n")
			}
			if ts.Doc != "" {
				fmt.Fprintf(&sb, "doc = %s\n", strconv.Quote(ts.Doc))
			}
		}

		funcNames := make([]string, 0, len(pkg.Functions))
		for name := range pkg.Functions {
			funcNames = append(funcNames, name)
		}
		sort.Strings(funcNames)
		for _, name := range funcNames {
			fs := pkg.Functions[name]
			fmt.Fprintf(&sb, "\n[packages.%s.functions.%s]\n", qPkg, strconv.Quote(name))
			writeFuncSpecTOML(&sb, fs)
		}

		methodNames := make([]string, 0, len(pkg.Methods))
		for name := range pkg.Methods {
			methodNames = append(methodNames, name)
		}
		sort.Strings(methodNames)
		for _, name := range methodNames {
			ms := pkg.Methods[name]
			fmt.Fprintf(&sb, "\n[packages.%s.methods.%s]\n", qPkg, strconv.Quote(name))
			writeFuncSpecTOML(&sb, ms)
		}
	}

	return []byte(sb.String())
}

func writeFuncSpecTOML(sb *strings.Builder, fs schema.FuncSpec) {
	if fs.Receiver != "" {
		fmt.Fprintf(sb, "receiver = %s\n", strconv.Quote(string(fs.Receiver)))
	}
	if len(fs.Params) > 0 {
		sb.WriteString("params = [")
		for i, p := range fs.Params {
			if i > 0 {
				sb.WriteString(", ")
			}
			if p.Variadic || p.Lifetime != "" || p.Escapes {
				sb.WriteString("{ mode = ")
				sb.WriteString(strconv.Quote(string(p.Mode)))
				if p.Lifetime != "" {
					sb.WriteString(", lifetime = ")
					sb.WriteString(strconv.Quote(p.Lifetime))
				}
				if p.Escapes {
					sb.WriteString(", escapes = true")
				}
				if p.Variadic {
					sb.WriteString(", variadic = true")
				}
				sb.WriteString(" }")
			} else {
				sb.WriteString(strconv.Quote(string(p.Mode)))
			}
		}
		sb.WriteString("]\n")
	}
	if len(fs.Returns) > 0 {
		sb.WriteString("returns = [")
		for i, r := range fs.Returns {
			if i > 0 {
				sb.WriteString(", ")
			}
			if r.BorrowsFrom != "" {
				fmt.Fprintf(sb, "{ mode = %s, borrows_from = %s }", strconv.Quote(string(r.Mode)), strconv.Quote(r.BorrowsFrom))
			} else {
				sb.WriteString(strconv.Quote(string(r.Mode)))
			}
		}
		sb.WriteString("]\n")
	}
	if fs.Doc != "" {
		fmt.Fprintf(sb, "doc = %s\n", strconv.Quote(fs.Doc))
	}
}
