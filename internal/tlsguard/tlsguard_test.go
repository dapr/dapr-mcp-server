package tlsguard

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRepoKeepsHybridKeyExchange fails when any tracked file switches off
// Go's hybrid post-quantum TLS key exchange.
func TestRepoKeepsHybridKeyExchange(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	root, err := moduleRoot(wd)
	if err != nil {
		t.Fatal(err)
	}
	files, err := repoFiles(root)
	if err != nil {
		t.Fatal(err)
	}
	findings, err := checkFiles(root, files)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range findings {
		t.Error(f.String())
	}
}

func goSrc(body string) string {
	return "package p\n\nimport \"crypto/tls\"\n\nvar _ = tls.Config{}\n\nfunc f(cfg *tls.Config, curves []tls.CurveID, v uint16) {\n" + body + "\n}\n"
}

func TestCheckFile(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		path string
		src  string
		want string // substring of the single expected finding; "" for none
	}{
		// go directive.
		{"go directive 1.24 passes", "go.mod", "module m\n\ngo 1.24\n", ""},
		{"go directive 1.26.6 passes", "go.mod", "module m\n\ngo 1.26.6\n", ""},
		{"go directive 1.23 fails", "go.mod", "module m\n\ngo 1.23.4\n", "raise it to 1.24"},
		{"go directive in nested go.mod fails", "tools/go.mod", "module t\n\ngo 1.21\n", "raise it to 1.24"},
		{"go.work go directive 1.23 fails", "go.work", "go 1.23\n\nuse .\n", "raise it to 1.24"},
		{"godebug default=go1.23 fails", "go.mod", "module m\n\ngo 1.26\n\ngodebug default=go1.23\n", "godebug default below go1.24"},
		{"godebug default=go1.24 passes", "go.mod", "module m\n\ngo 1.26\n\ngodebug default=go1.24\n", ""},
		{"go.work godebug default=go1.22 fails", "go.work", "go 1.26\n\ngodebug (\n\tdefault=go1.22\n)\n", "godebug default below go1.24"},
		{"go:debug default=go1.23 fails", "main.go", "//go:debug default=go1.23\npackage main\n", "godebug default below go1.24"},
		{"go:debug default=go1.25 passes", "main.go", "//go:debug default=go1.25\npackage main\n", ""},

		// tlsmlkem=0.
		{"godebug tlsmlkem=1 passes", "go.mod", "module m\n\ngo 1.26\n\ngodebug tlsmlkem=1\n", ""},
		{"godebug tlsmlkem=0 fails", "go.mod", "module m\n\ngo 1.26\n\ngodebug tlsmlkem=0\n", "tlsmlkem=0"},
		{"godebug block tlsmlkem=0 fails", "go.mod", "module m\n\ngo 1.26\n\ngodebug (\n\ttlsmlkem=0\n)\n", "tlsmlkem=0"},
		{"go:debug other setting passes", "main.go", "//go:debug panicnil=1\npackage main\n", ""},
		{"go:debug tlsmlkem=0 fails", "main.go", "//go:debug tlsmlkem=0\npackage main\n", "tlsmlkem=0"},
		{"Go string tlsmlkem=0 fails", "main.go", "package main\n\nimport \"os\"\n\nfunc main() { os.Setenv(\"GODEBUG\", \"tlsmlkem=0\") }\n", "tlsmlkem=0"},
		{"Dockerfile other GODEBUG passes", "Dockerfile", "FROM scratch\nENV GODEBUG=http2debug=1\n", ""},
		{"Dockerfile tlsmlkem=0 fails", "Dockerfile", "FROM scratch\nENV GODEBUG=http2debug=1,tlsmlkem=0\n", "tlsmlkem=0"},
		{"named Dockerfile tlsmlkem=0 fails", "build/server.Dockerfile", "ENV GODEBUG tlsmlkem=0\n", "tlsmlkem=0"},
		{"YAML tlsmlkem=1 passes", "deploy/values.yaml", "env:\n  GODEBUG: tlsmlkem=1\n", ""},
		{"YAML tlsmlkem=0 fails", "deploy/values.yaml", "env:\n  GODEBUG: tlsmlkem=0\n", "tlsmlkem=0"},
		{"yml tlsmlkem=0 fails", ".github/workflows/x.yml", "env:\n  GODEBUG: \"tlsmlkem = 0\"\n", "tlsmlkem=0"},
		{"shell tlsmlkem=0 fails", "scripts/run.sh", "export GODEBUG=tlsmlkem=0\n", "tlsmlkem=0"},
		{"shell tlsmlkem=01 is not a match", "scripts/run.sh", "echo tlsmlkem=01\n", ""},
		{"markdown is not checked", "README.md", "Do not set tlsmlkem=0.\n", ""},
		{"server.json tlsmlkem=1 passes", "server.json", `{"environmentVariables": [{"name": "GODEBUG", "default": "tlsmlkem=1"}]}`, ""},
		{"Makefile tlsmlkem=0 fails", "Makefile", "test:\n\tGODEBUG=tlsmlkem=0 go test ./...\n", "tlsmlkem=0"},
		{"mk file tlsmlkem=0 fails", "build/test.mk", "export GODEBUG := tlsmlkem=0\n", "tlsmlkem=0"},
		{".env tlsmlkem=0 fails", ".env.local", "GODEBUG=tlsmlkem=0\n", "tlsmlkem=0"},
		{"go.mod tlsmlkem=0 with trailing comment fails", "go.mod", "module m\n\ngo 1.26\n\ngodebug tlsmlkem=0 // temp\n", "tlsmlkem=0"},
		{"JSON is never stripped", "server.json", `{"a": "# //", "GODEBUG": "tlsmlkem=0"}`, "tlsmlkem=0"},
		{"server.json tlsmlkem=0 fails", "server.json", `{"environmentVariables": [{"name": "GODEBUG", "default": "tlsmlkem=0"}]}`, "tlsmlkem=0"},

		// Comments do not configure anything.
		{"shell comment passes", "scripts/run.sh", "# Do not set tlsmlkem=0.\nexport GODEBUG=http2debug=1\n", ""},
		{"shell trailing comment passes", "scripts/run.sh", "export GODEBUG=http2debug=1 # not tlsmlkem=0\n", ""},
		{"shell quoted # keeps the setting", "scripts/run.sh", "export GODEBUG=\"a=1 #,tlsmlkem=0\"\n", "tlsmlkem=0"},
		{"shell escaped quote keeps the setting", "scripts/run.sh", "export A=\"x\\\" # \" GODEBUG=tlsmlkem=0\n", "tlsmlkem=0"},
		{"YAML comment after tab passes", "deploy/values.yaml", "env:\n  GODEBUG: tlsmlkem=1\t# not tlsmlkem=0\n", ""},
		{"YAML comment passes", "deploy/values.yaml", "# tlsmlkem=0 is not allowed\nenv:\n  GODEBUG: tlsmlkem=1\n", ""},
		{"YAML setting before comment fails", "deploy/values.yaml", "env:\n  GODEBUG: tlsmlkem=0 # temporary\n", "tlsmlkem=0"},
		{"Dockerfile comment passes", "Dockerfile", "# tlsmlkem=0 is not allowed\nFROM scratch\n", ""},
		{"Dockerfile mid-line # is an argument", "Dockerfile", "ENV GODEBUG=a #tlsmlkem=0\n", "tlsmlkem=0"},
		{"go.mod comment passes", "go.mod", "module m\n\ngo 1.26\n\n// tlsmlkem=0 is not allowed\ngodebug tlsmlkem=1\n", ""},
		{"Go comment passes", "main.go", "package main\n\n// Do not set tlsmlkem=0.\nfunc main() {}\n", ""},
		{"Go raw string tlsmlkem=0 fails", "main.go", "package main\n\nconst env = `\nGODEBUG=tlsmlkem=0\n`\n", "tlsmlkem=0"},

		// CurvePreferences.
		{"CurvePreferences with X25519MLKEM768 passes", "tls.go", goSrc("cfg.CurvePreferences = []tls.CurveID{tls.X25519MLKEM768, tls.X25519}"), ""},
		{"CurvePreferences literal with SecP256r1MLKEM768 passes", "tls.go", goSrc("_ = &tls.Config{CurvePreferences: []tls.CurveID{tls.SecP256r1MLKEM768}}"), ""},
		{"CurvePreferences with SecP384r1MLKEM1024 passes", "tls.go", goSrc("cfg.CurvePreferences = []tls.CurveID{tls.SecP384r1MLKEM1024}"), ""},
		{"CurvePreferences append with hybrid passes", "tls.go", goSrc("cfg.CurvePreferences = append(curves, tls.X25519MLKEM768)"), ""},
		{"CurvePreferences nil passes", "tls.go", goSrc("cfg.CurvePreferences = nil"), ""},
		{"CurvePreferences empty literal passes", "tls.go", goSrc("cfg.CurvePreferences = []tls.CurveID{}"), ""},
		{"CurvePreferences empty literal in Config passes", "tls.go", goSrc("_ = &tls.Config{CurvePreferences: []tls.CurveID{}}"), ""},
		{"CurvePreferences append to hybrid literal passes", "tls.go", goSrc("cfg.CurvePreferences = append([]tls.CurveID{tls.X25519MLKEM768}, curves...)"), ""},
		{"CurvePreferences append hybrid literal spread passes", "tls.go", goSrc("cfg.CurvePreferences = append(curves, []tls.CurveID{tls.X25519MLKEM768}...)"), ""},
		{"CurvePreferences without hybrid fails", "tls.go", goSrc("cfg.CurvePreferences = []tls.CurveID{tls.X25519, tls.CurveP256}"), "names no hybrid"},
		{"CurvePreferences literal without hybrid fails", "tls.go", goSrc("_ = &tls.Config{CurvePreferences: []tls.CurveID{tls.CurveP384}}"), "names no hybrid"},
		{"CurvePreferences from variable fails", "tls.go", goSrc("cfg.CurvePreferences = curves"), "write the list inline"},
		{"CurvePreferences from call fails", "tls.go", goSrc("cfg.CurvePreferences = pick(curves)"), "write the list inline"},
		{"CurvePreferences append without hybrid fails", "tls.go", goSrc("cfg.CurvePreferences = append(curves, tls.X25519)"), "write the list inline"},
		{"CurvePreferences hybrid sliced away fails", "tls.go", goSrc("cfg.CurvePreferences = append([]tls.CurveID{tls.X25519MLKEM768}[1:], tls.X25519)"), "write the list inline"},
		{"CurvePreferences hybrid inside a call fails", "tls.go", goSrc("cfg.CurvePreferences = []tls.CurveID{pick(tls.X25519MLKEM768)}"), "names no hybrid"},
		{"CurvePreferences multi-result assignment fails", "tls.go", goSrc("var err error\ncfg.CurvePreferences, err = load()\n_ = err"), "write the list inline"},

		// MaxVersion.
		{"MaxVersion TLS 1.3 passes", "tls.go", goSrc("cfg.MaxVersion = tls.VersionTLS13"), ""},
		{"MaxVersion 0x0304 passes", "tls.go", goSrc("_ = tls.Config{MaxVersion: 0x0304}"), ""},
		{"MaxVersion uint16 TLS 1.3 passes", "tls.go", goSrc("cfg.MaxVersion = uint16(tls.VersionTLS13)"), ""},
		{"MaxVersion zero passes", "tls.go", goSrc("cfg.MaxVersion = 0"), ""},
		{"MaxVersion variable fails", "tls.go", goSrc("cfg.MaxVersion = v"), "write it inline"},
		{"MaxVersion named constant fails", "tls.go", goSrc("const maxTLS = tls.VersionTLS12\ncfg.MaxVersion = maxTLS"), "write it inline"},
		{"MaxVersion call fails", "tls.go", goSrc("cfg.MaxVersion = pick(v)"), "write it inline"},
		{"MaxVersion uint16 variable fails", "tls.go", goSrc("cfg.MaxVersion = uint16(v)"), "write it inline"},
		{"MaxVersion variable in Config fails", "tls.go", goSrc("_ = tls.Config{MaxVersion: v}"), "write it inline"},
		{"MaxVersion uint16 zero passes", "tls.go", goSrc("cfg.MaxVersion = uint16(0)"), ""},
		{"MaxVersion parenthesised target fails", "tls.go", goSrc("(cfg.MaxVersion) = tls.VersionTLS12"), "MaxVersion caps TLS"},
		{"MaxVersion second of multi-result fails", "tls.go", goSrc("var err error\nerr, cfg.MaxVersion = load()\n_ = err"), "write it inline"},
		{"MaxVersion multi-result assignment fails", "tls.go", goSrc("var err error\ncfg.MaxVersion, err = load()\n_ = err"), "write it inline"},
		{"MaxVersion TLS 1.2 fails", "tls.go", goSrc("cfg.MaxVersion = tls.VersionTLS12"), "MaxVersion caps TLS"},
		{"MaxVersion literal TLS 1.1 fails", "tls.go", goSrc("_ = &tls.Config{MaxVersion: tls.VersionTLS11}"), "MaxVersion caps TLS"},
		{"MaxVersion 0x0303 fails", "tls.go", goSrc("_ = tls.Config{MaxVersion: 0x0303}"), "MaxVersion caps TLS"},
		{"MaxVersion 0x0301 fails", "tls.go", goSrc("cfg.MaxVersion = 0x0301"), "MaxVersion caps TLS"},
		{"MaxVersion uint16 TLS 1.0 fails", "tls.go", goSrc("cfg.MaxVersion = uint16(tls.VersionTLS10)"), "MaxVersion caps TLS"},
		{"MaxVersion uint16 0x0303 fails", "tls.go", goSrc("cfg.MaxVersion = uint16(0x0303)"), "MaxVersion caps TLS"},
		{"MaxVersion SSL 3.0 fails", "tls.go", goSrc("cfg.MaxVersion = tls.VersionSSL30"), "MaxVersion caps TLS"},

		// Skipped paths.
		{"test file is skipped", "tls_test.go", goSrc("cfg.MaxVersion = tls.VersionTLS12"), ""},
		{"test dir is skipped", "test/run.sh", "export GODEBUG=tlsmlkem=0\n", ""},
		{"tests dir is skipped", "pkg/tests/tls.go", goSrc("cfg.CurvePreferences = curves"), ""},
		{"testdata dir is skipped", "pkg/testdata/go.mod", "module m\n\ngo 1.20\n", ""},
		{"fixtures dir is skipped", "fixtures/values.yaml", "GODEBUG: tlsmlkem=0\n", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := checkFile(tc.path, []byte(tc.src))
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == "" {
				if len(got) != 0 {
					t.Fatalf("want no findings, got %v", got)
				}
				return
			}
			if len(got) != 1 {
				t.Fatalf("want 1 finding containing %q, got %v", tc.want, got)
			}
			if !strings.Contains(got[0].Msg, tc.want) {
				t.Fatalf("want a finding containing %q, got %q", tc.want, got[0].Msg)
			}
			if got[0].File != tc.path {
				t.Fatalf("want file %q, got %q", tc.path, got[0].File)
			}
		})
	}
}

func TestFindingNamesFileLineAndFix(t *testing.T) {
	t.Parallel()
	src := goSrc("\tcfg.MaxVersion = tls.VersionTLS12")
	got, err := checkFile("pkg/server/tls.go", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("want 1 finding, got %v", got)
	}
	want := "pkg/server/tls.go:8: " + fixMaxVersion
	if got[0].String() != want {
		t.Fatalf("got %q, want %q", got[0].String(), want)
	}
}

func TestWalkFilesAndCheckFiles(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	write := func(rel, content string) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module m\n\ngo 1.22\n")
	write(".git/config.yaml", "GODEBUG: tlsmlkem=0\n")
	write("testdata/run.sh", "export GODEBUG=tlsmlkem=0\n")
	write("deploy/run.sh", "export GODEBUG=tlsmlkem=0\n")
	write("cmd/env.go", "package main\n\n// tlsmlkem=0 in a comment passes.\nconst env = `\nGODEBUG=tlsmlkem=0\n`\n")

	files, err := walkFiles(root)
	if err != nil {
		t.Fatal(err)
	}
	got, err := checkFiles(root, files)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int{"go.mod": 3, "deploy/run.sh": 1, "cmd/env.go": 5}
	if len(got) != len(want) {
		t.Fatalf("want findings in %v, got %v", want, got)
	}
	for _, f := range got {
		if line, ok := want[f.File]; !ok || line != f.Line {
			t.Errorf("unexpected finding %v", f)
		}
	}
}
