package httpapi

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coco-papiyon/irisync/internal/config"
	"github.com/coco-papiyon/irisync/internal/state"
	"github.com/coco-papiyon/irisync/internal/syncplan"
)

func testBackend(t *testing.T) Backend {
	t.Helper()
	ctx := context.Background()
	store, err := state.Open(ctx, filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	pairs := []config.Pair{{ID: "pair", Startup: config.Stop, LocalPath: filepath.Join(t.TempDir(), "missing")}}
	manager, err := syncplan.NewPairManager(ctx, syncplan.Executor{Store: store}, pairs,
		config.Sync{MinDelay: time.Second, IdleDelay: time.Second, MaxDelay: time.Second},
		config.Performance{MaxConcurrentPairs: 1, MaxTransfersPerPair: 1}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(manager.Close)
	return Backend{Store: store, Manager: manager, Config: func() Configuration { return Configuration{Listen: "127.0.0.1:8080"} },
		Reload:  func() error { return ErrInvalidConfig },
		Startup: func(id string, mode config.Startup) error { return manager.SetStartup(id, config.Stop, mode) }}
}

func newTestAPI(t *testing.T, endpoint Endpoint, backend Backend) *API {
	t.Helper()
	api, err := New(context.Background(), endpoint, backend)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(api.Close)
	return api
}

func exchange(t *testing.T, client *http.Client, method, url, body string, headers map[string]string, want int) ([]byte, http.Header) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for key, value := range headers {
		if key == "Host" {
			req.Host = value
		} else {
			req.Header.Set(key, value)
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != want {
		t.Fatalf("%s %s: status=%d body=%s error=%v", method, req.URL.Path, resp.StatusCode, data, err)
	}
	return data, resp.Header
}

func awaitOperation(t *testing.T, client *http.Client, url string) operation {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		data, _ := exchange(t, client, http.MethodGet, url, "", nil, http.StatusOK)
		var op operation
		if err := json.Unmarshal(data, &op); err != nil {
			t.Fatal(err)
		}
		if op.State == "succeeded" || op.State == "failed" {
			return op
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("operation did not settle")
	return operation{}
}

func readSnapshot(t *testing.T, client *http.Client, url, cursor string, headers map[string]string) (string, statusView) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url+"/api/v1/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Last-Event-ID", cursor)
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("stream returned %d", resp.StatusCode)
	}
	var id string
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "id: ") {
			id = strings.TrimPrefix(line, "id: ")
		}
		if strings.HasPrefix(line, "data: ") {
			var snapshot statusView
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &snapshot); err != nil || id == "" {
				t.Fatalf("snapshot id %q: %v", id, err)
			}
			return id, snapshot
		}
	}
	t.Fatalf("missing snapshot: %v", scanner.Err())
	return "", statusView{}
}

func TestAPIAsyncOperationsAndSSEReconnect(t *testing.T) {
	endpoint, err := NewEndpoint("localhost:8080", "", "", "")
	if err != nil || endpoint.Address != "127.0.0.1:8080" {
		t.Fatalf("loopback endpoint: %q %v", endpoint.Address, err)
	}
	backend := testBackend(t)
	backend.Reload = func() error { return errors.Join(ErrInvalidConfig, errors.New("private diagnostic")) }
	api := newTestAPI(t, endpoint, backend)
	server := httptest.NewServer(api)
	defer server.Close()
	client := server.Client()
	client.Timeout = 5 * time.Second
	url := server.URL
	pair := url + "/api/v1/pairs/pair"
	id, initial := readSnapshot(t, client, url, "", nil)
	if len(initial.Pairs) != 1 || initial.Pairs[0].Actual != "stopped" || initial.Pairs[0].Progress.ScanTotal != nil {
		t.Fatalf("initial snapshot: %+v", initial)
	}
	exchange(t, client, http.MethodPost, pair+"/sync", "", nil, http.StatusConflict)
	exchange(t, client, http.MethodPost, pair+"/start", "", map[string]string{"Host": "untrusted.example"}, http.StatusForbidden)
	exchange(t, client, http.MethodPost, pair+"/start", "", map[string]string{"Origin": "https://untrusted.example"}, http.StatusForbidden)
	exchange(t, client, http.MethodGet, pair+"/start", "", nil, http.StatusMethodNotAllowed)
	exchange(t, client, http.MethodPost, pair+"/stop", `{"extra":true}`, nil, http.StatusBadRequest)
	exchange(t, client, http.MethodPost, pair+"/stop", strings.Repeat(" ", 17<<10), nil, http.StatusRequestEntityTooLarge)
	exchange(t, client, http.MethodGet, url+"/api/v1/pairs/unknown", "", nil, http.StatusNotFound)
	_, headers := exchange(t, client, http.MethodPost, pair+"/start", "", nil, http.StatusAccepted)
	if op := awaitOperation(t, client, url+headers.Get("Location")); op.State != "succeeded" {
		t.Fatalf("start operation: %+v", op)
	}
	nextID, resumed := readSnapshot(t, client, url, id, nil)
	if nextID == id || len(resumed.Pairs) != 1 || resumed.Pairs[0].Desired != state.Running {
		t.Fatalf("reconnected snapshot: %+v", resumed)
	}
	_, headers = exchange(t, client, http.MethodPost, pair+"/stop", `{"immediate":true}`, nil, http.StatusAccepted)
	if op := awaitOperation(t, client, url+headers.Get("Location")); op.State != "succeeded" {
		t.Fatalf("stop operation: %+v", op)
	}
	_, headers = exchange(t, client, http.MethodPut, pair+"/startup", `{"mode":"start"}`, nil, http.StatusAccepted)
	if op := awaitOperation(t, client, url+headers.Get("Location")); op.State != "succeeded" {
		t.Fatalf("startup operation: %+v", op)
	}
	_, headers = exchange(t, client, http.MethodPost, url+"/api/v1/config/reload", "", nil, http.StatusAccepted)
	if op := awaitOperation(t, client, url+headers.Get("Location")); op.State != "failed" || op.Error == nil || op.Error.Code != "invalid_config" ||
		strings.Contains(op.Error.Message, "private diagnostic") {
		t.Fatalf("reload operation: %+v", op)
	}
	raw, _ := exchange(t, client, http.MethodGet, pair, "", nil, http.StatusOK)
	var current pairView
	if err := json.Unmarshal(raw, &current); err != nil || current.Startup != config.Start || current.Desired != state.Stopped {
		t.Fatalf("policy modified runtime desire: %s %v", raw, err)
	}
}

func tlsFiles(t *testing.T) (string, string) {
	t.Helper()
	fixture := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer fixture.Close()
	pair := fixture.TLS.Certificates[0]
	keyData, err := x509.MarshalPKCS8PrivateKey(pair.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cert, key := filepath.Join(dir, "certificate.pem"), filepath.Join(dir, "key.pem")
	for name, data := range map[string][]byte{
		cert: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: pair.Certificate[0]}),
		key:  pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyData}),
	} {
		if err := os.WriteFile(name, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	return cert, key
}

func TestExternalEndpointRequiresTLSAndBearerForRESTAndSSE(t *testing.T) {
	cert, key := tlsFiles(t)
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		t.Fatal(err)
	}
	token := hex.EncodeToString(secret[:])
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte(token+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewEndpoint("0.0.0.0:8080", cert, key, ""); err == nil {
		t.Fatal("external listen accepted without bearer authentication")
	}
	if _, err := NewEndpoint(":8080", "", "", path); err == nil {
		t.Fatal("external listen accepted without TLS")
	}
	endpoint, err := NewEndpoint("0.0.0.0:8080", cert, key, path)
	if err != nil {
		t.Fatal(err)
	}
	api := newTestAPI(t, endpoint, testBackend(t))
	server := httptest.NewUnstartedServer(api)
	server.TLS = endpoint.TLS
	server.StartTLS()
	defer server.Close()
	client := server.Client()
	client.Timeout = 5 * time.Second
	url := server.URL
	for _, suffix := range []string{"/api/v1/status", "/api/v1/stream"} {
		_, headers := exchange(t, client, http.MethodGet, url+suffix, "", nil, http.StatusUnauthorized)
		if headers.Get("WWW-Authenticate") != "Bearer" {
			t.Fatal("missing bearer challenge")
		}
	}
	auth := map[string]string{"Authorization": "Bearer " + token}
	exchange(t, client, http.MethodGet, url+"/api/v1/status", "", auth, http.StatusOK)
	exchange(t, client, http.MethodGet, url+"/api/v1/status?access_token=ignored", "", auth, http.StatusBadRequest)
	_, snapshot := readSnapshot(t, client, url, "", auth)
	if len(snapshot.Pairs) != 1 {
		t.Fatal("no authenticated stream status")
	}
}
