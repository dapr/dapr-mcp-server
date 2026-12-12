package tlsguard

import (
	"bufio"
	"bytes"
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
	fixCurvesNone   = "CurvePreferences names no hybrid post-quantum curve; add tls.X25519MLKEM768 (or tls.SecP256r1MLKEM768 or tls.SecP384r1MLKEM1024), or leave CurvePreferences unset to keep Go's defaults"
	fixCurvesOpaque = "CurvePreferences is set from a value this check cannot read; write the list inline (for example []tls.CurveID{tls.X25519MLKEM768, tls.X25519}) so it can confirm a hybrid post-quantum curve is in it"
	fixMaxVersion   = "MaxVersion caps TLS at 1.2 or older, where the hybrid post-quantum key exchange is not available; remove MaxVersion or set it to tls.VersionTLS13"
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

const versionTLS12 = 0x0303

var (
	goDirectiveRE = regexp.MustCompile(`^go\s+(\d+)\.(\d+)`)
	tlsmlkemOffRE = regexp.MustCompile(`\btlsmlkem\s*=\s*0\b`)
)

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

// isGoDebugFile reports whether a path is a file where a GODEBUG setting can
// take effect: go.mod, Go source, a Dockerfile, or a YAML or shell file.
func isGoDebugFile(p string) bool {
	base := path.Base(p)
	lower := strings.ToLower(base)
	switch {
	case base == "go.mod":
		return true
	case strings.HasSuffix(lower, ".go"):
		return true
	case lower == "dockerfile", lower == "containerfile",
		strings.HasPrefix(lower, "dockerfile."), strings.HasSuffix(lower, ".dockerfile"):
		return true
	}
	switch path.Ext(lower) {
	case ".yml", ".yaml", ".sh", ".bash":
		return true
	}
	return false
}

// checkFile runs every rule that applies to the file at the given
// repository-relative path, with the given content.
func checkFile(p string, src []byte) ([]finding, error) {
	if skipPath(p) || !isGoDebugFile(p) {
		return nil, nil
	}
	var out []finding
	if path.Base(p) == "go.mod" {
		out = append(out, checkGoMod(p, src)...)
	}
	out = append(out, checkTLSMLKEM(p, src)...)
	if strings.HasSuffix(p, ".go") {
		found, err := checkGoSource(p, src)
		if err != nil {
			return nil, err
		}
		out = append(out, found...)
	}
	return out, nil
}

// checkGoMod fails a go directive below 1.24.
func checkGoMod(p string, src []byte) []finding {
	var out []finding
	sc := bufio.NewScanner(bytes.NewReader(src))
	for n := 1; sc.Scan(); n++ {
		m := goDirectiveRE.FindStringSubmatch(strings.TrimSpace(sc.Text()))
		if m == nil {
			continue
		}
		major, _ := strconv.Atoi(m[1])
		minor, _ := strconv.Atoi(m[2])
		if major < 1 || (major == 1 && minor < 24) {
			out = append(out, finding{File: p, Line: n, Msg: fixGoDirective})
		}
	}
	return out
}

// checkTLSMLKEM fails any tlsmlkem=0 setting: a go.mod godebug line, a
// //go:debug line, a Go string, or an environment setting in a Dockerfile,
// YAML or shell file.
func checkTLSMLKEM(p string, src []byte) []finding {
	var out []finding
	sc := bufio.NewScanner(bytes.NewReader(src))
	sc.Buffer(make([]byte, 0, 64*1024), 10*1024*1024)
	for n := 1; sc.Scan(); n++ {
		if tlsmlkemOffRE.MatchString(sc.Text()) {
			out = append(out, finding{File: p, Line: n, Msg: fixTLSMLKEM})
		}
	}
	return out
}

// checkGoSource fails CurvePreferences and MaxVersion settings that switch
// off the hybrid key exchange, whether set in a composite literal
// (CurvePreferences: ...) or by assignment (cfg.CurvePreferences = ...).
func checkGoSource(p string, src []byte) ([]finding, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, p, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", p, err)
	}
	var out []finding
	check := func(field string, value ast.Expr) {
		var msg string
		switch field {
		case "CurvePreferences":
			msg = curvePreferencesProblem(value)
		case "MaxVersion":
			msg = maxVersionProblem(value)
		}
		if msg != "" {
			out = append(out, finding{File: p, Line: fset.Position(value.Pos()).Line, Msg: msg})
		}
	}
	ast.Inspect(file, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.KeyValueExpr:
			if key, ok := n.Key.(*ast.Ident); ok {
				check(key.Name, n.Value)
			}
		case *ast.AssignStmt:
			if len(n.Lhs) != len(n.Rhs) {
				return true
			}
			for i, lhs := range n.Lhs {
				if sel, ok := lhs.(*ast.SelectorExpr); ok {
					check(sel.Sel.Name, n.Rhs[i])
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
	if call, ok := value.(*ast.CallExpr); ok {
		if fn, ok := call.Fun.(*ast.Ident); ok && fn.Name == "append" {
			if namesHybridCurve(call) {
				return ""
			}
		}
		return fixCurvesOpaque
	}
	if _, ok := value.(*ast.CompositeLit); ok {
		if namesHybridCurve(value) {
			return ""
		}
		return fixCurvesNone
	}
	return fixCurvesOpaque
}

// namesHybridCurve reports whether an expression names a hybrid curve
// anywhere inside it.
func namesHybridCurve(expr ast.Node) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && hybridCurves[id.Name] {
			found = true
		}
		return !found
	})
	return found
}

// maxVersionProblem returns the fix for a MaxVersion value, or "" when the
// value does not cap TLS at 1.2 or older.
func maxVersionProblem(value ast.Expr) string {
	value = ast.Unparen(value)
	if call, ok := value.(*ast.CallExpr); ok && len(call.Args) == 1 {
		if fn, ok := call.Fun.(*ast.Ident); ok && fn.Name == "uint16" {
			value = ast.Unparen(call.Args[0])
		}
	}
	switch v := value.(type) {
	case *ast.Ident:
		if oldTLSVersions[v.Name] {
			return fixMaxVersion
		}
	case *ast.SelectorExpr:
		if oldTLSVersions[v.Sel.Name] {
			return fixMaxVersion
		}
	case *ast.BasicLit:
		if v.Kind != token.INT {
			return ""
		}
		n, err := strconv.ParseUint(v.Value, 0, 64)
		// Zero means "no cap", so only a non-zero TLS 1.2-or-older number fails.
		if err == nil && n != 0 && n <= versionTLS12 {
			return fixMaxVersion
		}
	}
	return ""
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
		if skipPath(f) || !isGoDebugFile(f) {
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
