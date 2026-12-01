package main

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

	var victimActorURL string
	victimSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	victimActorURL = victimSrv.URL + "/actor"

	// Attacker serves a PublicKey whose owner claims to be the victim, with attacker's key.
	var attackerKeyURL string
	attackerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/activity+json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"@context":     "https://w3id.org/security/v1",
			"id":           attackerKeyURL,
			"owner":        victimActorURL,
			"publicKeyPem": encodePubPEM(&attackerKey.PublicKey),
		})
	}))
	defer attackerSrv.Close()
	attackerKeyURL = attackerSrv.URL + "/key"

	if _, err := xx.DB.Exec(
		"insert into followers (id, person_id, actor, inbox, profile, pubkey) values (3, 1, $1, $2, '{}', 'x')",
		victimActorURL, victimActorURL+"/inbox",
	); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = xx.DB.Exec("delete from followers where id = 3")
	})

	signReq := func(keyID string, priv *rsa.PrivateKey, body []byte) *http.Request {
		req := httptest.NewRequest("POST", "https://sive.rs/d/inbox", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/activity+json")
		sum := sha256.Sum256(body)
		req.Header.Set("Digest", "SHA-256="+base64.StdEncoding.EncodeToString(sum[:]))
		req.Header.Set("Date", time.Now().UTC().Format(http.TimeFormat))
		req.Host = "sive.rs"
		req.Header.Set("Host", "sive.rs")
		signer := httpsig.NewSigner(keyID, priv, httpsig.RSASHA256, []string{"(request-target)", "host", "date", "digest"})
		if err := signer.Sign(req); err != nil {
			t.Fatal(err)
		}
		return req
	}

	undoBody := []byte(`{"@context":"https://www.w3.org/ns/activitystreams","type":"Undo","id":"` + victimActorURL + `/undo/1","actor":"` + victimActorURL + `","object":{"type":"Follow","actor":"` + victimActorURL + `","object":"https://sive.rs/d"}}`)

	mux := router()

	t.Run("rejects key-owner impersonation", func(t *testing.T) {
		req := signReq(attackerKeyURL, attackerKey, undoBody)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401; body=%q", rec.Code, rec.Body.String())
		}
		var count int
		if err := xx.DB.QueryRow("select count(*) from followers where actor = $1", victimActorURL).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("victim follower was deleted by attacker (count = %d)", count)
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

const PGSETUP = `
insert into tweets (id, time, message) values (1, '2026-02-02 01:23:45+00', 'older tweet');
insert into tweets (id, time, message) values (2, '2026-03-03 01:23:45+00', 'newer tweet');

insert into people (id, name) values (1, 'Uno');
insert into people (id, name) values (2, 'Dos');

insert into followers (id, person_id, actor, inbox, profile, pubkey) values (1, 1, 'https://localhost.uno/', 'https://localhost.uno/inbox', '{}', 'xunox');
insert into followers (id, person_id, actor, inbox, profile, pubkey) values (2, 2, 'https://localhost.dos/', 'https://localhost.dos/inbox', '{}', 'xdosx');
`

const PGTEARDOWN = `
delete from tweets;
delete from followers;
delete from people;
`
