package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	rfcsig "github.com/dadrus/httpsig"
	vocab "github.com/go-ap/activitypub"
	"github.com/go-ap/httpsig"
	"github.com/lib/pq"
	"sive.rs/sivers/internal/xx"
)

// repeat init stuff from ding.go's main()
func TestMain(m *testing.M) {
	if err := xx.InitDB(false); err != nil {
		log.Fatal(err)
	}
	if err := InitActivityPub(); err != nil {
		log.Fatal(err)
	}
	if _, err := xx.DB.Exec(PGSETUP); err != nil {
		log.Fatalf("test setup: %v", err)
	}
	code := m.Run()
	if _, err := xx.DB.Exec(PGTEARDOWN); err != nil {
		log.Printf("test cleanup: %v", err)
		code = 1
	}
	xx.DB.Close()
	os.Exit(code)
}

// everything in activitypub.go
func TestActivityPub(t *testing.T) {
	mux := router()

	tests := []struct {
		name     string
		method   string
		path     string
		header   string
		body     string
		status   int
		contains string
	}{
		{"APClient /d", "GET", "/d", "Accept: application/activity+json", "", 200, "slow thinker, explorer, xenophile"},
		{"/d/", "GET", "/d/", "Accept: text/html", "", 303, `<a href="/d">See Other</a>`},
		{"/d/outbox", "GET", "/d/outbox", "Accept: application/activity+json", "", 200, "newer tweet"},
		{"/d/followers", "GET", "/d/followers", "Accept: application/activity+json", "", 200, `"id":"https://sive.rs/d/followers"`},
		{"/d/posts/2", "GET", "/d/posts/2", "Accept: application/activity+json", "", 200, "newer tweet"},
		{"unsigned inbox", "POST", "/d/inbox", "Accept: application/activity+json", "", 401, "inbox signature verification failed"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, tt.path, strings.NewReader(tt.body))
			if tt.header != "" {
				parts := strings.SplitN(tt.header, ": ", 2)
				req.Header.Set(parts[0], parts[1])
			}
			if tt.method == "POST" {
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			}
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != tt.status {
				t.Errorf("status = %d, want %d", rec.Code, tt.status)
			}
			resBody := rec.Body.String()
			if tt.path == "/d/followers" && (strings.Contains(resBody, `"totalItems"`) || strings.Contains(resBody, `"orderedItems"`)) {
				t.Errorf("public followers collection disclosed membership: %s", resBody)
			}
			if !strings.Contains(resBody, tt.contains) {
				t.Errorf("body doesn’t contain %q see:\n%q", tt.contains, resBody)
			}
		})
	}
}

// useTestHTTPSClient routes specific hostnames to local httptest TLS servers while
// keeping real HTTPS scheme validation and disallowRedirects enabled.
func useTestHTTPSClient(t *testing.T, routes map[string]*httptest.Server) {
	t.Helper()
	pool := x509.NewCertPool()
	addrs := make(map[string]string, len(routes))
	for host, srv := range routes {
		pool.AddCert(srv.Certificate())
		addrs[host] = srv.Listener.Addr().String()
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, _, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			target, ok := addrs[host]
			if !ok {
				return nil, fmt.Errorf("unexpected test dial to %s", addr)
			}
			return dialer.DialContext(ctx, network, target)
		},
	}
	orig := apHTTP
	apHTTP = &http.Client{
		Transport:     &safeRoundTripper{base: tr},
		Timeout:       5 * time.Second,
		CheckRedirect: disallowRedirects,
	}
	t.Cleanup(func() {
		apHTTP.CloseIdleConnections()
		apHTTP = orig
	})
}

func TestActivityPubInboxAuth(t *testing.T) {
	victimKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	attackerKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}

	encodePubPEM := func(pub *rsa.PublicKey) string {
		der, err := x509.MarshalPKIXPublicKey(pub)
		if err != nil {
			t.Fatal(err)
		}
		return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
	}

	victimActorURL := "https://victim.example.com/actor"
	victimSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/activity+json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"@context": []string{"https://www.w3.org/ns/activitystreams", "https://w3id.org/security/v1"},
			"type":     "Person",
			"id":       victimActorURL,
			"inbox":    victimActorURL + "/inbox",
			"publicKey": map[string]any{
				"id":           victimActorURL + "#main-key",
				"owner":        victimActorURL,
				"publicKeyPem": encodePubPEM(&victimKey.PublicKey),
			},
		})
	}))
	defer victimSrv.Close()

	// Attacker serves a PublicKey whose owner claims to be the victim, with attacker's key.
	attackerKeyURL := "https://attacker.example.com/key"
	attackerSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/activity+json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"@context":     "https://w3id.org/security/v1",
			"id":           attackerKeyURL,
			"owner":        victimActorURL,
			"publicKeyPem": encodePubPEM(&attackerKey.PublicKey),
		})
	}))
	defer attackerSrv.Close()

	useTestHTTPSClient(t, map[string]*httptest.Server{
		"victim.example.com":   victimSrv,
		"attacker.example.com": attackerSrv,
	})

	if _, err := xx.DB.Exec(
		"insert into followers (id, person_id, actor, inbox, profile, pubkey) values (3, 1, $1, $2, '{}', 'x')",
		victimActorURL, victimActorURL+"/inbox",
	); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = xx.DB.Exec("delete from followers where id = 3")
	})

	signReqOpts := func(keyID string, priv *rsa.PrivateKey, host string, date time.Time, signedHdrs []string, body []byte) *http.Request {
		req := httptest.NewRequest("POST", "https://"+host+"/d/inbox", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/activity+json")
		sum := sha256.Sum256(body)
		req.Header.Set("Digest", "SHA-256="+base64.StdEncoding.EncodeToString(sum[:]))
		req.Header.Set("Date", date.UTC().Format(http.TimeFormat))
		req.Host = host
		req.Header.Set("Host", host)
		signer := httpsig.NewSigner(keyID, priv, httpsig.RSASHA256, signedHdrs)
		if err := signer.Sign(req); err != nil {
			t.Fatal(err)
		}
		return req
	}
	signReq := func(keyID string, priv *rsa.PrivateKey, body []byte) *http.Request {
		return signReqOpts(keyID, priv, "sive.rs", time.Now(), []string{"(request-target)", "host", "date", "digest"}, body)
	}

	signRFCNoCreated := func(body []byte, createdParam string) *http.Request {
		req := httptest.NewRequest("POST", "https://sive.rs/d/inbox", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/activity+json")
		req.Host = "sive.rs"
		req.Header.Set("Host", "sive.rs")
		sum := sha256.Sum256(body)
		cd := "sha-256=:" + base64.StdEncoding.EncodeToString(sum[:]) + ":"
		req.Header.Set("Content-Digest", cd)
		sigParams := `("@method" "@authority" "@path" "content-digest");keyid="` + victimActorURL + `#main-key"` + createdParam
		base := fmt.Sprintf("\"@method\": POST\n\"@authority\": sive.rs\n\"@path\": /d/inbox\n\"content-digest\": %s\n\"@signature-params\": %s", cd, sigParams)
		digest := sha256.Sum256([]byte(base))
		sig, err := rsa.SignPKCS1v15(rand.Reader, victimKey, crypto.SHA256, digest[:])
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Signature-Input", "sig="+sigParams)
		req.Header.Set("Signature", "sig=:"+base64.StdEncoding.EncodeToString(sig)+":")
		return req
	}

	signRFCReq := func(t *testing.T, targetURL string, host string, body []byte, components []string, opts ...rfcsig.SignerOption) *http.Request {
		t.Helper()
		req := httptest.NewRequest("POST", targetURL, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/activity+json")
		req.Header.Set("Date", time.Now().UTC().Format(http.TimeFormat))
		req.Host = host
		req.Header.Set("Host", host)

		quoted := make([]string, len(components))
		for i, c := range components {
			quoted[i] = `"` + c + `"`
		}
		allOpts := []rfcsig.SignerOption{
			rfcsig.WithKeyID(victimActorURL + "#main-key"),
			rfcsig.WithComponents(quoted...),
			rfcsig.WithContentDigestAlgorithm(rfcsig.Sha256),
		}
		allOpts = append(allOpts, opts...)
		signer, err := rfcsig.NewSigner(rfcsig.Key{
			Algorithm: rfcsig.RsaPkcs1v15Sha256,
			Material:  victimKey,
		}, allOpts...)
		if err != nil {
			t.Fatal(err)
		}
		hdrs, err := signer.Sign(rfcsig.MessageFromRequest(req))
		if err != nil {
			t.Fatal(err)
		}
		req.Header = hdrs
		req.Body = io.NopCloser(bytes.NewReader(body))
		return req
	}

	undoBody := []byte(`{"@context":"https://www.w3.org/ns/activitystreams","type":"Undo","id":"` + victimActorURL + `/undo/1","actor":"` + victimActorURL + `","object":{"type":"Follow","actor":"` + victimActorURL + `","object":"https://sive.rs/d"}}`)
	otherBody := []byte(`{"@context":"https://www.w3.org/ns/activitystreams","type":"Create","id":"` + victimActorURL + `/create/1","actor":"` + victimActorURL + `","object":{"type":"Note","content":"hi"}}`)

	mux := router()

	assertFollowerPresent := func(t *testing.T) {
		t.Helper()
		var count int
		if err := xx.DB.QueryRow("select count(*) from followers where actor = $1", victimActorURL).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("victim follower was unexpectedly modified (count = %d)", count)
		}
	}

	t.Run("rejects key-owner impersonation", func(t *testing.T) {
		req := signReq(attackerKeyURL, attackerKey, undoBody)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401; body=%q", rec.Code, rec.Body.String())
		}
		assertFollowerPresent(t)
	})

	t.Run("rejects tampered body on draft signature", func(t *testing.T) {
		req := signReq(victimActorURL+"#main-key", victimKey, otherBody)
		req.Body = io.NopCloser(bytes.NewReader(undoBody))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401; body=%q", rec.Code, rec.Body.String())
		}
		assertFollowerPresent(t)
	})

	t.Run("rejects missing required signed headers on draft signature", func(t *testing.T) {
		cases := []struct {
			name string
			hdrs []string
		}{
			{"missing digest", []string{"(request-target)", "host", "date"}},
			{"missing request-target", []string{"host", "date", "digest"}},
			{"missing host", []string{"(request-target)", "date", "digest"}},
			{"missing date", []string{"(request-target)", "host", "digest"}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				req := signReqOpts(victimActorURL+"#main-key", victimKey, "sive.rs", time.Now(), tc.hdrs, undoBody)
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, req)
				if rec.Code != http.StatusUnauthorized {
					t.Fatalf("status = %d, want 401; body=%q", rec.Code, rec.Body.String())
				}
				assertFollowerPresent(t)
			})
		}
	})

	t.Run("rejects whitespace-smuggled headers parameter", func(t *testing.T) {
		req := signReqOpts(victimActorURL+"#main-key", victimKey, "sive.rs", time.Now(), []string{"date"}, undoBody)
		sig := req.Header.Get("Signature")
		req.Header.Set("Signature", strings.Replace(sig, `,headers="date"`, `, headers="(request-target) host date digest"`, 1))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401; body=%q", rec.Code, rec.Body.String())
		}
		assertFollowerPresent(t)
	})

	t.Run("rejects stale and future Date headers", func(t *testing.T) {
		for _, offset := range []time.Duration{-10 * time.Minute, 10 * time.Minute} {
			req := signReqOpts(victimActorURL+"#main-key", victimKey, "sive.rs", time.Now().Add(offset), []string{"(request-target)", "host", "date", "digest"}, undoBody)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("offset %v: status = %d, want 401; body=%q", offset, rec.Code, rec.Body.String())
			}
			assertFollowerPresent(t)
		}
	})

	t.Run("rejects X-Forwarded-Host spoofing on draft signature", func(t *testing.T) {
		req := signReqOpts(victimActorURL+"#main-key", victimKey, "attacker.example", time.Now(), []string{"(request-target)", "host", "date", "digest"}, undoBody)
		req.Header.Set("X-Forwarded-Host", "attacker.example")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401; body=%q", rec.Code, rec.Body.String())
		}
		assertFollowerPresent(t)
	})

	t.Run("rejects RFC 9421 missing required components or tampered body", func(t *testing.T) {
		cases := []struct {
			name string
			req  func(*testing.T) *http.Request
		}{
			{
				name: "missing content-digest",
				req: func(t *testing.T) *http.Request {
					return signRFCReq(t, "https://sive.rs/d/inbox", "sive.rs", undoBody, []string{"@method", "@authority", "@path"})
				},
			},
			{
				name: "tampered body with content-digest",
				req: func(t *testing.T) *http.Request {
					req := signRFCReq(t, "https://sive.rs/d/inbox", "sive.rs", otherBody, []string{"@method", "@authority", "@path", "content-digest"})
					req.Body = io.NopCloser(bytes.NewReader(undoBody))
					return req
				},
			},
			{
				name: "missing authority/host",
				req: func(t *testing.T) *http.Request {
					return signRFCReq(t, "https://sive.rs/d/inbox", "sive.rs", undoBody, []string{"@method", "@path", "content-digest"})
				},
			},
			{
				name: "missing path",
				req: func(t *testing.T) *http.Request {
					return signRFCReq(t, "https://sive.rs/d/inbox", "sive.rs", undoBody, []string{"@method", "@authority", "content-digest"})
				},
			},
			{
				name: "missing method",
				req: func(t *testing.T) *http.Request {
					return signRFCReq(t, "https://sive.rs/d/inbox", "sive.rs", undoBody, []string{"@authority", "@path", "content-digest"})
				},
			},
			{
				name: "missing created and date",
				req: func(t *testing.T) *http.Request {
					return signRFCNoCreated(undoBody, "")
				},
			},
			{
				name: "stale created timestamp",
				req: func(t *testing.T) *http.Request {
					return signRFCNoCreated(undoBody, fmt.Sprintf(";created=%d", time.Now().Add(-10*time.Minute).Unix()))
				},
			},
			{
				name: "X-Forwarded-Host spoofing",
				req: func(t *testing.T) *http.Request {
					req := signRFCReq(t, "https://attacker.example/d/inbox", "attacker.example", undoBody, []string{"@method", "@authority", "@path", "content-digest"})
					req.Header.Set("X-Forwarded-Host", "attacker.example")
					return req
				},
			},
			{
				name: "X-Forwarded-Proto spoofing",
				req: func(t *testing.T) *http.Request {
					req := signRFCReq(t, "http://sive.rs/d/inbox", "sive.rs", undoBody, []string{"@method", "@target-uri", "content-digest"})
					req.Header.Set("X-Forwarded-Proto", "http")
					return req
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, tc.req(t))
				if rec.Code != http.StatusUnauthorized {
					t.Fatalf("status = %d, want 401; body=%q", rec.Code, rec.Body.String())
				}
				assertFollowerPresent(t)
			})
		}
	})

	t.Run("accepts valid RFC 9421 signed request", func(t *testing.T) {
		req := signRFCReq(t, "https://sive.rs/d/inbox", "sive.rs", otherBody, []string{"@method", "@authority", "@path", "content-digest"})
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%q", rec.Code, rec.Body.String())
		}
	})

	t.Run("rejects activity actor mismatch", func(t *testing.T) {
		mismatched := []byte(`{"@context":"https://www.w3.org/ns/activitystreams","type":"Undo","id":"` + victimActorURL + `/undo/2","actor":"https://localhost.uno/","object":{"type":"Follow","actor":"https://localhost.uno/","object":"https://sive.rs/d"}}`)
		req := signReq(victimActorURL+"#main-key", victimKey, mismatched)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403; body=%q", rec.Code, rec.Body.String())
		}
	})

	t.Run("accepts valid signed undo from real actor", func(t *testing.T) {
		req := signReq(victimActorURL+"#main-key", victimKey, undoBody)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%q", rec.Code, rec.Body.String())
		}
		var count int
		if err := xx.DB.QueryRow("select count(*) from followers where actor = $1", victimActorURL).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("victim follower was not removed (count = %d)", count)
		}
	})
}

type stubResolver map[string][]netip.Addr

func (s stubResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	ips, ok := s[host]
	if !ok {
		return nil, fmt.Errorf("no such host %q", host)
	}
	return ips, nil
}

func TestActivityPubSSRF(t *testing.T) {
	t.Run("validateRemoteURL rejects unsafe URLs", func(t *testing.T) {
		bad := []string{
			"",
			"http://example.com/inbox",
			"file:///etc/passwd",
			"ftp://example.com/a",
			"https://",
			"https://user:pass@example.com/inbox",
			"https://user@example.com/inbox",
			"https://localhost/inbox",
			"https://localhost./inbox",
			"https://sub.localhost/inbox",
			"https://service.local/inbox",
			"https://meta.internal/inbox",
			"https://sive.rs/d",
			"https://sive.rs./d",
			"https://SIVE.RS/d",
			"https://sub.sive.rs/d",
			"https://nownownow.com/u",
			"https://my.nownownow.com/u",
			"https://sivers.org/u",
			"https://127.0.0.1/inbox",
			"https://127.1.2.3/inbox",
			"https://[::1]/inbox",
			"https://[::ffff:127.0.0.1]/inbox",
			"https://10.0.0.1/inbox",
			"https://172.16.0.1/inbox",
			"https://192.168.1.1/inbox",
			"https://169.254.169.254/latest/meta-data/",
			"https://100.64.0.1/inbox",
			"https://0.0.0.0/inbox",
			"https://[fc00::1]/inbox",
			"https://[fe80::1]/inbox",
			"https://[64:ff9b::127.0.0.1]/inbox",
			"https://example.com:80/actor",
			"https://example.com:22/actor",
			"https://example.com:8443/actor",
			"https://example.com:99999/inbox",
		}
		for _, u := range bad {
			if _, err := validateRemoteURL(u); err == nil {
				t.Errorf("validateRemoteURL(%q) succeeded, want error", u)
			}
		}

		good := []string{
			"https://mastodon.social/users/alice/inbox",
			"https://example.com:443/actor",
			"https://93.184.216.34/inbox",
			"https://[2606:4700:4700::1111]/inbox",
		}
		for _, u := range good {
			if _, err := validateRemoteURL(u); err != nil {
				t.Errorf("validateRemoteURL(%q) = %v, want nil", u, err)
			}
		}
	})

	t.Run("inbox keyId SSRF never connects to internal HTTP/HTTPS servers", func(t *testing.T) {
		var hits atomic.Int32
		httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer httpSrv.Close()

		httpsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer httpsSrv.Close()

		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		mux := router()
		body := []byte(`{"@context":"https://www.w3.org/ns/activitystreams","type":"Follow","actor":"https://example.com/u","object":"https://sive.rs/d"}`)

		for _, keyID := range []string{
			httpSrv.URL + "/internal",
			httpsSrv.URL + "/internal",
			"https://localhost/internal",
			"https://169.254.169.254/latest/meta-data/",
		} {
			req := httptest.NewRequest("POST", "https://sive.rs/d/inbox", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/activity+json")
			sum := sha256.Sum256(body)
			req.Header.Set("Digest", "SHA-256="+base64.StdEncoding.EncodeToString(sum[:]))
			req.Header.Set("Date", time.Now().UTC().Format(http.TimeFormat))
			req.Host = "sive.rs"
			req.Header.Set("Host", "sive.rs")
			signer := httpsig.NewSigner(keyID, key, httpsig.RSASHA256, []string{"(request-target)", "host", "date", "digest"})
			if err := signer.Sign(req); err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("keyId %q: status = %d, want 401", keyID, rec.Code)
			}
		}
		if hits.Load() != 0 {
			t.Fatalf("internal servers received %d requests, want 0", hits.Load())
		}
	})

	t.Run("safeDialContext blocks DNS resolving to private/loopback/link-local/mixed/local-public IPs and non-443 ports", func(t *testing.T) {
		origLocalIPs := localPublicIPs
		localPublicIPs = map[netip.Addr]struct{}{
			netip.MustParseAddr("198.51.100.77"): {},
			netip.MustParseAddr("93.184.216.99"): {},
		}
		t.Cleanup(func() { localPublicIPs = origLocalIPs })

		if _, err := validateRemoteURL("https://93.184.216.99/actor"); err == nil {
			t.Error("validateRemoteURL allowed local public IP, want error")
		}

		resolver := stubResolver{
			"loopback.example":    {netip.MustParseAddr("127.0.0.1")},
			"linklocal.example":   {netip.MustParseAddr("169.254.169.254")},
			"private.example":     {netip.MustParseAddr("10.0.0.5")},
			"v4mapped.example":    {netip.MustParseAddr("::ffff:127.0.0.1")},
			"mixed.example":       {netip.MustParseAddr("93.184.216.34"), netip.MustParseAddr("127.0.0.1")},
			"v6loopback.example":  {netip.MustParseAddr("::1")},
			"cgnat.example":       {netip.MustParseAddr("100.64.0.1")},
			"localpublic.example": {netip.MustParseAddr("93.184.216.99")},
		}
		dial := safeDialContext(&net.Dialer{Timeout: time.Second}, resolver)
		for host := range resolver {
			conn, err := dial(context.Background(), "tcp", net.JoinHostPort(host, "443"))
			if err == nil {
				conn.Close()
				t.Errorf("dial(%q) succeeded, want blocked error", host)
			}
		}
		if conn, err := dial(context.Background(), "tcp", "93.184.216.34:8443"); err == nil {
			conn.Close()
			t.Error("dial to port 8443 succeeded, want blocked error")
		}
		if conn, err := dial(context.Background(), "tcp", "sive.rs:443"); err == nil {
			conn.Close()
			t.Error("dial to sive.rs succeeded, want blocked error")
		}
	})

	t.Run("clients block HTTP redirects", func(t *testing.T) {
		var targetHits atomic.Int32
		targetSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			targetHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer targetSrv.Close()

		redirSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://target.example.com/secret", http.StatusFound)
		}))
		defer redirSrv.Close()

		useTestHTTPSClient(t, map[string]*httptest.Server{
			"redir.example.com":  redirSrv,
			"target.example.com": targetSrv,
		})
		resp, err := apHTTP.Get("https://redir.example.com/start")
		if err == nil {
			resp.Body.Close()
			t.Fatal("expected redirect to be rejected")
		}
		if targetHits.Load() != 0 {
			t.Fatalf("redirect target received %d hits, want 0", targetHits.Load())
		}
	})

	t.Run("signedPost rejects internal and non-https URLs", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		for _, u := range []string{
			srv.URL + "/inbox",
			"https://127.0.0.1/inbox",
			"https://169.254.169.254/inbox",
			"http://example.com/inbox",
		} {
			if err := signedPost(context.Background(), u, []byte(`{}`)); err == nil {
				t.Errorf("signedPost(%q) succeeded, want error", u)
			}
		}
		if hits.Load() != 0 {
			t.Fatalf("internal server received %d POSTs, want 0", hits.Load())
		}
	})
}

func TestActivityPubInboxFollowUndoCreate(t *testing.T) {
	actorKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&actorKey.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	pubPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))

	actorURL := "https://remote.example.com/users/alice"
	var servedInbox atomic.Value
	servedInbox.Store("https://remote.example.com/users/alice/inbox")
	acceptCh := make(chan []byte, 4)
	var failNextAccept atomic.Bool

	remoteSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/users/alice/inbox") {
			b, _ := io.ReadAll(r.Body)
			acceptCh <- b
			if failNextAccept.Swap(false) {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/activity+json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"@context": []string{"https://www.w3.org/ns/activitystreams", "https://w3id.org/security/v1"},
			"type":     "Person",
			"id":       actorURL,
			"inbox":    servedInbox.Load().(string),
			"publicKey": map[string]any{
				"id":           actorURL + "#main-key",
				"owner":        actorURL,
				"publicKeyPem": pubPEM,
			},
		})
	}))
	defer remoteSrv.Close()

	useTestHTTPSClient(t, map[string]*httptest.Server{
		"remote.example.com": remoteSrv,
	})
	t.Cleanup(func() {
		_, _ = xx.DB.Exec("delete from followers where actor = $1", actorURL)
		_, _ = xx.DB.Exec("delete from mentions where userid = $1", actorURL)
	})

	signReq := func(body []byte) *http.Request {
		req := httptest.NewRequest("POST", "https://sive.rs/d/inbox", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/activity+json")
		sum := sha256.Sum256(body)
		req.Header.Set("Digest", "SHA-256="+base64.StdEncoding.EncodeToString(sum[:]))
		req.Header.Set("Date", time.Now().UTC().Format(http.TimeFormat))
		req.Host = "sive.rs"
		req.Header.Set("Host", "sive.rs")
		signer := httpsig.NewSigner(actorURL+"#main-key", actorKey, httpsig.RSASHA256, []string{"(request-target)", "host", "date", "digest"})
		if err := signer.Sign(req); err != nil {
			t.Fatal(err)
		}
		return req
	}

	mux := router()

	t.Run("Follow rejects wrong target object", func(t *testing.T) {
		body := []byte(`{"@context":"https://www.w3.org/ns/activitystreams","type":"Follow","id":"` + actorURL + `/follow/bad","actor":"` + actorURL + `","object":"https://someone-else.example/u"}`)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, signReq(body))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400; body=%q", rec.Code, rec.Body.String())
		}
	})

	t.Run("Follow rejects cross-origin remoteInbox", func(t *testing.T) {
		servedInbox.Store("https://victim.other.example/inbox")
		defer servedInbox.Store("https://remote.example.com/users/alice/inbox")
		body := []byte(`{"@context":"https://www.w3.org/ns/activitystreams","type":"Follow","id":"` + actorURL + `/follow/xorigin","actor":"` + actorURL + `","object":"https://sive.rs/d"}`)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, signReq(body))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400; body=%q", rec.Code, rec.Body.String())
		}
	})

	t.Run("Follow rejects non-https remoteInbox", func(t *testing.T) {
		servedInbox.Store("http://remote.example.com/users/alice/inbox")
		defer servedInbox.Store("https://remote.example.com/users/alice/inbox")
		body := []byte(`{"@context":"https://www.w3.org/ns/activitystreams","type":"Follow","id":"` + actorURL + `/follow/http","actor":"` + actorURL + `","object":"https://sive.rs/d"}`)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, signReq(body))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400; body=%q", rec.Code, rec.Body.String())
		}
	})

	t.Run("Follow requires an inbox on the verified actor", func(t *testing.T) {
		servedInbox.Store("")
		defer servedInbox.Store(actorURL + "/inbox")
		body := []byte(`{"type":"Follow","id":"` + actorURL + `/follow/no-inbox","actor":"` + actorURL + `","object":"` + ActorID + `"}`)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, signReq(body))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400; body=%q", rec.Code, rec.Body.String())
		}
	})

	t.Run("Follow without an ID does not save or send Accept", func(t *testing.T) {
		body := []byte(`{"type":"Follow","actor":"` + actorURL + `","object":"` + ActorID + `"}`)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, signReq(body))
		var exists bool
		if err := xx.DB.QueryRow("select exists(select 1 from followers where actor = $1)", actorURL).Scan(&exists); err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusBadRequest || exists || len(acceptCh) != 0 {
			t.Fatalf("status = %d, saved = %t, Accepts = %d", rec.Code, exists, len(acceptCh))
		}
	})

	t.Run("Follow retries failed Accept and refreshes follower inbox", func(t *testing.T) {
		body := []byte(`{"type":"Follow","id":"` + actorURL + `/follow/1","actor":"` + actorURL + `","object":"` + ActorID + `"}`)
		failNextAccept.Store(true)
		var first []byte
		for _, want := range []int{http.StatusBadGateway, http.StatusAccepted} {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, signReq(body))
			if rec.Code != want {
				t.Fatalf("status = %d, want %d; body=%q", rec.Code, want, rec.Body.String())
			}
			select {
			case got := <-acceptCh:
				var accept apActivity
				if err := json.Unmarshal(got, &accept); err != nil || accept.Context != asContext || accept.Type != "Accept" ||
					accept.ID == "" || accept.Actor != ActorID || accept.Object != actorURL+"/follow/1" || !slices.Equal(accept.To, []string{actorURL}) {
					t.Fatalf("unexpected Accept: %s (%v)", got, err)
				}
				if first != nil && !bytes.Equal(first, got) {
					t.Fatal("retry sent a different Accept")
				}
				first = got
			default:
				t.Fatal("no Accept delivered")
			}
		}

		// Re-follow updates the stored inbox and sends another Accept
		servedInbox.Store("https://remote.example.com/users/alice/inbox2")
		rec2 := httptest.NewRecorder()
		mux.ServeHTTP(rec2, signReq(body))
		if rec2.Code != http.StatusAccepted {
			t.Fatalf("re-follow status = %d, want 202", rec2.Code)
		}
		select {
		case <-acceptCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for re-follow Accept delivery")
		}
		var inbox string
		if err := xx.DB.QueryRow("select inbox from followers where actor = $1", actorURL).Scan(&inbox); err != nil {
			t.Fatal(err)
		}
		if inbox != "https://remote.example.com/users/alice/inbox2" {
			t.Fatalf("stored inbox = %q, want updated inbox2", inbox)
		}
	})

	t.Run("Undo rejects wrong target and wrong embedded actor without deleting follower", func(t *testing.T) {
		badTarget := []byte(`{"@context":"https://www.w3.org/ns/activitystreams","type":"Undo","id":"` + actorURL + `/undo/badtarget","actor":"` + actorURL + `","object":{"type":"Follow","actor":"` + actorURL + `","object":"https://other.example/u"}}`)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, signReq(badTarget))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("bad target status = %d, want 400", rec.Code)
		}

		badActor := []byte(`{"@context":"https://www.w3.org/ns/activitystreams","type":"Undo","id":"` + actorURL + `/undo/badactor","actor":"` + actorURL + `","object":{"type":"Follow","actor":"https://other.example/u","object":"https://sive.rs/d"}}`)
		rec2 := httptest.NewRecorder()
		mux.ServeHTTP(rec2, signReq(badActor))
		if rec2.Code != http.StatusForbidden {
			t.Fatalf("bad actor status = %d, want 403", rec2.Code)
		}

		var count int
		if err := xx.DB.QueryRow("select count(*) from followers where actor = $1", actorURL).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("follower count = %d, want 1", count)
		}
	})

	t.Run("Create rejects spoofed or missing attributedTo and accepts valid mention", func(t *testing.T) {
		spoofed := []byte(`{"@context":"https://www.w3.org/ns/activitystreams","type":"Create","id":"` + actorURL + `/c/1","actor":"` + actorURL + `","object":{"type":"Note","id":"` + actorURL + `/n/1","attributedTo":"https://someone-else.example/u","to":["https://sive.rs/d"],"content":"spoof"}}`)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, signReq(spoofed))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("spoofed attributedTo status = %d, want 403", rec.Code)
		}

		missingAttr := []byte(`{"@context":"https://www.w3.org/ns/activitystreams","type":"Create","id":"` + actorURL + `/c/2","actor":"` + actorURL + `","object":{"type":"Note","id":"` + actorURL + `/n/2","to":["https://sive.rs/d"],"content":"no attr"}}`)
		rec2 := httptest.NewRecorder()
		mux.ServeHTTP(rec2, signReq(missingAttr))
		if rec2.Code != http.StatusForbidden {
			t.Fatalf("missing attributedTo status = %d, want 403", rec2.Code)
		}

		badNoteOrigin := []byte(`{"@context":"https://www.w3.org/ns/activitystreams","type":"Create","id":"` + actorURL + `/c/3","actor":"` + actorURL + `","object":{"type":"Note","id":"https://other.example/n/3","attributedTo":"` + actorURL + `","to":["https://sive.rs/d"],"content":"bad origin"}}`)
		rec3 := httptest.NewRecorder()
		mux.ServeHTTP(rec3, signReq(badNoteOrigin))
		if rec3.Code != http.StatusForbidden {
			t.Fatalf("bad note origin status = %d, want 403", rec3.Code)
		}

		valid := []byte(`{"@context":"https://www.w3.org/ns/activitystreams","type":"Create","id":"` + actorURL + `/c/4","actor":"` + actorURL + `","object":{"type":"Note","id":"` + actorURL + `/n/4","attributedTo":"` + actorURL + `","to":["https://sive.rs/d"],"content":"hello derek"}}`)
		rec4 := httptest.NewRecorder()
		mux.ServeHTTP(rec4, signReq(valid))
		if rec4.Code != http.StatusOK {
			t.Fatalf("valid mention status = %d, want 200; body=%q", rec4.Code, rec4.Body.String())
		}

		var count int
		if err := xx.DB.QueryRow("select count(*) from mentions where userid = $1", actorURL).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("mentions count = %d, want 1", count)
		}
	})

	t.Run("Create collects replies or mentions", func(t *testing.T) {
		for i, tc := range []struct {
			name, replyTo string
			mention, save bool
			ref           int64
		}{
			{"local reply alone", PostBase + "2", false, true, 2},
			{"local reply with mention", PostBase + "2", true, true, 2},
			{"reply to missing tweet", PostBase + "999", false, false, 0},
			{"mention with missing tweet", PostBase + "999", true, true, 0},
			{"unrelated remote reply", actorURL + "/post/1", false, false, 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				id := fmt.Sprintf("%s/replies/%d", actorURL, i)
				note := map[string]any{
					"type": "Note", "id": id, "attributedTo": actorURL,
					"inReplyTo": tc.replyTo, "content": "hello @d@sive.rs",
				}
				if tc.mention {
					note["tag"] = []map[string]string{{"type": "Mention", "href": ActorID, "name": "@d@sive.rs"}}
				}
				body, err := json.Marshal(map[string]any{"type": "Create", "actor": actorURL, "object": note})
				if err != nil {
					t.Fatal(err)
				}
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, signReq(body))
				if rec.Code != http.StatusOK {
					t.Fatalf("status = %d, want 200; body=%q", rec.Code, rec.Body.String())
				}
				var ref sql.NullInt64
				err = xx.DB.QueryRow("select refs_id from mentions where apub = $1", id).Scan(&ref)
				if !tc.save {
					if err != sql.ErrNoRows {
						t.Fatalf("expected note to be ignored, query error = %v", err)
					}
					return
				}
				if want := (sql.NullInt64{Int64: tc.ref, Valid: tc.ref != 0}); err != nil || ref != want {
					t.Fatalf("stored refs_id = %+v, error = %v; want %+v", ref, err, want)
				}
			})
		}
	})

	t.Run("Create requires note id, strips markup, caps length, and is idempotent", func(t *testing.T) {
		mention := func(id, content string) []byte {
			return []byte(`{"@context":"https://www.w3.org/ns/activitystreams","type":"Create","id":"` + actorURL + `/c/` + id + `","actor":"` + actorURL + `","object":{"type":"Note","id":"` + id + `","attributedTo":"` + actorURL + `","to":["https://sive.rs/d"],"content":"` + content + `"}}`)
		}
		post := func(body []byte) int {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, signReq(body))
			return rec.Code
		}

		// no id: rejected instead of inserted with apub = ""
		if code := post(mention("", "no id")); code != http.StatusBadRequest {
			t.Fatalf("no note id status = %d, want 400", code)
		}

		// markup is stripped before storage, whether literal or entity-encoded
		want := "hi there alert(1)"
		htmlBody := mention(actorURL+"/n/html", `<p>hi <b>there</b><script>alert(1)</script></p>`)
		if code := post(htmlBody); code != http.StatusOK {
			t.Fatalf("html mention status = %d, want 200", code)
		}
		var message string
		if err := xx.DB.QueryRow("select message from mentions where apub = $1", actorURL+"/n/html").Scan(&message); err != nil {
			t.Fatal(err)
		}
		if message != want {
			t.Fatalf("stored message = %q, want %q", message, want)
		}
		escapedBody := mention(actorURL+"/n/escaped", `&lt;p&gt;hi &lt;b&gt;there&lt;/b&gt;&lt;script&gt;alert(1)&lt;/script&gt;&lt;/p&gt;`)
		if code := post(escapedBody); code != http.StatusOK {
			t.Fatalf("escaped mention status = %d, want 200", code)
		}
		if err := xx.DB.QueryRow("select message from mentions where apub = $1", actorURL+"/n/escaped").Scan(&message); err != nil {
			t.Fatal(err)
		}
		if message != want {
			t.Fatalf("stored escaped message = %q, want %q", message, want)
		}

		// replay of the same note id is idempotent
		if code := post(htmlBody); code != http.StatusOK {
			t.Fatalf("replayed mention status = %d, want 200", code)
		}
		var count int
		if err := xx.DB.QueryRow("select count(*) from mentions where apub = $1", actorURL+"/n/html").Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("mentions count = %d after replay, want 1", count)
		}

		// oversized content is capped
		bigBody := mention(actorURL+"/n/big", strings.Repeat("x", maxMentionBytes*4))
		if code := post(bigBody); code != http.StatusOK {
			t.Fatalf("oversized mention status = %d, want 200", code)
		}
		var size int
		if err := xx.DB.QueryRow("select length(message) from mentions where apub = $1", actorURL+"/n/big").Scan(&size); err != nil {
			t.Fatal(err)
		}
		if size > maxMentionBytes {
			t.Fatalf("stored message length = %d, want <= %d", size, maxMentionBytes)
		}
	})
}

func TestActivityPubConcurrentAdmission(t *testing.T) {
	for _, tc := range []struct{ table, fill, save string }{
		{"followers", "insert into followers (actor) select 'filler' || n from generate_series(1, 9999 - (select count(*) from followers)) n",
			"select saved from ding.ap_follower_save($1, 'inbox')"},
		{"mentions", "insert into mentions (message) select 'filler' from generate_series(1, 9999 - (select count(*) from mentions))",
			"select saved from ding.ap_mention_save(null, 'actor', 'message', $1)"},
	} {
		t.Run(tc.table, func(t *testing.T) {
			first, err := xx.DB.Begin()
			if err != nil {
				t.Fatal(err)
			}
			defer first.Rollback()
			if _, err := first.Exec(tc.fill); err != nil {
				t.Fatal(err)
			}
			var saved bool
			if err := first.QueryRow(tc.save, "last-slot").Scan(&saved); err != nil || !saved {
				t.Fatalf("last slot: saved = %t, error = %v", saved, err)
			}

			// The first writer hasn't committed. A distinct ID must wait rather
			// than taking the same slot based on its own snapshot of the count.
			second, err := xx.DB.Begin()
			if err != nil {
				t.Fatal(err)
			}
			defer second.Rollback()
			if _, err := second.Exec("set local lock_timeout = '100ms'"); err != nil {
				t.Fatal(err)
			}
			err = second.QueryRow(tc.save, "other").Scan(&saved)
			var pgErr *pq.Error
			if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
				t.Fatalf("concurrent admission: expected lock timeout, got %v", err)
			}
		})
	}
}

func TestPost2FediFansOutDistinctInboxes(t *testing.T) {
	const inboxCount = maxTweetDeliveries + 1
	started := make(chan struct{}, 2*inboxCount)
	release := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var create struct {
			Context     string `json:"@context"`
			Type, Actor string
			Object      apNote
		}
		if err := json.NewDecoder(r.Body).Decode(&create); err != nil || create.Context != asContext || create.Type != "Create" || create.Actor != ActorID ||
			create.Object.Content != "<p>hello</p>" || !slices.Equal(create.Object.To, []string{asContext + "#Public"}) || !slices.Equal(create.Object.CC, []string{ActorFollowers}) {
			t.Errorf("unexpected tweet delivery: %+v (%v)", create, err)
		}
		started <- struct{}{}
		<-release
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	useTestHTTPSClient(t, map[string]*httptest.Server{"fanout.example.com": srv})

	// Two actors share one inbox; each tweet should only go there once.
	t.Cleanup(func() { _, _ = xx.DB.Exec(`delete from followers where actor like 'https://fanout.example.com/u/%'`) })
	for i := range inboxCount + 1 {
		if _, err := xx.DB.Exec("insert into followers (actor, inbox) values ($1, $2)",
			fmt.Sprintf("https://fanout.example.com/u/%d", i),
			fmt.Sprintf("https://fanout.example.com/inbox/%d", i%inboxCount),
		); err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	var jobs sync.WaitGroup
	defer func() {
		cancel()
		jobs.Wait()
	}()
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	for i := range 2 {
		jobs.Go(func() {
			post2Fedi(ctx, Tweet{ID: i + 1, Time: time.Now(), Message: "hello"})
		})
	}

	for range maxTweetDeliveries {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("timed out waiting for concurrent deliveries")
		}
	}
	select {
	case <-started:
		t.Fatal("concurrent tweets exceeded the shared delivery limit")
	case <-time.After(100 * time.Millisecond):
	}
	unblock()
	jobs.Wait()
	if hits := maxTweetDeliveries + len(started); hits != 2*inboxCount {
		t.Fatalf("deliveries = %d, want %d", hits, 2*inboxCount)
	}
}

func TestMentionsMe(t *testing.T) {
	noteSingleTag := &vocab.Object{
		Tag: &vocab.Link{Type: vocab.MentionType, Href: vocab.IRI(ActorID)},
	}
	if !mentionsMe(noteSingleTag) {
		t.Error("expected mentionsMe to match single Link tag")
	}

	noteCollTag := &vocab.Object{
		Tag: vocab.ItemCollection{
			&vocab.Link{Type: vocab.MentionType, Href: vocab.IRI("https://example.com/other")},
			&vocab.Link{Type: vocab.MentionType, Href: vocab.IRI(ActorID)},
		},
	}
	if !mentionsMe(noteCollTag) {
		t.Error("expected mentionsMe to match ItemCollection tag")
	}

	noteOtherTag := &vocab.Object{
		Tag: vocab.ItemCollection{
			&vocab.Link{Type: vocab.MentionType, Href: vocab.IRI("https://example.com/other")},
		},
	}
	if mentionsMe(noteOtherTag) {
		t.Error("expected mentionsMe to be false for unrelated tag")
	}
}

func TestActivityPubHTML(t *testing.T) {
	want, err := os.ReadFile("/var/www/html/sive.rs/d")
	if os.IsNotExist(err) {
		t.Skip("static /d file is not installed")
	}
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/d", nil)
	req.Header.Set("Accept", "text/html")
	rec := httptest.NewRecorder()
	router().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if rec.Body.String() != string(want) {
		t.Error("response does not match the static /d file")
	}
}

func TestCopyDir(t *testing.T) {
	src := t.TempDir()
	dst := t.TempDir()

	if err := os.MkdirAll(filepath.Join(src, "code"), 0755); err != nil {
		t.Fatal(err)
	}
	f1 := filepath.Join(src, "robots.txt")
	f2 := filepath.Join(src, "code", "a.sql")
	if err := os.WriteFile(f1, []byte("User-agent: *\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f2, []byte("select 1;\n"), 0644); err != nil {
		t.Fatal(err)
	}

	if err := copyDir(src, dst); err != nil {
		t.Fatalf("first copyDir: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dst, "code", "a.sql"))
	if err != nil || string(got) != "select 1;\n" {
		t.Fatalf("nested file = %q, err = %v", got, err)
	}

	// update a file and re-run copyDir over existing dst
	if err := os.WriteFile(f1, []byte("User-agent: *\nDisallow:\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := copyDir(src, dst); err != nil {
		t.Fatalf("second copyDir: %v", err)
	}
	got, err = os.ReadFile(filepath.Join(dst, "robots.txt"))
	if err != nil || string(got) != "User-agent: *\nDisallow:\n" {
		t.Fatalf("updated file = %q, err = %v", got, err)
	}
}

func TestActivityPubBodyLimitsAndOutbox(t *testing.T) {
	mux := router()

	t.Run("inbox rejects oversized body with 413", func(t *testing.T) {
		oversized := bytes.Repeat([]byte("a"), maxInboxBodyBytes+1)
		req := httptest.NewRequest("POST", "https://sive.rs/d/inbox", bytes.NewReader(oversized))
		req.Header.Set("Content-Type", "application/activity+json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413; body=%q", rec.Code, rec.Body.String())
		}
	})

	t.Run("outbound client and go-ap/auth key loader cap oversized remote responses", func(t *testing.T) {
		hugeSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/activity+json")
			chunk := bytes.Repeat([]byte("x"), 64<<10)
			for range 32 { // 2 MiB > maxRemoteBodyBytes (1 MiB)
				if _, err := w.Write(chunk); err != nil {
					return
				}
			}
		}))
		defer hugeSrv.Close()

		useTestHTTPSClient(t, map[string]*httptest.Server{
			"huge.example.com": hugeSrv,
		})

		// The HTTP transport caps the body before a caller can read it all.
		req, err := http.NewRequest("GET", "https://huge.example.com/key", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := apHTTP.Do(req)
		if err != nil {
			t.Fatalf("Do failed: %v", err)
		}
		_, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		var tooLarge *http.MaxBytesError
		if !errors.As(readErr, &tooLarge) || tooLarge.Limit != maxRemoteBodyBytes {
			t.Fatalf("key response ReadAll err = %v, want MaxBytesError", readErr)
		}

		client := &verifyAPClient{
			ctx: context.Background(), origin: urlOrigin("https://huge.example.com"),
		}
		if _, err := client.CtxLoadIRI(context.Background(), "https://huge.example.com/actor"); !errors.As(err, &tooLarge) {
			t.Fatalf("CtxLoadIRI err = %v, want MaxBytesError", err)
		}

		// End-to-end inbox verification triggering go-ap/auth key fetch must fail cleanly with 401.
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		body := []byte(`{"@context":"https://www.w3.org/ns/activitystreams","type":"Follow","actor":"https://huge.example.com/u","object":"https://sive.rs/d"}`)
		inReq := httptest.NewRequest("POST", "https://sive.rs/d/inbox", bytes.NewReader(body))
		inReq.Header.Set("Content-Type", "application/activity+json")
		sum := sha256.Sum256(body)
		inReq.Header.Set("Digest", "SHA-256="+base64.StdEncoding.EncodeToString(sum[:]))
		inReq.Header.Set("Date", time.Now().UTC().Format(http.TimeFormat))
		inReq.Host = "sive.rs"
		inReq.Header.Set("Host", "sive.rs")
		signer := httpsig.NewSigner("https://huge.example.com/u#main-key", key, httpsig.RSASHA256, []string{"(request-target)", "host", "date", "digest"})
		if err := signer.Sign(inReq); err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, inReq)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("inbox with oversized remote key status = %d, want 401", rec.Code)
		}
	})

	t.Run("outbox serves one bounded collection of recent posts", func(t *testing.T) {
		const firstID, lastID = 100, 100 + outboxSize + 4
		t.Cleanup(func() {
			_, _ = xx.DB.Exec("delete from tweets where id between $1 and $2", firstID, lastID+1)
		})
		for id := firstID; id <= lastID; id++ {
			if _, err := xx.DB.Exec(
				"insert into tweets (id, time, message) values ($1, '2026-04-01 00:00:00+00', $2)",
				id, fmt.Sprintf("paged tweet %d", id),
			); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := xx.DB.Exec("insert into tweets (id, time) values ($1, '2026-04-02 00:00:00+00')", lastID+1); err != nil {
			t.Fatal(err)
		}

		get := func(path string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Header.Set("Accept", "application/activity+json")
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			return rec
		}
		root := get("/d/outbox")
		var collection struct {
			Context               string `json:"@context"`
			ID, Type, First, Next string
			TotalItems            int
			OrderedItems          []struct {
				Type, ID, Actor string
				Object          apNote
			}
		}
		if err := json.Unmarshal(root.Body.Bytes(), &collection); root.Code != http.StatusOK || err != nil {
			t.Fatalf("outbox status = %d, error = %v", root.Code, err)
		}
		if collection.Context != asContext || collection.Type != "OrderedCollection" || collection.ID != ActorOutbox ||
			collection.First != "" || collection.Next != "" || collection.TotalItems != outboxSize || len(collection.OrderedItems) != outboxSize {
			t.Fatalf("unexpected outbox collection: %+v", collection)
		}
		for i, item := range collection.OrderedItems {
			id := fmt.Sprintf("%s%d", PostBase, lastID-i)
			if item.Type != "Create" || item.Actor != ActorID || item.ID != id+"#create" ||
				item.Object.Type != "Note" || item.Object.ID != id || item.Object.AttributedTo != ActorID || item.Object.Content == "" {
				t.Fatalf("unexpected outbox item %d: %+v", i, item)
			}
		}
		if code := get(fmt.Sprintf("/d/posts/%d", lastID+1)).Code; code != http.StatusNotFound {
			t.Fatalf("post without a message status = %d, want 404", code)
		}
	})
}

func TestHTTPServerConfig(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	srv := newHTTPServer(ctx, router())
	base := srv.BaseContext(nil)
	cancel()
	if base.Err() != context.Canceled {
		t.Fatal("shutdown did not cancel the HTTP request base context")
	}
	if srv.Addr != "127.0.0.1:2407" {
		t.Fatalf("Addr = %q, want 127.0.0.1:2407", srv.Addr)
	}
	if srv.ReadHeaderTimeout <= 0 || srv.ReadTimeout <= 0 || srv.WriteTimeout <= 0 || srv.IdleTimeout <= 0 {
		t.Fatalf("expected all server timeouts > 0, got %+v", srv)
	}
	if srv.MaxHeaderBytes <= 0 || srv.MaxHeaderBytes > 1<<20 {
		t.Fatalf("MaxHeaderBytes = %d, want bounded positive value", srv.MaxHeaderBytes)
	}
}

func TestActivityPubInboxHardening(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	pubPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))

	signDraft := func(keyID string, body []byte) *http.Request {
		req := httptest.NewRequest("POST", "https://sive.rs/d/inbox", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/activity+json")
		sum := sha256.Sum256(body)
		req.Header.Set("Digest", "SHA-256="+base64.StdEncoding.EncodeToString(sum[:]))
		req.Header.Set("Date", time.Now().UTC().Format(http.TimeFormat))
		req.Host = "sive.rs"
		req.Header.Set("Host", "sive.rs")
		signer := httpsig.NewSigner(keyID, key, httpsig.RSASHA256, []string{"(request-target)", "host", "date", "digest"})
		if err := signer.Sign(req); err != nil {
			t.Fatal(err)
		}
		return req
	}

	mux := router()

	t.Run("propagates request context cancellation to outbound key fetch", func(t *testing.T) {
		started := make(chan struct{})
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-r.Context().Done()
		}))
		defer srv.Close()

		useTestHTTPSClient(t, map[string]*httptest.Server{
			"slow.example.com": srv,
		})

		body := []byte(`{"@context":"https://www.w3.org/ns/activitystreams","type":"Create","actor":"https://slow.example.com/u","object":{"type":"Note","content":"hi"}}`)
		ctx, cancel := context.WithCancel(context.Background())
		req := signDraft("https://slow.example.com/u#main-key", body).WithContext(ctx)

		done := make(chan int, 1)
		go func() {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			done <- rec.Code
		}()

		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for slow key fetch to start")
		}
		cancel()

		select {
		case code := <-done:
			if code != http.StatusUnauthorized {
				t.Fatalf("canceled request status = %d, want 401", code)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("apInbox did not cancel outbound key fetch promptly when request context was canceled")
		}
	})

	t.Run("rejects cross-origin key.Owner before fetching owner and allows same-origin key.Owner", func(t *testing.T) {
		var victimHits atomic.Int32
		victimActorURL := "https://victim-owner.example.com/actor"
		victimSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			victimHits.Add(1)
			w.Header().Set("Content-Type", "application/activity+json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"@context": []string{"https://www.w3.org/ns/activitystreams", "https://w3id.org/security/v1"},
				"type":     "Person",
				"id":       victimActorURL,
				"publicKey": map[string]any{
					"id":           victimActorURL + "#main-key",
					"owner":        victimActorURL,
					"publicKeyPem": pubPEM,
				},
			})
		}))
		defer victimSrv.Close()

		attackerKeyURL := "https://attacker-owner.example.com/key"
		attackerSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/activity+json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"@context":     "https://w3id.org/security/v1",
				"id":           attackerKeyURL,
				"owner":        victimActorURL,
				"publicKeyPem": pubPEM,
			})
		}))
		defer attackerSrv.Close()

		sameKeyURL := "https://same-owner.example.com/keys/1"
		sameActorURL := "https://same-owner.example.com/users/bob"
		sameSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/activity+json")
			if r.URL.Path == "/keys/1" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"@context":     "https://w3id.org/security/v1",
					"id":           sameKeyURL,
					"owner":        sameActorURL,
					"publicKeyPem": pubPEM,
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"@context": []string{"https://www.w3.org/ns/activitystreams", "https://w3id.org/security/v1"},
				"type":     "Person",
				"id":       sameActorURL,
				"inbox":    sameActorURL + "/inbox",
				"publicKey": map[string]any{
					"id":           sameKeyURL,
					"owner":        sameActorURL,
					"publicKeyPem": pubPEM,
				},
			})
		}))
		defer sameSrv.Close()

		useTestHTTPSClient(t, map[string]*httptest.Server{
			"victim-owner.example.com":   victimSrv,
			"attacker-owner.example.com": attackerSrv,
			"same-owner.example.com":     sameSrv,
		})

		xBody := []byte(`{"@context":"https://www.w3.org/ns/activitystreams","type":"Create","actor":"` + victimActorURL + `","object":{"type":"Note","content":"hi"}}`)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, signDraft(attackerKeyURL, xBody))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("cross-origin owner status = %d, want 401", rec.Code)
		}
		if got := victimHits.Load(); got != 0 {
			t.Fatalf("victim owner server received %d fetches, want 0", got)
		}

		sameBody := []byte(`{"@context":"https://www.w3.org/ns/activitystreams","type":"Create","actor":"` + sameActorURL + `","object":{"type":"Note","content":"hi"}}`)
		rec2 := httptest.NewRecorder()
		mux.ServeHTTP(rec2, signDraft(sameKeyURL, sameBody))
		if rec2.Code != http.StatusOK {
			t.Fatalf("same-origin owner status = %d, want 200; body=%q", rec2.Code, rec2.Body.String())
		}
	})

	t.Run("rejects Signature-Input with too many labels or mismatched origins before fetching", func(t *testing.T) {
		var remoteHits atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			remoteHits.Add(1)
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		useTestHTTPSClient(t, map[string]*httptest.Server{
			"multi-a.example.com": srv,
			"multi-b.example.com": srv,
		})

		body := []byte(`{"@context":"https://www.w3.org/ns/activitystreams","type":"Create","actor":"https://multi-a.example.com/u","object":{"type":"Note","content":"hi"}}`)
		sum := sha256.Sum256(body)
		cd := "sha-256=:" + base64.StdEncoding.EncodeToString(sum[:]) + ":"
		now := time.Now().Unix()

		// 3 labels > maxRFCSignatureLabels (2)
		req3 := httptest.NewRequest("POST", "https://sive.rs/d/inbox", bytes.NewReader(body))
		req3.Host = "sive.rs"
		req3.Header.Set("Host", "sive.rs")
		req3.Header.Set("Content-Digest", cd)
		req3.Header.Set("Signature-Input", fmt.Sprintf(
			`s1=("@method" "@authority" "@path" "content-digest");keyid="https://multi-a.example.com/u#k1";created=%d, `+
				`s2=("@method" "@authority" "@path" "content-digest");keyid="https://multi-a.example.com/u#k2";created=%d, `+
				`s3=("@method" "@authority" "@path" "content-digest");keyid="https://multi-a.example.com/u#k3";created=%d`,
			now, now, now,
		))
		req3.Header.Set("Signature", `s1=:AAAA:, s2=:AAAA:, s3=:AAAA:`)
		rec3 := httptest.NewRecorder()
		mux.ServeHTTP(rec3, req3)
		if rec3.Code != http.StatusUnauthorized {
			t.Fatalf("3-label Signature-Input status = %d, want 401", rec3.Code)
		}

		// 2 labels with different origins
		reqDiff := httptest.NewRequest("POST", "https://sive.rs/d/inbox", bytes.NewReader(body))
		reqDiff.Host = "sive.rs"
		reqDiff.Header.Set("Host", "sive.rs")
		reqDiff.Header.Set("Content-Digest", cd)
		reqDiff.Header.Set("Signature-Input", fmt.Sprintf(
			`s1=("@method" "@authority" "@path" "content-digest");keyid="https://multi-a.example.com/u#k1";created=%d, `+
				`s2=("@method" "@authority" "@path" "content-digest");keyid="https://multi-b.example.com/u#k2";created=%d`,
			now, now,
		))
		reqDiff.Header.Set("Signature", `s1=:AAAA:, s2=:AAAA:`)
		recDiff := httptest.NewRecorder()
		mux.ServeHTTP(recDiff, reqDiff)
		if recDiff.Code != http.StatusUnauthorized {
			t.Fatalf("cross-origin 2-label Signature-Input status = %d, want 401", recDiff.Code)
		}

		if got := remoteHits.Load(); got != 0 {
			t.Fatalf("remote server received %d fetches for rejected multi-label Signature-Input, want 0", got)
		}
	})

}

const PGSETUP = `
insert into tweets (id, time, message) values (1, '2026-02-02 01:23:45+00', 'older tweet');
insert into tweets (id, time, message) values (2, '2026-03-03 01:23:45+00', 'newer tweet');

insert into people (id, name) values (1, 'Uno');
insert into people (id, name) values (2, 'Dos');

insert into followers (id, person_id, actor, inbox, profile, pubkey) values (1, 1, 'https://localhost.uno/', 'https://localhost.uno/inbox', '{}', 'xunox');
insert into followers (id, person_id, actor, inbox, profile, pubkey) values (2, 2, 'https://localhost.dos/', 'https://localhost.dos/inbox', '{}', 'xdosx');
select setval(pg_get_serial_sequence('followers', 'id'), (select coalesce(max(id), 1) from followers));
`

const PGTEARDOWN = `
delete from tweets;
delete from followers;
delete from people;
`
