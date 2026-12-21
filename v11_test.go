package sailor

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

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

// C-70: credential-less sailor://<host>[:<port>]/<ns>/<app>[?scheme=https] parses cleanly.
func TestC70_CredentialLessURI(t *testing.T) {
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

// C-71, C-72: PULL sends X-Sailor-Decrypt: server and decodes server-decrypted secrets without keys.
func TestC71And72_PullServerDecryptedWithoutKeys(t *testing.T) {
	te := newTestEnv(t)
	var (
		mu        sync.Mutex
		sawHeader string
		sawToken  string
	)
	client := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodGet {
				mu.Lock()
				sawHeader = req.Header.Get("X-Sailor-Decrypt")
				sawToken = req.Header.Get("x-token")
				mu.Unlock()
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

	mu.Lock()
	gotHeader, gotToken := sawHeader, sawToken
	mu.Unlock()
	if gotHeader != "server" {
		t.Fatalf("X-Sailor-Decrypt = %q, want %q", gotHeader, "server")
	}
	if gotToken != "slr_app_opaque_token_value" {
		t.Fatalf("x-token = %q, want opaque app token", gotToken)
	}

	got, err := Get[secrets](c, "secret")
	if err != nil || got.DBPass != "s3cr3t" {
		t.Fatalf("Get(secret) = %+v, err=%v; want db_pass=s3cr3t", got, err)
	}
}

// C-73: PULL poll update with a new server-decrypted secret updates value and emits resource.changed.
func TestC73_PullPollUpdateServerDecrypted(t *testing.T) {
	te := newTestEnv(t)
	var (
		mu      sync.Mutex
		body    = `{"db_pass":"v1"}`
		version = "1"
	)
	client := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodGet {
				mu.Lock()
				b, v := body, version
				mu.Unlock()
				return makeHTTPResp(200, b, map[string]string{
					"x-resource-version":   v,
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
				FetchDef: opts.FetchDefinition{Fetch: opts.PULL, PullInterval: 10 * time.Second},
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

	mu.Lock()
	body, version = `{"db_pass":"v2"}`, "2"
	mu.Unlock()
	tick(t, te, 10*time.Second)
	te.clock.awaitWaiter(t, 10*time.Second)

	got, err := Get[secrets](c, "secret")
	if err != nil || got.DBPass != "v2" {
		t.Fatalf("Get(secret) after poll = %+v, err=%v; want v2", got, err)
	}
	if te.log.count("resource.changed") != 1 {
		t.Fatalf("resource.changed count = %d, want 1", te.log.count("resource.changed"))
	}
}

// C-74, C-75: DEV cold cache writes 0700/0600 with decrypted sidecar, and local plaintext overrides work without keys.
func TestC74And75_DevServerDecryptedCacheAndLocalOverride(t *testing.T) {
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
	metaFile := cacheFile + ".meta.json"
	dirInfo, err := os.Stat(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("cache dir mode = %o, want 0700", dirInfo.Mode().Perm())
	}
	for _, p := range []string{cacheFile, metaFile} {
		fileInfo, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if fileInfo.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode = %o, want 0600", p, fileInfo.Mode().Perm())
		}
	}
	metaRaw, err := os.ReadFile(metaFile)
	if err != nil {
		t.Fatal(err)
	}
	var meta devMeta
	if err := json.Unmarshal(metaRaw, &meta); err != nil || !meta.Decrypted {
		t.Fatalf("sidecar meta = %s, err=%v; want decrypted=true", string(metaRaw), err)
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

// C-76: VOLUME encrypted resource with empty SecretKey reads plaintext JSON directly.
func TestC76_VolumePlaintextSecretWithoutSecretKey(t *testing.T) {
	te := newTestEnv(t)
	te.env["SAILOR_URI"] = "sailor://sailor.internal:7766/payments/checkout?scheme=https"
	te.env["SAILOR_TOKEN"] = "slr_app_opaque_token"
	te.fs.set("/etc/sailor/secret/_secret", []byte(`{"db_pass":"vol-plain"}`))

	type volSecrets struct {
		DBPass string `json:"db_pass"`
	}
	watchFalse := false
	c := te.newConsumer(t, opts.InitOption{
		Watch:     &watchFalse,
		Resources: []opts.ResourceOption{SecretsDefault[volSecrets]()},
	})
	if err := c.Start(context.Background()); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer c.Close()

	got, err := Get[volSecrets](c, "secret")
	if err != nil || got.DBPass != "vol-plain" {
		t.Fatalf("Get(secret) = %+v, err=%v; want vol-plain", got, err)
	}
}
