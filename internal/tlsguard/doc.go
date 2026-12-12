// Package tlsguard holds a test that keeps Go's hybrid post-quantum TLS key
// exchange (X25519MLKEM768 and friends) switched on.
//
// Go 1.24 and later offer the hybrid key exchange by default. The test walks
// every git-tracked file in the repository and fails when a change turns it
// off: a go directive below 1.24, a tlsmlkem GODEBUG setting of zero, a
// CurvePreferences list without a hybrid curve, or a MaxVersion of TLS 1.2 or
// older. Test files and test fixture directories are skipped.
//
// The package has no non-test code; run it with go test.
package tlsguard
