package httpapi

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDashboardIsPublicOnlyWhenEmbeddedAndKeepsAPIAuthorized(t *testing.T) {
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte(hex.EncodeToString(secret[:])), 0600); err != nil {
		t.Fatal(err)
	}
	endpoint, err := NewEndpoint("127.0.0.1:8080", "", "", tokenFile)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(newTestAPI(t, endpoint, testBackend(t)))
	defer server.Close()
	client, root := server.Client(), server.URL
	exchange(t, client, http.MethodGet, root+"/api/v1/status", "", nil, http.StatusUnauthorized)
	exchange(t, client, http.MethodGet, root+"/api/v1/stream", "", nil, http.StatusUnauthorized)
	exchange(t, client, http.MethodPost, root+"/api/v1/pairs/pair/start", "", nil, http.StatusUnauthorized)
	exchange(t, client, http.MethodGet, root+"/", "", map[string]string{"Host": "untrusted.example"}, http.StatusForbidden)
	exchange(t, client, http.MethodGet, root+"/", "", map[string]string{"Origin": "http://untrusted.example"}, http.StatusForbidden)
	if !dashboardEnabled {
		exchange(t, client, http.MethodGet, root+"/", "", nil, http.StatusUnauthorized)
		return
	}

	page, headers := exchange(t, client, http.MethodGet, root+"/", "", nil, http.StatusOK)
	if !strings.Contains(string(page), "<title>Irisync") || !strings.Contains(headers.Get("Content-Security-Policy"), "connect-src 'self'") {
		t.Fatalf("dashboard HTML or policy missing")
	}
	assets, err := dashboardFiles.ReadDir("dashboard-dist/assets")
	if err != nil || len(assets) < 2 {
		t.Fatalf("missing built assets: %v", err)
	}
	for _, entry := range assets {
		exchange(t, client, http.MethodHead, root+"/assets/"+entry.Name(), "", nil, http.StatusOK)
		exchange(t, client, http.MethodGet, root+"/assets/"+entry.Name(), "", map[string]string{"Sec-Fetch-Site": "cross-site"}, http.StatusForbidden)
	}
	exchange(t, client, http.MethodGet, root+"/assets/missing.js", "", nil, http.StatusNotFound)
}
