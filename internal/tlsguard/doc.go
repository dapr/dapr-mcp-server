// Package tlsguard holds a test that keeps Go's hybrid post-quantum TLS key
// exchange (X25519MLKEM768 and friends) switched on.
//
// Go 1.24 and later offer the hybrid key exchange by default. The test walks
// every git-tracked file in the repository and fails when a change turns it
// off: a go directive below 1.24 in go.mod or go.work, a godebug default
// below go1.24, a tlsmlkem GODEBUG setting of zero outside a comment (in
// go.mod, go.work, Go source, a Dockerfile, YAML, shell, a Makefile, a .env
// file or JSON such as server.json), a CurvePreferences list without a hybrid
// curve, or a
// MaxVersion of TLS 1.2 or older. A CurvePreferences or MaxVersion value the
// test cannot read, such as a variable or a call, fails too: write it
// inline. Test files and test fixture directories are skipped.
//
// The package has no non-test code; run it with go test.
package tlsguard
