package sailor

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sailorhq/sailor-go/pkg/opts"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func makeHTTPResp(status int, body string, headers map[string]string) *http.Response {
	h := make(http.Header, len(headers))
	for k, v := range headers {
		h.Set(k, v)
	}
	return &http.Response{
		StatusCode: status,
		Header:     h,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestParseURI_AllowsCredentialLessURI(t *testing.T) {
	c, err := parseURI("sailor://sailor.internal:7766/payments/checkout?scheme=https")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if c.addr != "https://sailor.internal:7766" || c.namespace != "payments" || c.app != "checkout" {
		t.Fatalf("parsed = %+v", c)
	}
	if c.accessKey != "" || c.secretKey != "" {
		t.Fatalf("expected empty access/secret keys, got ak=%q sk=%q", c.accessKey, c.secretKey)
	}
}

func TestPull_ServerDecryptedEncryptedResourceWithoutKeys(t *testing.T) {
	te := newTestEnv(t)
	var sawHeader string
	var sawToken string
	client := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodGet {
				sawHeader = req.Header.Get("X-Sailor-Decrypt")
				sawToken = req.Header.Get("x-token")
				return makeHTTPResp(200, `{"db_pass":"s3cr3t"}`, map[string]string{
					"x-resource-version":   "3",
					"x-resource-encrypted": "true",
					"x-resource-decrypted": "true",
				}), nil
			}
			return makeHTTPResp(200, `{"message":"ok"}`, nil), nil
		}),
	}

	te.env["SAILOR_URI"] = "sailor://sailor.internal:7766/payments/checkout?scheme=https"
	te.env["SAILOR_TOKEN"] = "slr_app_opaque_token_value"

	type secrets struct {
		DBPass string `json:"db_pass"`
	}
	c := te.newConsumer(t, opts.InitOption{
		HTTPClient: client,
		Resources: []opts.ResourceOption{
			{
				Def:      opts.ResourceDefinition{Name: "secret", Lang: "json", Encrypted: true},
				FetchDef: opts.FetchDefinition{Fetch: opts.PULL, Once: true},
				Decode: func(raw []byte, decode opts.DecodeFunc) (any, error) {
					var s secrets
					return s, decode(raw, &s)
				},
			},
		},
	})

	if err := c.Start(context.Background()); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer c.Close()

	if sawHeader != "server" {
		t.Fatalf("X-Sailor-Decrypt = %q, want %q", sawHeader, "server")
	}
	if sawToken != "slr_app_opaque_token_value" {
		t.Fatalf("x-token = %q, want opaque app token", sawToken)
	}

	got, err := Get[secrets](c, "secret")
	if err != nil || got.DBPass != "s3cr3t" {
		t.Fatalf("Get(secret) = %+v, err=%v; want db_pass=s3cr3t", got, err)
	}
}

func TestDevMode_ServerDecryptedCachePermissionsAndLocalOverride(t *testing.T) {
	home := t.TempDir()
	sailorDir := filepath.Join(home, ".sailor")
	if err := os.MkdirAll(sailorDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgBytes, _ := json.Marshal(map[string]any{
		"env": "dev",
		"manifest": map[string]any{
			"envs": []map[string]string{{"name": "dev", "host": "https://sailor.dev.internal"}},
		},
		"tokens": map[string]string{"dev": "slr_usr_dev_token"},
	})
	if err := os.WriteFile(filepath.Join(sailorDir, "config"), cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	client := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodGet {
				return makeHTTPResp(200, `{"api_key":"from-server"}`, map[string]string{
					"x-resource-version":   "1",
					"x-resource-encrypted": "true",
					"x-resource-decrypted": "true",
				}), nil
			}
			return makeHTTPResp(200, `{"message":"ok"}`, nil), nil
		}),
	}

	te := newTestEnv(t)
	te.deps.fs = realFS{}
	te.deps.homeDir = func() (string, error) { return home, nil }

	type devSecrets struct {
		APIKey string `json:"api_key"`
	}
	watchFalse := false
	initOpt := opts.InitOption{
		HTTPClient:     client,
		UseLocalConfig: true,
		Watch:          &watchFalse,
		Connection:     &opts.ConnectionOption{Namespace: "payments", App: "checkout"},
		Resources:      []opts.ResourceOption{SecretsDevDefault[devSecrets]()},
	}

	c := te.newConsumer(t, initOpt)
	if err := c.Start(context.Background()); err != nil {
		t.Fatalf("cold Start failed: %v", err)
	}
	got, err := Get[devSecrets](c, "secret")
	c.Close()
	if err != nil || got.APIKey != "from-server" {
		t.Fatalf("cold Get = %+v, err=%v", got, err)
	}

	cacheDir := filepath.Join(home, ".sailor", "cache")
	cacheFile := filepath.Join(cacheDir, "payments-checkout-dev-secret.json")
	dirInfo, err := os.Stat(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("cache dir mode = %o, want 0700", dirInfo.Mode().Perm())
	}
	fileInfo, err := os.Stat(cacheFile)
	if err != nil {
		t.Fatal(err)
	}
	if fileInfo.Mode().Perm() != 0o600 {
		t.Fatalf("cache file mode = %o, want 0600", fileInfo.Mode().Perm())
	}

	// Simulate developer editing cache file locally in plaintext (local_override).
	if err := os.WriteFile(cacheFile, []byte(`{"api_key":"local-docker-override"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c2 := te.newConsumer(t, initOpt)
	if err := c2.Start(context.Background()); err != nil {
		t.Fatalf("override Start failed: %v", err)
	}
	defer c2.Close()
	got2, err := Get[devSecrets](c2, "secret")
	if err != nil || got2.APIKey != "local-docker-override" {
		t.Fatalf("override Get = %+v, err=%v", got2, err)
	}
}
