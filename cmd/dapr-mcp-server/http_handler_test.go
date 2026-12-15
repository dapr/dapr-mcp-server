package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-jose/go-jose/v4"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr-mcp-server/pkg/auth"
	"github.com/dapr/dapr-mcp-server/pkg/health"
)

func newReadyHealthHandler() *health.Handler {
	h := health.NewHandler(nil, "test", discardLogger())
	h.SetStartupDone(true)
	h.SetReady(true)
	return h
}

func newTestMCPServer() *mcp.Server {
	return mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v0.0.0"}, nil)
}

// clearAuthEnv makes the auth configuration independent of the developer's environment.
func clearAuthEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"AUTH_ENABLED", "AUTH_MODE", "AUTH_SKIP_PATHS",
		"OIDC_ENABLED", "SPIFFE_ENABLED", "DAPR_SENTRY_ENABLED",
		"DAPR_SENTRY_JWKS_URL", "DAPR_SENTRY_TRUST_DOMAIN", "DAPR_SENTRY_AUDIENCE",
		"DAPR_SENTRY_ISSUER", "DAPR_SENTRY_JWKS_REFRESH_INTERVAL",
		corsOriginEnv,
	} {
		t.Setenv(key, "")
	}
}

func enableSentryAuth(t *testing.T, jwksURL string) {
	t.Helper()
	t.Setenv("AUTH_MODE", string(auth.ModeDaprSentry))
	t.Setenv("DAPR_SENTRY_JWKS_URL", jwksURL)
	t.Setenv("DAPR_SENTRY_TRUST_DOMAIN", "example.test")
	t.Setenv("DAPR_SENTRY_AUDIENCE", "dapr-mcp-server")
}

func newJWKSServer(t *testing.T, status int) *httptest.Server {
	t.Helper()
	body := testJWKS(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func serve(handler http.Handler, method, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec
}

// These tests use t.Setenv, so they cannot run in parallel.

func TestBuildHTTPHandlerAuthDisabled(t *testing.T) {
	clearAuthEnv(t)

	handler, _, err := buildHTTPHandler(context.Background(), newTestMCPServer(), nil, newReadyHealthHandler(), nil, discardLogger())
	require.NoError(t, err)

	for _, path := range []string{health.LivenessPath, health.ReadinessPath, health.StartupPath} {
		assert.Equal(t, http.StatusOK, serve(handler, http.MethodGet, path).Code, path)
	}
	assert.NotEqual(t, http.StatusUnauthorized, serve(handler, http.MethodPost, "/").Code, "no auth in disabled mode")
	assert.Empty(t, serve(handler, http.MethodGet, health.LivenessPath).Header().Get("Access-Control-Allow-Origin"))
}

func TestBuildHTTPHandlerHealthBypassesAuth(t *testing.T) {
	clearAuthEnv(t)
	enableSentryAuth(t, newJWKSServer(t, http.StatusOK).URL)

	handler, _, err := buildHTTPHandler(context.Background(), newTestMCPServer(), nil, newReadyHealthHandler(), nil, discardLogger())
	require.NoError(t, err)

	for _, path := range []string{health.LivenessPath, health.ReadinessPath, health.StartupPath} {
		assert.Equal(t, http.StatusOK, serve(handler, http.MethodGet, path).Code, path)
	}
	assert.Equal(t, http.StatusUnauthorized, serve(handler, http.MethodPost, "/").Code, "MCP endpoint requires a token")
}

func TestBuildHTTPHandlerHybridSentry(t *testing.T) {
	clearAuthEnv(t)
	enableSentryAuth(t, newJWKSServer(t, http.StatusOK).URL)
	t.Setenv("AUTH_MODE", string(auth.ModeHybrid))
	t.Setenv("DAPR_SENTRY_ENABLED", "true")

	handler, _, err := buildHTTPHandler(context.Background(), newTestMCPServer(), nil, newReadyHealthHandler(), nil, discardLogger())
	require.NoError(t, err)
	assert.Equal(t, http.StatusUnauthorized, serve(handler, http.MethodPost, "/").Code)
}

func TestBuildHTTPHandlerCORSFromEnv(t *testing.T) {
	clearAuthEnv(t)
	t.Setenv(corsOriginEnv, testOrigin)

	handler, _, err := buildHTTPHandler(context.Background(), newTestMCPServer(), nil, newReadyHealthHandler(), nil, discardLogger())
	require.NoError(t, err)

	assert.Equal(t, testOrigin, serve(handler, http.MethodGet, health.LivenessPath).Header().Get("Access-Control-Allow-Origin"))
}

func TestBuildHTTPHandlerErrors(t *testing.T) {
	tests := []struct {
		name    string
		jwksURL func(t *testing.T) string
		wantErr string
	}{
		{
			name:    "invalid auth configuration",
			jwksURL: func(*testing.T) string { return "" },
			wantErr: "invalid authentication configuration",
		},
		{
			name:    "authenticator initialization fails",
			jwksURL: func(t *testing.T) string { return newJWKSServer(t, http.StatusInternalServerError).URL },
			wantErr: "initialize authenticators",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearAuthEnv(t)
			enableSentryAuth(t, tt.jwksURL(t))

			handler, _, err := buildHTTPHandler(context.Background(), newTestMCPServer(), nil, newReadyHealthHandler(), nil, discardLogger())
			assert.ErrorContains(t, err, tt.wantErr)
			assert.Nil(t, handler)
		})
	}
}

func TestBuildInstructionsMentionsGetComponents(t *testing.T) {
	t.Parallel()
	assert.Contains(t, buildInstructions(true), "get_components")
	assert.Contains(t, buildInstructions(true), "terminate_workflow")
}

func TestBuildInstructionsWithoutWorkflows(t *testing.T) {
	t.Parallel()
	instructions := buildInstructions(false)
	assert.Contains(t, instructions, "get_components")
	assert.NotContains(t, instructions, "terminate_workflow")
	assert.Contains(t, instructions, "\n\n### Tool Call Validity", "sections stay separated by a blank line")
}

func TestFlagOrEnv(t *testing.T) {
	t.Parallel()
	tests := []struct {
		flag bool
		env  string
		want bool
	}{
		{false, "", false},
		{true, "", true},
		{false, "true", true},
		{false, "TRUE", true},
		{false, "1", true},
		{false, "false", false},
		{false, "yes please", false},
		{true, "false", true},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, flagOrEnv(tt.flag, tt.env), "flag=%v env=%q", tt.flag, tt.env)
	}
}

// testJWKS returns a key set holding one freshly generated signing key,
// since the Sentry authenticator treats an empty key set as a failed fetch.
func testJWKS(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	body, err := json.Marshal(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{
		Key:       key.Public(),
		KeyID:     "test-key",
		Algorithm: string(jose.ES256),
		Use:       "sig",
	}}})
	require.NoError(t, err)
	return body
}

func TestBuildHTTPHandlerRejectsRemovedSkipPaths(t *testing.T) {
	clearAuthEnv(t)
	enableSentryAuth(t, newJWKSServer(t, http.StatusOK).URL)
	t.Setenv("AUTH_SKIP_PATHS", "/")

	handler, _, err := buildHTTPHandler(context.Background(), newTestMCPServer(), nil, newReadyHealthHandler(), nil, discardLogger())

	require.ErrorIs(t, err, auth.ErrAuthSkipPathsRemoved)
	assert.Nil(t, handler)
}
