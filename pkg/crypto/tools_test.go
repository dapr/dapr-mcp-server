package cryptography

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"testing"

	dapr "github.com/dapr/go-sdk/client"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr-mcp-server/internal/toolkit"
	"github.com/dapr/dapr-mcp-server/test/mocks"
)

func newTestHandler(client CryptoClient) (*handler, *bytes.Buffer) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return &handler{client: client, inst: toolkit.Instrumentation{Logger: logger}}, &buf
}

func textOf(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	require.NotEmpty(t, res.Content)
	text, ok := res.Content[0].(*mcp.TextContent)
	require.True(t, ok)
	return text.Text
}

type errorReader struct{}

func (errorReader) Read([]byte) (int, error) { return 0, errors.New("read error") }

func TestEncryptTool(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		args          EncryptArgs
		stream        io.Reader
		encryptErr    error
		wantKey       string
		wantAlgorithm string
		wantErr       string
		notWantErr    string
		wantCipher    string
	}{
		{
			name:          "defaults applied",
			args:          EncryptArgs{ComponentName: "vault", PlainText: "secret"},
			stream:        bytes.NewReader([]byte{0x00, 0xff, 0x10}),
			wantKey:       DefaultKeyName,
			wantAlgorithm: DefaultKeyWrapAlgorithm,
			wantCipher:    base64.StdEncoding.EncodeToString([]byte{0x00, 0xff, 0x10}),
		},
		{
			name:          "caller selects RSA for compatibility",
			args:          EncryptArgs{ComponentName: "vault", PlainText: "secret", KeyName: "rsa-private-key.pem", KeyWrapAlgorithm: "RSA"},
			stream:        bytes.NewReader([]byte("c")),
			wantKey:       "rsa-private-key.pem",
			wantAlgorithm: "RSA",
			wantCipher:    base64.StdEncoding.EncodeToString([]byte("c")),
		},
		{
			name:          "caller selects RSA-OAEP-256 for compatibility",
			args:          EncryptArgs{ComponentName: "vault", PlainText: "secret", KeyName: "rsa-private-key.pem", KeyWrapAlgorithm: "RSA-OAEP-256"},
			stream:        bytes.NewReader([]byte("c")),
			wantKey:       "rsa-private-key.pem",
			wantAlgorithm: "RSA-OAEP-256",
			wantCipher:    base64.StdEncoding.EncodeToString([]byte("c")),
		},
		{
			name:          "caller key and algorithm",
			args:          EncryptArgs{ComponentName: "vault", PlainText: "secret", KeyName: "mykey", KeyWrapAlgorithm: "A256KW"},
			stream:        bytes.NewReader([]byte("c")),
			wantKey:       "mykey",
			wantAlgorithm: "A256KW",
			wantCipher:    base64.StdEncoding.EncodeToString([]byte("c")),
		},
		{
			name:          "encrypt error",
			args:          EncryptArgs{ComponentName: "vault", PlainText: "secret"},
			encryptErr:    errors.New("key not found"),
			wantKey:       DefaultKeyName,
			wantAlgorithm: DefaultKeyWrapAlgorithm,
			wantErr:       `encrypt with component "vault": key not found (` + defaultKeyHint + ")",
		},
		{
			name:          "encrypt error with a non-default algorithm has no default key hint",
			args:          EncryptArgs{ComponentName: "vault", PlainText: "secret", KeyWrapAlgorithm: "A128KW"},
			encryptErr:    errors.New("invalid key"),
			wantKey:       DefaultKeyName,
			wantAlgorithm: "A128KW",
			wantErr:       `encrypt with component "vault": invalid key`,
			notWantErr:    "no keyName was given",
		},
		{
			name:          "encrypt error with caller key has no default key hint",
			args:          EncryptArgs{ComponentName: "vault", PlainText: "secret", KeyName: "mykey", KeyWrapAlgorithm: "A256KW"},
			encryptErr:    errors.New("key not found"),
			wantKey:       "mykey",
			wantAlgorithm: "A256KW",
			wantErr:       `encrypt with component "vault": key not found`,
			notWantErr:    DefaultKeyName,
		},
		{
			name:          "caller key without algorithm keeps the RSA wrap",
			args:          EncryptArgs{ComponentName: "vault", PlainText: "secret", KeyName: "rsa-private-key.pem"},
			stream:        bytes.NewReader([]byte("c")),
			wantKey:       "rsa-private-key.pem",
			wantAlgorithm: "RSA",
			wantCipher:    base64.StdEncoding.EncodeToString([]byte("c")),
		},
		{
			name:          "read error",
			args:          EncryptArgs{ComponentName: "vault", PlainText: "secret"},
			stream:        errorReader{},
			wantKey:       DefaultKeyName,
			wantAlgorithm: DefaultKeyWrapAlgorithm,
			wantErr:       "read encrypted stream",
		},
		{name: "missing plain text", args: EncryptArgs{ComponentName: "vault"}, wantErr: "plainText"},
		{name: "missing component", args: EncryptArgs{PlainText: "x"}, wantErr: "componentName"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			mockClient := new(mocks.MockDaprClient)
			if tt.wantKey != "" {
				var ret any
				if tt.stream != nil {
					ret = tt.stream
				}
				mockClient.On("Encrypt", mock.Anything, mock.Anything, dapr.EncryptOptions{
					ComponentName:    tt.args.ComponentName,
					KeyName:          tt.wantKey,
					KeyWrapAlgorithm: tt.wantAlgorithm,
				}).Return(ret, tt.encryptErr)
			}
			h, logs := newTestHandler(mockClient)

			res, structured, err := h.encrypt(context.Background(), nil, tt.args)
			require.NoError(t, err)
			mockClient.AssertExpectations(t)
			if tt.wantErr != "" {
				require.True(t, res.IsError)
				assert.Contains(t, textOf(t, res), tt.wantErr)
				if tt.notWantErr != "" {
					assert.NotContains(t, textOf(t, res), tt.notWantErr)
				}
				return
			}
			require.False(t, res.IsError)
			assert.Equal(t, tt.wantCipher, structured.(map[string]string)["cipher_text"])
			assert.Contains(t, textOf(t, res), tt.wantCipher, "text content must carry the cipher text")
			assert.NotContains(t, logs.String(), tt.args.PlainText)
		})
	}
}

func TestResolveKey(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		keyName       string
		algorithm     string
		wantKey       string
		wantAlgorithm string
	}{
		{name: "neither given", wantKey: DefaultKeyName, wantAlgorithm: DefaultKeyWrapAlgorithm},
		{name: "blank values count as not given", keyName: " ", algorithm: "\t", wantKey: DefaultKeyName, wantAlgorithm: DefaultKeyWrapAlgorithm},
		{name: "legacy key only", keyName: LegacyKeyName, wantKey: LegacyKeyName, wantAlgorithm: LegacyKeyWrapAlgorithm},
		{name: "other key only", keyName: "mykey", wantKey: "mykey", wantAlgorithm: LegacyKeyWrapAlgorithm},
		{name: "default key only", keyName: DefaultKeyName, wantKey: DefaultKeyName, wantAlgorithm: DefaultKeyWrapAlgorithm},
		{name: "versioned default key only", keyName: DefaultKeyName + "/1", wantKey: DefaultKeyName + "/1", wantAlgorithm: DefaultKeyWrapAlgorithm},
		{name: "key sharing the default key's prefix", keyName: DefaultKeyName + "-old", wantKey: DefaultKeyName + "-old", wantAlgorithm: LegacyKeyWrapAlgorithm},
		{name: "RSA only", algorithm: "RSA", wantKey: LegacyKeyName, wantAlgorithm: "RSA"},
		{name: "RSA-OAEP-256 only", algorithm: "RSA-OAEP-256", wantKey: LegacyKeyName, wantAlgorithm: "RSA-OAEP-256"},
		{name: "A256KW only", algorithm: "A256KW", wantKey: DefaultKeyName, wantAlgorithm: "A256KW"},
		{name: "lowercase rsa is passed through, not treated as RSA", algorithm: "rsa", wantKey: DefaultKeyName, wantAlgorithm: "rsa"},
		{name: "both given", keyName: "mykey", algorithm: "RSA-OAEP-256", wantKey: "mykey", wantAlgorithm: "RSA-OAEP-256"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			key, algorithm := resolveKey(tt.keyName, tt.algorithm)
			assert.Equal(t, tt.wantKey, key)
			assert.Equal(t, tt.wantAlgorithm, algorithm)
		})
	}
}

// TestEncryptDefaultsToSymmetricKeyWrap checks that encrypt_data with no key
// name and no algorithm asks Dapr for an A256KW wrap with the default
// 256-bit symmetric key, not an RSA wrap.
func TestEncryptDefaultsToSymmetricKeyWrap(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "A256KW", DefaultKeyWrapAlgorithm)
	assert.Equal(t, "symmetric-key-256", DefaultKeyName)

	mockClient := new(mocks.MockDaprClient)
	mockClient.On("Encrypt", mock.Anything, mock.Anything, dapr.EncryptOptions{
		ComponentName:    "vault",
		KeyName:          "symmetric-key-256",
		KeyWrapAlgorithm: "A256KW",
	}).Return(bytes.NewReader([]byte("c")), nil)
	h, _ := newTestHandler(mockClient)

	res, _, err := h.encrypt(context.Background(), nil, EncryptArgs{ComponentName: "vault", PlainText: "secret"})
	require.NoError(t, err)
	require.False(t, res.IsError, textOf(t, res))
	mockClient.AssertExpectations(t)
}

// TestDecryptPassesCipherTextUnchanged checks that decrypt_data takes no key
// wrap argument and hands Dapr the cipher text bytes unchanged, so Dapr can
// read the key and algorithm from the cipher text header. The client is a
// mock, so this does not show that Dapr decrypts RSA-wrapped data.
func TestDecryptPassesCipherTextUnchanged(t *testing.T) {
	t.Parallel()
	_, hasAlgorithm := reflect.TypeFor[DecryptArgs]().FieldByName("KeyWrapAlgorithm")
	assert.False(t, hasAlgorithm, "decrypt_data must read the key wrap algorithm from the cipher text header")

	const plainText = "encrypted with the old RSA default"
	cipher := []byte("dapr.io/enc/v1\n{\"k\":\"rsa-private-key.pem\",\"kw\":\"RSA\"}\n\x00\x9f\xff")

	mockClient := new(mocks.MockDaprClient)
	mockClient.On("Decrypt", mock.Anything, mock.MatchedBy(func(r io.Reader) bool {
		b, err := io.ReadAll(r)
		return err == nil && bytes.Equal(b, cipher)
	}), dapr.DecryptOptions{ComponentName: "vault"}).Return(bytes.NewReader([]byte(plainText)), nil)
	h, _ := newTestHandler(mockClient)

	res, out, err := h.decrypt(context.Background(), nil, DecryptArgs{
		ComponentName: "vault",
		CipherText:    base64.StdEncoding.EncodeToString(cipher),
	})
	require.NoError(t, err)
	require.False(t, res.IsError, textOf(t, res))
	assert.Equal(t, plainText, out.(map[string]string)["plain_text"])
	mockClient.AssertExpectations(t)
}

func TestDecryptTool(t *testing.T) {
	t.Parallel()
	validCipher := base64.StdEncoding.EncodeToString([]byte{0x01, 0x02})
	tests := []struct {
		name       string
		args       DecryptArgs
		stream     io.Reader
		decryptErr error
		callsSDK   bool
		wantErr    string
		wantPlain  string
	}{
		{
			name:      "success uses header key by default",
			args:      DecryptArgs{ComponentName: "vault", CipherText: validCipher},
			stream:    bytes.NewReader([]byte("hello")),
			callsSDK:  true,
			wantPlain: "hello",
		},
		{
			name:      "explicit key name",
			args:      DecryptArgs{ComponentName: "vault", CipherText: validCipher, KeyName: "mykey"},
			stream:    bytes.NewReader([]byte("hello")),
			callsSDK:  true,
			wantPlain: "hello",
		},
		{
			name:       "decrypt error",
			args:       DecryptArgs{ComponentName: "vault", CipherText: validCipher},
			decryptErr: errors.New("key mismatch"),
			callsSDK:   true,
			wantErr:    `decrypt with component "vault": key mismatch`,
		},
		{
			name:     "read error",
			args:     DecryptArgs{ComponentName: "vault", CipherText: validCipher},
			stream:   errorReader{},
			callsSDK: true,
			wantErr:  "read decrypted stream",
		},
		{name: "invalid base64", args: DecryptArgs{ComponentName: "vault", CipherText: "not base64!"}, wantErr: "cipherText is not valid base64"},
		{name: "missing cipher text", args: DecryptArgs{ComponentName: "vault"}, wantErr: "cipherText"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			mockClient := new(mocks.MockDaprClient)
			if tt.callsSDK {
				var ret any
				if tt.stream != nil {
					ret = tt.stream
				}
				mockClient.On("Decrypt", mock.Anything, mock.Anything, dapr.DecryptOptions{
					ComponentName: tt.args.ComponentName,
					KeyName:       tt.args.KeyName,
				}).Return(ret, tt.decryptErr)
			}
			h, _ := newTestHandler(mockClient)

			res, structured, err := h.decrypt(context.Background(), nil, tt.args)
			require.NoError(t, err)
			mockClient.AssertExpectations(t)
			if !tt.callsSDK {
				assert.Empty(t, mockClient.Calls)
			}
			if tt.wantErr != "" {
				require.True(t, res.IsError)
				assert.Contains(t, textOf(t, res), tt.wantErr)
				return
			}
			require.False(t, res.IsError)
			assert.Equal(t, tt.wantPlain, structured.(map[string]string)["plain_text"])
			assert.Contains(t, textOf(t, res), tt.wantPlain, "text content must carry the plain text")
		})
	}
}

// TestEncryptDecryptRoundTrip checks that binary cipher bytes survive the
// trip through the tool results: decrypt must hand Dapr exactly the bytes
// encrypt received from Dapr.
func TestEncryptDecryptRoundTrip(t *testing.T) {
	t.Parallel()
	const plainText = "round trip message"
	cipher := []byte{0x00, 0x9f, 0xff, 0x22, '"', '\\', 0x7f}

	mockClient := new(mocks.MockDaprClient)
	mockClient.On("Encrypt", mock.Anything, mock.MatchedBy(func(r io.Reader) bool {
		b, err := io.ReadAll(r)
		return err == nil && string(b) == plainText
	}), mock.Anything).Return(bytes.NewReader(cipher), nil)
	mockClient.On("Decrypt", mock.Anything, mock.MatchedBy(func(r io.Reader) bool {
		b, err := io.ReadAll(r)
		return err == nil && bytes.Equal(b, cipher)
	}), mock.Anything).Return(bytes.NewReader([]byte(plainText)), nil)

	h, _ := newTestHandler(mockClient)

	encRes, encOut, err := h.encrypt(context.Background(), nil, EncryptArgs{ComponentName: "vault", PlainText: plainText})
	require.NoError(t, err)
	require.False(t, encRes.IsError)
	cipherText := encOut.(map[string]string)["cipher_text"]

	decRes, decOut, err := h.decrypt(context.Background(), nil, DecryptArgs{ComponentName: "vault", CipherText: cipherText})
	require.NoError(t, err)
	require.False(t, decRes.IsError, textOf(t, decRes))
	assert.Equal(t, plainText, decOut.(map[string]string)["plain_text"])
	mockClient.AssertExpectations(t)
}

func TestRegisterTools(t *testing.T) {
	t.Parallel()
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v1.0.0"}, nil)
	RegisterTools(server, new(mocks.MockDaprClient), nil)
}
