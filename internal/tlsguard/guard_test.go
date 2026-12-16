package tlsguard

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// finding is one problem the check found, with the fix to apply.
type finding struct {
	File string
	Line int
	Msg  string
}

func (f finding) String() string {
	return fmt.Sprintf("%s:%d: %s", f.File, f.Line, f.Msg)
}

const (
	fixGoDirective  = "the go directive is below 1.24, which does not offer the hybrid post-quantum key exchange by default; raise it to 1.24 or later"
	fixTLSMLKEM     = "tlsmlkem=0 switches off the hybrid post-quantum key exchange; remove the setting"
	fixDefaultOld   = "a godebug default below go1.24 switches off the hybrid post-quantum key exchange; raise it to go1.24 or later, or remove it"
	fixCurvesNone   = "CurvePreferences names no hybrid post-quantum curve; add tls.X25519MLKEM768 (or tls.SecP256r1MLKEM768 or tls.SecP384r1MLKEM1024), or leave CurvePreferences unset to keep Go's defaults"
	fixCurvesOpaque = "CurvePreferences is set from a value this check cannot read; write the list inline (for example []tls.CurveID{tls.X25519MLKEM768, tls.X25519}) so it can confirm a hybrid post-quantum curve is in it"
	fixMaxVersion   = "MaxVersion caps TLS at 1.2 or older, where the hybrid post-quantum key exchange is not available; remove MaxVersion or set it to tls.VersionTLS13"
	fixMaxOpaque    = "MaxVersion is set from a value this check cannot read; write it inline as tls.VersionTLS13, or remove MaxVersion, so it can confirm TLS 1.3 stays available"
)

// hybridCurves are the crypto/tls curve IDs that use a post-quantum hybrid
// key exchange.
var hybridCurves = map[string]bool{
	"X25519MLKEM768":     true,
	"SecP256r1MLKEM768":  true,
	"SecP384r1MLKEM1024": true,
}

// oldTLSVersions are the crypto/tls version constants for TLS 1.2 and older.
var oldTLSVersions = map[string]bool{
	"VersionSSL30": true,
	"VersionTLS10": true,
	"VersionTLS11": true,
	"VersionTLS12": true,
}

const (
	versionTLS12 = 0x0303
	// tls13Const is the crypto/tls constant for TLS 1.3, the only named
	// MaxVersion value the check accepts.
	tls13Const = "VersionTLS13"
)

var (
	goDirectiveRE = regexp.MustCompile(`^go\s+(\d+)\.(\d+)`)
	tlsmlkemOffRE = regexp.MustCompile(`\btlsmlkem\s*=\s*0\b`)
	// defaultRE matches a godebug default=go1.N setting, which takes the
	// GODEBUG values of that release, tlsmlkem=0 included before go1.24.
	defaultRE = regexp.MustCompile(`\bdefault\s*=\s*go(\d+)\.(\d+)`)
)

// minGoMinor is the first Go 1.x release that offers the hybrid key exchange
// by default.
const minGoMinor = 24

// skipPath reports whether a repository-relative, slash-separated path is
// left out of the check: test files and test fixture directories.
func skipPath(p string) bool {
	if strings.HasSuffix(p, "_test.go") {
		return true
	}
	dirs := strings.Split(path.Dir(p), "/")
	for _, d := range dirs {
		switch d {
		case "test", "tests", "testdata", "fixtures":
			return true
		}
	}
	return false
}

// fileKind is the kind of file a GODEBUG setting can take effect in, which
// decides how its comments are written.
type fileKind int

const (
	kindNone fileKind = iota
	kindGoMod
	kindGo
	kindDockerfile
	kindHashComments // YAML, shell, Makefile and .env.
	kindJSON         // server.json and other MCP client configs.
)

// kindOf returns the kind of the file at a path, or kindNone when a GODEBUG
// setting in it cannot take effect.
func kindOf(p string) fileKind {
	base := path.Base(p)
	lower := strings.ToLower(base)
	switch {
	case base == "go.mod", base == "go.work":
		return kindGoMod
	case strings.HasSuffix(lower, ".go"):
		return kindGo
	case lower == "dockerfile", lower == "containerfile",
		strings.HasPrefix(lower, "dockerfile."), strings.HasSuffix(lower, ".dockerfile"):
		return kindDockerfile
	case lower == "makefile", lower == "gnumakefile", lower == ".env", strings.HasPrefix(lower, ".env."):
		return kindHashComments
	}
	switch path.Ext(lower) {
	case ".yml", ".yaml", ".sh", ".bash", ".mk":
		return kindHashComments
	case ".json":
		return kindJSON
	}
	return kindNone
}

// checkFile runs every rule that applies to the file at the given
// repository-relative path, with the given content.
func checkFile(p string, src []byte) ([]finding, error) {
	if skipPath(p) {
		return nil, nil
	}
	switch kindOf(p) {
	case kindGoMod:
		return append(checkGoMod(p, src), checkGodebug(p, src, stripSlashComment, true)...), nil
	case kindGo:
		return checkGoSource(p, src)
	case kindDockerfile:
		return checkGodebug(p, src, stripFullLineHashComment, false), nil
	case kindHashComments:
		return checkGodebug(p, src, stripHashComment, false), nil
	case kindJSON:
		return checkGodebug(p, src, noStrip, false), nil
	}
	return nil, nil
}

// checkGoMod fails a go directive below 1.24 in go.mod or go.work.
func checkGoMod(p string, src []byte) []finding {
	var out []finding
	for n, line := range lines(src) {
		m := goDirectiveRE.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		if belowGo124(m[1], m[2]) {
			out = append(out, finding{File: p, Line: n + 1, Msg: fixGoDirective})
		}
	}
	return out
}

// belowGo124 reports whether the Go version major.minor is older than 1.24.
func belowGo124(majorText, minorText string) bool {
	major, _ := strconv.Atoi(majorText)
	minor, _ := strconv.Atoi(minorText)
	return major < 1 || (major == 1 && minor < minGoMinor)
}

// godebugProblem returns the fix for a godebug setting that switches off the
// hybrid key exchange: tlsmlkem=0 or a default below go1.24. It returns ""
// when the text has neither.
func godebugProblem(text string, withDefault bool) string {
	if tlsmlkemOffRE.MatchString(text) {
		return fixTLSMLKEM
	}
	if withDefault {
		if m := defaultRE.FindStringSubmatch(text); m != nil && belowGo124(m[1], m[2]) {
			return fixDefaultOld
		}
	}
	return ""
}

// lines splits src into lines. The whole file is already in memory, so this
// has no line length limit, unlike bufio.Scanner.
func lines(src []byte) []string {
	return strings.Split(string(src), "\n")
}

// checkGodebug fails any tlsmlkem=0 setting outside a comment: a go.mod or
// go.work godebug line, or an environment setting in a Dockerfile, YAML,
// shell, Makefile, .env or JSON file. strip removes the comment, if any, from
// a line. withDefault also fails a default below go1.24, which only go.mod,
// go.work and //go:debug accept.
func checkGodebug(p string, src []byte, strip func(string) string, withDefault bool) []finding {
	var out []finding
	for n, line := range lines(src) {
		if msg := godebugProblem(strip(line), withDefault); msg != "" {
			out = append(out, finding{File: p, Line: n + 1, Msg: msg})
		}
	}
	return out
}

// noStrip returns a line unchanged, for JSON, which has no comments.
func noStrip(line string) string { return line }

// stripSlashComment removes a go.mod // comment from a line.
func stripSlashComment(line string) string {
	before, _, _ := strings.Cut(line, "//")
	return before
}

// stripFullLineHashComment blanks a Dockerfile comment line. A Dockerfile
// treats # as a comment only at the start of a line; anywhere else it is
// part of the instruction's arguments.
func stripFullLineHashComment(line string) string {
	if strings.HasPrefix(strings.TrimSpace(line), "#") {
		return ""
	}
	return line
}

// stripHashComment removes a YAML, shell, Makefile or .env # comment from a
// line: a # at the start of the line or after whitespace, outside quotes. An
// unclosed quote keeps the rest of the line, so an unusual line is checked
// rather than skipped.
func stripHashComment(line string) string {
	var quote rune
	escaped := false
	for i, r := range line {
		switch {
		case escaped:
			escaped = false
		case quote == '"' && r == '\\':
			escaped = true // \" does not close a double-quoted string.
		case quote != 0:
			if r == quote {
				quote = 0
			}
		case r == '\'' || r == '"':
			quote = r
		case r == '#' && (i == 0 || line[i-1] == ' ' || line[i-1] == '\t'):
			return line[:i]
		}
	}
	return line
}

// checkGoSource fails a tlsmlkem=0 setting in a //go:debug directive or a
// string literal, and CurvePreferences and MaxVersion settings that switch
// off the hybrid key exchange, whether set in a composite literal
// (CurvePreferences: ...) or by assignment (cfg.CurvePreferences = ...).
// Ordinary comments are ignored.
//
// The check reads syntax only, without type information, so it matches the
// field names on any struct, not only crypto/tls.Config. Type-checking would
// mean loading the whole module and its dependencies; a rare unrelated struct
// with a MaxVersion or CurvePreferences field is the cheaper trade-off, and
// one that trips the check can set the field inline to a passing value. For
// the same reason it cannot follow a value built at run time, such as a
// GODEBUG string from fmt.Sprintf or a field set through a pointer.
func checkGoSource(p string, src []byte) ([]finding, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, p, src, parser.SkipObjectResolution|parser.ParseComments)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", p, err)
	}
	var out []finding
	report := func(pos token.Pos, msg string) {
		out = append(out, finding{File: p, Line: fset.Position(pos).Line, Msg: msg})
	}
	for _, group := range file.Comments {
		for _, c := range group.List {
			if !strings.HasPrefix(c.Text, "//go:debug") {
				continue
			}
			if msg := godebugProblem(c.Text, true); msg != "" {
				report(c.Pos(), msg)
			}
		}
	}
	check := func(field string, value ast.Expr) {
		var msg string
		switch field {
		case "CurvePreferences":
			msg = curvePreferencesProblem(value)
		case "MaxVersion":
			msg = maxVersionProblem(value)
		}
		if msg != "" {
			report(value.Pos(), msg)
		}
	}
	ast.Inspect(file, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.BasicLit:
			if n.Kind == token.STRING {
				if loc := tlsmlkemOffRE.FindStringIndex(n.Value); loc != nil {
					// A raw string can span lines; report the line of the match.
					report(n.Pos()+token.Pos(loc[0]), fixTLSMLKEM)
				}
			}
		case *ast.KeyValueExpr:
			if key, ok := n.Key.(*ast.Ident); ok {
				check(key.Name, n.Value)
			}
		case *ast.AssignStmt:
			for i, lhs := range n.Lhs {
				sel, ok := ast.Unparen(lhs).(*ast.SelectorExpr)
				if !ok {
					continue
				}
				if len(n.Lhs) == len(n.Rhs) {
					check(sel.Sel.Name, n.Rhs[i])
				} else {
					// cfg.CurvePreferences, err = load(): the value comes from
					// a call, which the check cannot read.
					check(sel.Sel.Name, n.Rhs[0])
				}
			}
		}
		return true
	})
	return out, nil
}

// curvePreferencesProblem returns the fix for a CurvePreferences value, or ""
// when the value keeps a hybrid curve.
func curvePreferencesProblem(value ast.Expr) string {
	value = ast.Unparen(value)
	if id, ok := value.(*ast.Ident); ok && id.Name == "nil" {
		return "" // nil keeps Go's defaults.
	}
	if _, ok := value.(*ast.CallExpr); ok {
		if listHasHybridCurve(value) {
			return ""
		}
		return fixCurvesOpaque
	}
	if lit, ok := value.(*ast.CompositeLit); ok {
		// An empty list, like nil, keeps Go's defaults.
		if len(lit.Elts) == 0 || listHasHybridCurve(lit) {
			return ""
		}
		return fixCurvesNone
	}
	return fixCurvesOpaque
}

// listHasHybridCurve reports whether a curve list is certain to hold a hybrid
// curve: a composite literal with one as an element, or an append that adds
// one or appends to such a list. A hybrid curve named anywhere else, such as
// inside a slice expression or a call, does not count, since the resulting
// list may not hold it.
func listHasHybridCurve(expr ast.Expr) bool {
	switch v := ast.Unparen(expr).(type) {
	case *ast.CompositeLit:
		for _, elt := range v.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				elt = kv.Value
			}
			if isHybridCurve(elt) {
				return true
			}
		}
	case *ast.CallExpr:
		fn, ok := v.Fun.(*ast.Ident)
		if !ok || fn.Name != "append" || len(v.Args) == 0 {
			return false
		}
		if listHasHybridCurve(v.Args[0]) {
			return true
		}
		added := v.Args[1:]
		if v.Ellipsis.IsValid() && len(added) > 0 {
			if listHasHybridCurve(added[len(added)-1]) {
				return true
			}
			added = added[:len(added)-1]
		}
		for _, a := range added {
			if isHybridCurve(a) {
				return true
			}
		}
	}
	return false
}

// isHybridCurve reports whether an expression is a hybrid curve constant,
// such as tls.X25519MLKEM768.
func isHybridCurve(expr ast.Expr) bool {
	switch v := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return hybridCurves[v.Name]
	case *ast.SelectorExpr:
		return hybridCurves[v.Sel.Name]
	}
	return false
}

// maxVersionProblem returns the fix for a MaxVersion value, or "" when the
// value keeps TLS 1.3 available. Only zero, a number above TLS 1.2 and the
// tls.VersionTLS13 constant pass. Like CurvePreferences, a value the check
// cannot read, such as a variable, a named constant or a call, fails.
func maxVersionProblem(value ast.Expr) string {
	value = ast.Unparen(value)
	if call, ok := value.(*ast.CallExpr); ok && len(call.Args) == 1 {
		if fn, ok := call.Fun.(*ast.Ident); ok && fn.Name == "uint16" {
			value = ast.Unparen(call.Args[0])
		}
	}
	var name string
	switch v := value.(type) {
	case *ast.Ident:
		name = v.Name
	case *ast.SelectorExpr:
		name = v.Sel.Name
	case *ast.BasicLit:
		if v.Kind != token.INT {
			return fixMaxOpaque
		}
		n, err := strconv.ParseUint(v.Value, 0, 64)
		switch {
		case err != nil:
			return fixMaxOpaque
		case n != 0 && n <= versionTLS12: // Zero means "no cap".
			return fixMaxVersion
		}
		return ""
	}
	switch {
	case name == tls13Const:
		return ""
	case oldTLSVersions[name]:
		return fixMaxVersion
	}
	return fixMaxOpaque
}

// repoFiles lists the repository-relative, slash-separated paths of the
// git-tracked files under root. Without git, it walks root and skips .git.
func repoFiles(root string) ([]string, error) {
	cmd := exec.Command("git", "ls-files", "-z")
	cmd.Dir = root
	if out, err := cmd.Output(); err == nil {
		parts := strings.Split(string(out), "\x00")
		files := make([]string, 0, len(parts))
		for _, f := range parts {
			if f != "" {
				files = append(files, f)
			}
		}
		return files, nil
	}
	return walkFiles(root)
}

// walkFiles lists the slash-separated paths of every file under root,
// relative to root, skipping .git.
func walkFiles(root string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		files = append(files, filepath.ToSlash(rel))
		return nil
	})
	return files, err
}

// moduleRoot finds the repository root: the nearest directory at or above
// dir that holds go.mod.
func moduleRoot(dir string) (string, error) {
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("go.mod not found")
		}
		dir = parent
	}
}

// checkFiles runs the check on the given files under root.
func checkFiles(root string, files []string) ([]finding, error) {
	out := make([]finding, 0, len(files))
	for _, f := range files {
		if skipPath(f) || kindOf(f) == kindNone {
			continue
		}
		src, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(f)))
		if errors.Is(err, fs.ErrNotExist) {
			continue // tracked but deleted in the working tree.
		}
		if err != nil {
			return nil, err
		}
		found, err := checkFile(f, src)
		if err != nil {
			return nil, err
		}
		out = append(out, found...)
	}
	return out, nil
}
