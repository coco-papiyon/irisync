package httpapi

import (
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"strings"
	"unicode"
)

type Endpoint struct {
	Address  string
	TLS      *tls.Config
	loopback bool
	auth     bool
	token    [sha256.Size]byte
}

func NewEndpoint(address, cert, key, tokenFile string) (Endpoint, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return Endpoint{}, errors.New("invalid HTTP listen address")
	}
	if strings.EqualFold(host, "localhost") {
		host = "127.0.0.1"
	}
	ip, _ := netip.ParseAddr(host)
	ep := Endpoint{Address: net.JoinHostPort(host, port), loopback: ip.IsValid() && ip.Unmap().IsLoopback(), auth: tokenFile != ""}
	if !ep.loopback && (cert == "" || key == "" || !ep.auth) {
		return Endpoint{}, errors.New("external HTTP listening requires TLS and bearer authentication")
	}
	if (cert == "") != (key == "") {
		return Endpoint{}, errors.New("TLS certificate and key are both required")
	}
	if cert != "" {
		pair, err := tls.LoadX509KeyPair(cert, key)
		if err != nil {
			return Endpoint{}, errors.New("could not load HTTP TLS certificate and key")
		}
		ep.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair}}
	}
	if ep.auth {
		f, err := os.Open(tokenFile)
		if err != nil {
			return Endpoint{}, errors.New("could not read HTTP bearer token")
		}
		defer f.Close()
		raw, err := io.ReadAll(io.LimitReader(f, 4097))
		token := strings.TrimRight(string(raw), "\r\n")
		if err != nil || len(raw) > 4096 || len(token) < 32 || strings.ContainsFunc(token, func(r rune) bool {
			return unicode.IsSpace(r) || unicode.IsControl(r) || r > unicode.MaxASCII
		}) {
			return Endpoint{}, errors.New("invalid HTTP bearer token")
		}
		ep.token = sha256.Sum256([]byte(token))
	}
	return ep, nil
}

func loopbackHost(host string) bool {
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	} else if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.Unmap().IsLoopback()
}

func sameOrigin(r *http.Request) bool {
	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		return true
	}
	if len(origins) != 1 {
		return false
	}
	u, err := url.Parse(origins[0])
	if err != nil || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
		return false
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return u.Scheme == scheme && strings.EqualFold(u.Host, r.Host)
}

func (e Endpoint) protect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if e.TLS != nil && r.TLS == nil {
			writeProblem(w, http.StatusUpgradeRequired, "tls_required", "TLS is required")
			return
		}
		if e.loopback && !loopbackHost(r.Host) {
			writeProblem(w, http.StatusForbidden, "invalid_host", "Host is not permitted")
			return
		}
		if !sameOrigin(r) || r.Header.Get("Sec-Fetch-Site") == "cross-site" {
			writeProblem(w, http.StatusForbidden, "invalid_origin", "Origin is not permitted")
			return
		}
		if r.URL.RawQuery != "" || r.URL.ForceQuery {
			writeProblem(w, http.StatusBadRequest, "invalid_query", "This endpoint does not accept query parameters")
			return
		}
		if location := r.URL.EscapedPath(); path.Clean(location) != location {
			writeProblem(w, http.StatusNotFound, "not_found", "Endpoint not found")
			return
		}
		if e.auth {
			authorization := r.Header.Values("Authorization")
			if len(authorization) == 1 {
				if scheme, value, ok := strings.Cut(authorization[0], " "); ok && strings.EqualFold(scheme, "Bearer") {
					digest := sha256.Sum256([]byte(value))
					if subtle.ConstantTimeCompare(digest[:], e.token[:]) == 1 {
						next.ServeHTTP(w, r)
						return
					}
				}
			}
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeProblem(w, http.StatusUnauthorized, "unauthorized", "Bearer authentication is required")
			return
		}
		next.ServeHTTP(w, r)
	})
}
