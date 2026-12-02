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
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	rfcsig "github.com/dadrus/httpsig"
	vocab "github.com/go-ap/activitypub"
	"github.com/go-ap/httpsig"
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
		{"/d/outbox", "GET", "/d/outbox", "Accept: application/activity+json", "", 200, `first":"https://sive.rs/d/outbox?page=true`},
		{"/d/outbox?page=true", "GET", "/d/outbox?page=true", "Accept: application/activity+json", "", 200, "newer tweet"},
		{"/d/followers", "GET", "/d/followers", "Accept: application/activity+json", "", 200, `"totalItems":2`},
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
			if !strings.Contains(resBody, tt.contains) {
				t.Errorf("body doesn’t contain %q see:\n%q", tt.contains, resBody)
			}
		})
	}
}

// newTestHTTPSClient routes specific hostnames to local httptest TLS servers while
// keeping real HTTPS scheme validation and disallowRedirects enabled.
func newTestHTTPSClient(routes map[string]*httptest.Server) *http.Client {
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
	return &http.Client{
		Transport:     &safeRoundTripper{base: tr},
		Timeout:       5 * time.Second,
		CheckRedirect: disallowRedirects,
	}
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

	origInbound := inboundClient
	inboundClient = &apClient{hc: newTestHTTPSClient(map[string]*httptest.Server{
		"victim.example.com":   victimSrv,
		"attacker.example.com": attackerSrv,
	})}
	t.Cleanup(func() { inboundClient = origInbound })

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

		hc := newTestHTTPSClient(map[string]*httptest.Server{
			"redir.example.com":  redirSrv,
			"target.example.com": targetSrv,
		})
		resp, err := hc.Get("https://redir.example.com/start")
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

	remoteSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/users/alice/inbox" {
			b, _ := io.ReadAll(r.Body)
			acceptCh <- b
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

	testHC := newTestHTTPSClient(map[string]*httptest.Server{
		"remote.example.com": remoteSrv,
	})
	origInbound := inboundClient
	origOutbound := outboundHTTP
	origLimiter := followLimiter
	inboundClient = &apClient{hc: testHC}
	outboundHTTP = testHC
	followLimiter = newFollowRateLimiter(time.Minute, 2, 10)
	t.Cleanup(func() {
		inboundClient = origInbound
		outboundHTTP = origOutbound
		followLimiter = origLimiter
		remoteKeys.clear()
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
		remoteKeys.clear()
		body := []byte(`{"@context":"https://www.w3.org/ns/activitystreams","type":"Follow","id":"` + actorURL + `/follow/bad","actor":"` + actorURL + `","object":"https://someone-else.example/u"}`)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, signReq(body))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400; body=%q", rec.Code, rec.Body.String())
		}
	})

	t.Run("Follow rejects cross-origin remoteInbox", func(t *testing.T) {
		remoteKeys.clear()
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
		followLimiter = newFollowRateLimiter(time.Minute, 2, 10)
		remoteKeys.clear()
		servedInbox.Store("http://remote.example.com/users/alice/inbox")
		defer servedInbox.Store("https://remote.example.com/users/alice/inbox")
		body := []byte(`{"@context":"https://www.w3.org/ns/activitystreams","type":"Follow","id":"` + actorURL + `/follow/http","actor":"` + actorURL + `","object":"https://sive.rs/d"}`)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, signReq(body))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400; body=%q", rec.Code, rec.Body.String())
		}
	})

	t.Run("valid Follow saves follower, sends Accept async, and enforces rate limit", func(t *testing.T) {
		followLimiter = newFollowRateLimiter(time.Minute, 2, 10)
		remoteKeys.clear()
		servedInbox.Store("https://remote.example.com/users/alice/inbox")
		body := []byte(`{"@context":"https://www.w3.org/ns/activitystreams","type":"Follow","id":"` + actorURL + `/follow/1","actor":"` + actorURL + `","object":"https://sive.rs/d"}`)

		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, signReq(body))
		if rec.Code != http.StatusAccepted {
			t.Fatalf("status = %d, want 202; body=%q", rec.Code, rec.Body.String())
		}
		select {
		case got := <-acceptCh:
			if !strings.Contains(string(got), `"type":"Accept"`) {
				t.Fatalf("unexpected Accept payload: %s", got)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for async Accept delivery")
		}

		// Second follow within limit succeeds
		rec2 := httptest.NewRecorder()
		mux.ServeHTTP(rec2, signReq(body))
		if rec2.Code != http.StatusAccepted {
			t.Fatalf("second follow status = %d, want 202", rec2.Code)
		}
		select {
		case <-acceptCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for second async Accept delivery")
		}

		// Third follow exceeds per-origin limit (2/min)
		rec3 := httptest.NewRecorder()
		mux.ServeHTTP(rec3, signReq(body))
		if rec3.Code != http.StatusTooManyRequests {
			t.Fatalf("third follow status = %d, want 429; body=%q", rec3.Code, rec3.Body.String())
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

	t.Run("Create requires note id, strips markup, caps length, and is idempotent", func(t *testing.T) {
		origCreate := createLimiter
		createLimiter = newRateLimiter(time.Minute, 10, 10)
		t.Cleanup(func() { createLimiter = origCreate })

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

		// mentions are rate limited per origin
		createLimiter = newRateLimiter(time.Minute, 1, 1)
		if code := post(mention(actorURL+"/n/rl1", "one")); code != http.StatusOK {
			t.Fatalf("first limited mention status = %d, want 200", code)
		}
		if code := post(mention(actorURL+"/n/rl2", "two")); code != http.StatusTooManyRequests {
			t.Fatalf("second limited mention status = %d, want 429", code)
		}
	})
}

func TestDeliverToInboxesDedupAndConcurrency(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		time.Sleep(150 * time.Millisecond)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	origOutbound := outboundHTTP
	outboundHTTP = newTestHTTPSClient(map[string]*httptest.Server{
		"a.example.com": srv,
		"b.example.com": srv,
		"c.example.com": srv,
		"d.example.com": srv,
	})
	t.Cleanup(func() { outboundHTTP = origOutbound })

	inboxes := []string{
		"https://a.example.com/inbox",
		"https://a.example.com/inbox", // duplicate
		"https://b.example.com/inbox",
		"https://c.example.com/inbox",
		"https://d.example.com/inbox",
		"https://a.example.com/inbox", // duplicate
	}
	start := time.Now()
	deliverToInboxes(context.Background(), inboxes, []byte(`{"type":"Create"}`))
	elapsed := time.Since(start)

	if hits.Load() != 4 {
		t.Fatalf("deliveries = %d, want 4 (deduplicated)", hits.Load())
	}
	if elapsed >= 500*time.Millisecond {
		t.Fatalf("delivery took %v, expected concurrent execution (<500ms)", elapsed)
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

func TestActivityPubBodyLimitsAndOutboxPagination(t *testing.T) {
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

		origInbound := inboundClient
		inboundClient = &apClient{hc: newTestHTTPSClient(map[string]*httptest.Server{
			"huge.example.com": hugeSrv,
		})}
		t.Cleanup(func() { inboundClient = origInbound })

		// Direct apClient.Do (used by go-ap/auth key-loader.go) must fail with errResponseBodyTooLarge.
		req, err := http.NewRequest("GET", "https://huge.example.com/key", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := inboundClient.Do(req)
		if err != nil {
			t.Fatalf("Do failed: %v", err)
		}
		_, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if !errors.Is(readErr, errResponseBodyTooLarge) {
			t.Fatalf("apClient.Do ReadAll err = %v, want errResponseBodyTooLarge", readErr)
		}

		// CtxLoadIRI and fetchActor must also reject oversized responses.
		if _, err := inboundClient.CtxLoadIRI(context.Background(), "https://huge.example.com/actor"); err == nil {
			t.Fatal("CtxLoadIRI succeeded on oversized response, want error")
		}
		if _, _, err := fetchActor("https://huge.example.com/actor"); err == nil {
			t.Fatal("fetchActor succeeded on oversized response, want error")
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

	t.Run("outbox paginates tweets with max_id", func(t *testing.T) {
		for id := 100; id < 100+outboxPageSize+3; id++ {
			if _, err := xx.DB.Exec(
				"insert into tweets (id, time, message) values ($1, now(), $2)",
				id, fmt.Sprintf("paged tweet %d", id),
			); err != nil {
				t.Fatal(err)
			}
		}
		t.Cleanup(func() {
			_, _ = xx.DB.Exec("delete from tweets where id >= 100")
		})

		req := httptest.NewRequest("GET", "/d/outbox?page=true", nil)
		req.Header.Set("Accept", "application/activity+json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("page 1 status = %d, want 200", rec.Code)
		}
		var page1 struct {
			ID           string            `json:"id"`
			Next         string            `json:"next"`
			OrderedItems []json.RawMessage `json:"orderedItems"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &page1); err != nil {
			t.Fatal(err)
		}
		if len(page1.OrderedItems) != outboxPageSize {
			t.Fatalf("page 1 items = %d, want %d", len(page1.OrderedItems), outboxPageSize)
		}
		wantNext := fmt.Sprintf("%s?page=true&max_id=%d", ActorOutbox, 103)
		if page1.Next != wantNext {
			t.Fatalf("page 1 next = %q, want %q", page1.Next, wantNext)
		}

		// Second page should return remaining 5 tweets (102, 101, 100, 2, 1) and no next link.
		req2 := httptest.NewRequest("GET", "/d/outbox?page=true&max_id=103", nil)
		req2.Header.Set("Accept", "application/activity+json")
		rec2 := httptest.NewRecorder()
		mux.ServeHTTP(rec2, req2)
		if rec2.Code != http.StatusOK {
			t.Fatalf("page 2 status = %d, want 200", rec2.Code)
		}
		var page2 struct {
			ID           string            `json:"id"`
			Next         string            `json:"next"`
			OrderedItems []json.RawMessage `json:"orderedItems"`
		}
		if err := json.Unmarshal(rec2.Body.Bytes(), &page2); err != nil {
			t.Fatal(err)
		}
		if len(page2.OrderedItems) != 5 {
			t.Fatalf("page 2 items = %d, want 5", len(page2.OrderedItems))
		}
		if page2.Next != "" {
			t.Fatalf("page 2 next = %q, want empty", page2.Next)
		}

		// Invalid max_id returns 400.
		for _, bad := range []string{"abc", "0", "-5"} {
			badReq := httptest.NewRequest("GET", "/d/outbox?page=true&max_id="+bad, nil)
			badReq.Header.Set("Accept", "application/activity+json")
			badRec := httptest.NewRecorder()
			mux.ServeHTTP(badRec, badReq)
			if badRec.Code != http.StatusBadRequest {
				t.Fatalf("max_id=%q status = %d, want 400", bad, badRec.Code)
			}
		}
	})
}

func TestHTTPServerConfig(t *testing.T) {
	srv := newHTTPServer(router())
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

	t.Run("enforces per-IP and global rate limit before outbound key fetch", func(t *testing.T) {
		var remoteHits atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			remoteHits.Add(1)
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		origInbound := inboundClient
		origLimiter := inboxLimiter
		inboundClient = &apClient{hc: newTestHTTPSClient(map[string]*httptest.Server{
			"ratelimit.example.com": srv,
		})}
		inboxLimiter = newRateLimiter(time.Minute, 2, 3)
		t.Cleanup(func() {
			inboundClient = origInbound
			inboxLimiter = origLimiter
		})

		body := []byte(`{"@context":"https://www.w3.org/ns/activitystreams","type":"Create","actor":"https://ratelimit.example.com/u","object":{"type":"Note","content":"hi"}}`)
		sendFrom := func(ip string) int {
			req := signDraft("https://ratelimit.example.com/u#main-key", body)
			req.Header.Set("X-Real-IP", ip)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			return rec.Code
		}

		if code := sendFrom("203.0.113.10"); code != http.StatusUnauthorized {
			t.Fatalf("req 1 status = %d, want 401", code)
		}
		if code := sendFrom("203.0.113.10"); code != http.StatusUnauthorized {
			t.Fatalf("req 2 status = %d, want 401", code)
		}
		// 3rd request from same IP exceeds per-IP limit (2).
		if code := sendFrom("203.0.113.10"); code != http.StatusTooManyRequests {
			t.Fatalf("req 3 (same IP) status = %d, want 429", code)
		}
		// Different IP still allowed up to global limit (3).
		if code := sendFrom("203.0.113.11"); code != http.StatusUnauthorized {
			t.Fatalf("req 4 (new IP) status = %d, want 401", code)
		}
		// Another new IP exceeds global limit (3).
		if code := sendFrom("203.0.113.12"); code != http.StatusTooManyRequests {
			t.Fatalf("req 5 (global cap) status = %d, want 429", code)
		}
		if got := remoteHits.Load(); got != 3 {
			t.Fatalf("remote key server hits = %d, want 3 (rate-limited requests must not fetch)", got)
		}
	})

	t.Run("enforces inbox concurrency semaphore before outbound key fetch", func(t *testing.T) {
		var remoteHits atomic.Int32
		started := make(chan struct{})
		release := make(chan struct{})
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			remoteHits.Add(1)
			select {
			case started <- struct{}{}:
			default:
			}
			<-release
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		origInbound := inboundClient
		origLimiter := inboxLimiter
		origSem := inboxSem
		inboundClient = &apClient{hc: newTestHTTPSClient(map[string]*httptest.Server{
			"busy.example.com": srv,
		})}
		inboxLimiter = newRateLimiter(time.Minute, 10, 20)
		inboxSem = make(chan struct{}, 1)
		t.Cleanup(func() {
			inboundClient = origInbound
			inboxLimiter = origLimiter
			inboxSem = origSem
		})

		body := []byte(`{"@context":"https://www.w3.org/ns/activitystreams","type":"Create","actor":"https://busy.example.com/u","object":{"type":"Note","content":"hi"}}`)
		done := make(chan int, 1)
		go func() {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, signDraft("https://busy.example.com/u#main-key", body))
			done <- rec.Code
		}()

		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for first request to enter remote fetch")
		}

		rec2 := httptest.NewRecorder()
		mux.ServeHTTP(rec2, signDraft("https://busy.example.com/u#main-key", body))
		if rec2.Code != http.StatusServiceUnavailable {
			t.Fatalf("concurrent request status = %d, want 503", rec2.Code)
		}
		if got := remoteHits.Load(); got != 1 {
			t.Fatalf("remote hits while busy = %d, want 1", got)
		}

		close(release)
		if code := <-done; code != http.StatusUnauthorized {
			t.Fatalf("first request status = %d, want 401", code)
		}
	})

	t.Run("propagates request context cancellation to outbound key fetch", func(t *testing.T) {
		started := make(chan struct{})
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-r.Context().Done()
		}))
		defer srv.Close()

		origInbound := inboundClient
		origLimiter := inboxLimiter
		inboundClient = &apClient{hc: newTestHTTPSClient(map[string]*httptest.Server{
			"slow.example.com": srv,
		})}
		inboxLimiter = newRateLimiter(time.Minute, 10, 20)
		t.Cleanup(func() {
			inboundClient = origInbound
			inboxLimiter = origLimiter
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

		origInbound := inboundClient
		origLimiter := inboxLimiter
		origCache := remoteKeys
		inboundClient = &apClient{hc: newTestHTTPSClient(map[string]*httptest.Server{
			"victim-owner.example.com":   victimSrv,
			"attacker-owner.example.com": attackerSrv,
			"same-owner.example.com":     sameSrv,
		})}
		inboxLimiter = newRateLimiter(time.Minute, 20, 40)
		remoteKeys = newRemoteKeyCache(remoteKeyCacheSize, remoteKeyCacheTTL)
		t.Cleanup(func() {
			inboundClient = origInbound
			inboxLimiter = origLimiter
			remoteKeys = origCache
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

		origInbound := inboundClient
		origLimiter := inboxLimiter
		inboundClient = &apClient{hc: newTestHTTPSClient(map[string]*httptest.Server{
			"multi-a.example.com": srv,
			"multi-b.example.com": srv,
		})}
		inboxLimiter = newRateLimiter(time.Minute, 20, 40)
		t.Cleanup(func() {
			inboundClient = origInbound
			inboxLimiter = origLimiter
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

	t.Run("caches verified remote public keys in bounded TTL LRU and never caches unverified keys", func(t *testing.T) {
		var remoteHits atomic.Int32
		actorURL := "https://cached.example.com/users/carol"
		keyID := actorURL + "#main-key"
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			remoteHits.Add(1)
			w.Header().Set("Content-Type", "application/activity+json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"@context": []string{"https://www.w3.org/ns/activitystreams", "https://w3id.org/security/v1"},
				"type":     "Person",
				"id":       actorURL,
				"inbox":    actorURL + "/inbox",
				"publicKey": map[string]any{
					"id":           keyID,
					"owner":        actorURL,
					"publicKeyPem": pubPEM,
				},
			})
		}))
		defer srv.Close()

		origInbound := inboundClient
		origLimiter := inboxLimiter
		origCache := remoteKeys
		inboundClient = &apClient{hc: newTestHTTPSClient(map[string]*httptest.Server{
			"cached.example.com": srv,
		})}
		inboxLimiter = newRateLimiter(time.Minute, 20, 40)
		remoteKeys = newRemoteKeyCache(2, time.Minute)
		t.Cleanup(func() {
			inboundClient = origInbound
			inboxLimiter = origLimiter
			remoteKeys = origCache
		})

		body := []byte(`{"@context":"https://www.w3.org/ns/activitystreams","type":"Create","actor":"` + actorURL + `","object":{"type":"Note","content":"hi"}}`)

		// Invalid signature must fail and NOT populate cache.
		badReq := signDraft(keyID, body)
		badReq.Header.Set("Signature", strings.Replace(badReq.Header.Get("Signature"), `signature="`, `signature="AAAA`, 1))
		recBad := httptest.NewRecorder()
		mux.ServeHTTP(recBad, badReq)
		if recBad.Code != http.StatusUnauthorized {
			t.Fatalf("bad signature status = %d, want 401", recBad.Code)
		}
		if _, ok := remoteKeys.get(keyID); ok {
			t.Fatal("failed verification unexpectedly cached key")
		}
		if got := remoteHits.Load(); got != 1 {
			t.Fatalf("hits after failed request = %d, want 1", got)
		}

		// Valid request fetches once and populates cache.
		rec1 := httptest.NewRecorder()
		mux.ServeHTTP(rec1, signDraft(keyID, body))
		if rec1.Code != http.StatusOK {
			t.Fatalf("first valid request status = %d, want 200; body=%q", rec1.Code, rec1.Body.String())
		}
		if got := remoteHits.Load(); got != 2 {
			t.Fatalf("hits after first valid request = %d, want 2", got)
		}

		// Second valid request hits cache -> 0 additional remote fetches.
		rec2 := httptest.NewRecorder()
		mux.ServeHTTP(rec2, signDraft(keyID, body))
		if rec2.Code != http.StatusOK {
			t.Fatalf("second valid request status = %d, want 200; body=%q", rec2.Code, rec2.Body.String())
		}
		if got := remoteHits.Load(); got != 2 {
			t.Fatalf("hits after cached request = %d, want 2 (0 new fetches)", got)
		}

		// Verify LRU eviction at maxSize=2 and TTL expiration.
		lru := newRemoteKeyCache(2, 50*time.Millisecond)
		mkActor := func(id string) vocab.Actor {
			return vocab.Actor{
				ID:        vocab.IRI(id),
				Type:      vocab.PersonType,
				PublicKey: vocab.PublicKey{ID: vocab.IRI(id + "#k"), PublicKeyPem: pubPEM},
			}
		}
		lru.put("https://a.example/u#k", mkActor("https://a.example/u"))
		lru.put("https://b.example/u#k", mkActor("https://b.example/u"))
		// Touch a so b becomes least-recently-used.
		if _, ok := lru.get("https://a.example/u#k"); !ok {
			t.Fatal("expected a in cache")
		}
		lru.put("https://c.example/u#k", mkActor("https://c.example/u"))
		if _, ok := lru.get("https://b.example/u#k"); ok {
			t.Fatal("expected b to be evicted by LRU")
		}
		if _, ok := lru.get("https://a.example/u#k"); !ok {
			t.Fatal("expected a to remain in cache")
		}
		if _, ok := lru.get("https://c.example/u#k"); !ok {
			t.Fatal("expected c to remain in cache")
		}
		time.Sleep(60 * time.Millisecond)
		if _, ok := lru.get("https://c.example/u#k"); ok {
			t.Fatal("expected c to expire after TTL")
		}
	})
}

func TestFollowGroupKey(t *testing.T) {
	cases := map[string]string{
		"https://evil.example/u":       "evil.example",
		"https://a.evil.example/u":     "evil.example",
		"https://b.c.evil.example/u":   "evil.example",
		"https://A.EVIL.EXAMPLE:443/u": "evil.example",
		"https://mastodon.social/u/x":  "mastodon.social",
		"https://203.0.113.9/u":        "203.0.113.0/24",
		"https://203.0.113.200/u":      "203.0.113.0/24",
		"https://[2001:db8:1:2::9]/u":  "2001:db8:1:2::/64",
		"https://[2001:db8:1:2::a]/u":  "2001:db8:1:2::/64",
	}
	for raw, want := range cases {
		if got := followGroupKey(raw); got != want {
			t.Errorf("followGroupKey(%q) = %q, want %q", raw, got, want)
		}
	}

	exact, pattern := followerGroupMatch("evil.example")
	if exact != "evil.example" || pattern != "%.evil.example" {
		t.Errorf("host group match = %q, %q", exact, pattern)
	}
	exact, pattern = followerGroupMatch("203.0.113.0/24")
	if exact != "203.0.113" || pattern != "203.0.113.%" {
		t.Errorf("ipv4 group match = %q, %q", exact, pattern)
	}
}

func TestStoredProfileBounded(t *testing.T) {
	small := []byte(`{"id":"https://remote.example/u"}`)
	if got := storedProfile(nil, small); !bytes.Equal(got, small) {
		t.Fatalf("small raw profile not preserved: %q", got)
	}
	if got := storedProfile(nil, make([]byte, maxProfileBytes+1)); got != nil {
		t.Fatalf("oversized raw profile stored %d bytes, want nil", len(got))
	}

	hugeName := vocab.Content(strings.Repeat("x", maxProfileBytes*2))
	actor := &vocab.Actor{
		ID:   vocab.IRI("https://remote.example/u"),
		Type: vocab.PersonType,
		Name: vocab.NaturalLanguageValues{vocab.NilLangRef: hugeName},
	}
	if got := storedProfile(actor, nil); len(got) > maxProfileBytes {
		t.Fatalf("stored profile = %d bytes, want <= %d", len(got), maxProfileBytes)
	}
}

func TestInboxHealthTracker(t *testing.T) {
	h := newInboxHealthTracker(2, 2, time.Minute)
	inbox := "https://slow.example/inbox"

	if !h.allow(inbox) {
		t.Fatal("unknown inbox should be allowed")
	}
	h.fail(inbox)
	if !h.allow(inbox) {
		t.Fatal("inbox below failure limit should be allowed")
	}
	h.fail(inbox)
	if h.allow(inbox) {
		t.Fatal("inbox at failure limit should be skipped")
	}
	h.succeed(inbox)
	if !h.allow(inbox) {
		t.Fatal("success should clear failures")
	}

	// The tracker stays bounded when hostile inboxes keep failing.
	h = newInboxHealthTracker(2, 1, time.Minute)
	for i := range 10 {
		h.fail("https://slow" + strconv.Itoa(i) + ".example/inbox")
	}
	if len(h.entries) > 2 {
		t.Fatalf("tracker grew to %d entries, want <= 2", len(h.entries))
	}
}

func TestDeliverToInboxesHonorsCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	deliverToInboxes(ctx, []string{
		"https://a.example.com/inbox",
		"https://b.example.com/inbox",
	}, []byte(`{"type":"Create"}`))
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("delivery with cancelled context took %v", elapsed)
	}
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
