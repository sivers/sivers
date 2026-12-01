package main

import (
	"bytes"
	"context"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/dunglas/httpsfv"
	vocab "github.com/go-ap/activitypub"
	"github.com/go-ap/auth"
	"github.com/go-ap/httpsig"
	"sive.rs/sivers/internal/xx"
)

const (
	ActorID          = "https://sive.rs/d"
	ActorInbox       = "https://sive.rs/d/inbox"
	ActorOutbox      = "https://sive.rs/d/outbox"
	ActorFollowers   = "https://sive.rs/d/followers"
	KeyID            = "https://sive.rs/d#main-key"
	PostBase         = "https://sive.rs/d/posts/" // + Tweet.ID
	inboxHost        = "sive.rs"
	maxSignatureSkew = 5 * time.Minute
)

type apClient struct {
	hc *http.Client
}

type actorVerifier interface {
	Verify(*http.Request) (vocab.Actor, error)
}

type actorVerifierFunc func(*http.Request) (vocab.Actor, error)

func (f actorVerifierFunc) Verify(r *http.Request) (vocab.Actor, error) {
	return f(r)
}

var (
	apubPrivateKey  *rsa.PrivateKey
	outboundHTTP    *http.Client
	inboundClient   *apClient
	inboundVerifier actorVerifier
	asContext       = []string{"https://www.w3.org/ns/activitystreams"}
	asSecContext    = []string{"https://www.w3.org/ns/activitystreams", "https://w3id.org/security/v1"}
)

// INIT: load private key, and HTTP client
func InitActivityPub() error {
	data, err := os.ReadFile("/etc/ssl/fed_private.pem")
	if err != nil {
		return fmt.Errorf("read private key: %w", err)
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return fmt.Errorf("no PEM block in private key file")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		apubPrivateKey = key
	} else {
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return fmt.Errorf("parse private key: %w", err)
		}
		key, ok := parsed.(*rsa.PrivateKey)
		if !ok {
			return fmt.Errorf("private key is not RSA")
		}
		apubPrivateKey = key
	}

	outboundHTTP = &http.Client{
		Transport: http.DefaultTransport,
		Timeout:   15 * time.Second,
	}

	inboundClient = &apClient{hc: &http.Client{Timeout: 10 * time.Second}}
	// Create a fresh verifier per request because go-ap/auth's RFC 9421 verifier
	// stores the resolved actor on a mutable field of its key loader.
	inboundVerifier = actorVerifierFunc(func(r *http.Request) (vocab.Actor, error) {
		return auth.HTTPSignature(auth.WithClient(inboundClient)).Verify(r)
	})

	return nil
}

/////////////// LISTENER-TRIGGERED:

func post2Fedi(tw Tweet) {
	log.Printf("Fedi got Tweet ID=%d message=%s", tw.ID, tw.Message)
	create := wrapCreate(tw)
	body, err := marshalAS(create)
	if err != nil {
		log.Printf("Fedi marshal error: %v", err)
		return
	}
	rows, err := xx.DB.Query("select inbox from followers order by id")
	if err != nil {
		log.Printf("Fedi error getting followers: %v", err)
		return
	}
	defer rows.Close()
	var inboxes []string
	for rows.Next() {
		var inbox string
		if err := rows.Scan(&inbox); err != nil {
			log.Printf("Fedi error reading inbox: %v", err)
			continue
		}
		inboxes = append(inboxes, inbox)
	}
	if err := rows.Err(); err != nil {
		log.Printf("Fedi error reading followers: %v", err)
		return
	}
	rows.Close()

	for _, inbox := range inboxes {
		if err := signedPost(inbox, body); err != nil {
			log.Printf("Fedi FAILED to %s: %v", inbox, err)
		} else {
			log.Printf("Fedi DONE to %s", inbox)
		}
	}
}

/////////////// HTTP HANDLERS: (function names start with ap)

// "GET /d"
// if an ActivityPub client is viewing, give Profile JSON
// if an HTML client, give HTML
func apProfileOrWeb(w http.ResponseWriter, r *http.Request) {

	// ActivityPub client gets profile
	if wantsJSON(r) {
		w.Header().Set("Content-Type", "application/activity+json")
		w.Write(profileJSON)
		return
	} else { // created by ~/scripts/me.rb
		http.ServeFile(w, r, "/var/www/html/sive.rs/d")
	}
}

// "GET /d/" just removes trailing slash for humans
func apDeSlash(w http.ResponseWriter, r *http.Request) {
	if !wantsJSON(r) {
		http.Redirect(w, r, "/d", http.StatusSeeOther)
		return
	}
	http.NotFound(w, r)
}

// "GET /d/outbox"
func apOutbox(w http.ResponseWriter, r *http.Request) {
	if !wantsJSON(r) {
		http.Redirect(w, r, "/d", http.StatusSeeOther)
		return
	}
	w.Header().Set("Content-Type", "application/activity+json")
	if r.URL.Query().Get("page") != "true" {
		var count int
		if err := xx.DB.QueryRow("select count(*) from tweets").Scan(&count); err != nil {
			xx.Oops(w, fmt.Errorf("outbox count: %w", err))
			return
		}
		col := vocab.OrderedCollection{
			Type:       vocab.OrderedCollectionType,
			ID:         vocab.IRI(ActorOutbox),
			TotalItems: uint(count),
			First:      vocab.IRI(ActorOutbox + "?page=true"),
		}
		data, _ := marshalAS(col)
		w.Write(data)
		return
	}
	rows, err := xx.DB.Query("select id, time, message from tweets order by time desc")
	if err != nil {
		xx.Oops(w, fmt.Errorf("outbox query: %w", err))
		return
	}
	defer rows.Close()
	var items vocab.ItemCollection
	for rows.Next() {
		var tw Tweet
		if err := rows.Scan(&tw.ID, &tw.Time, &tw.Message); err != nil {
			xx.Oops(w, fmt.Errorf("outbox row: %w", err))
			return
		}
		items = append(items, wrapCreate(tw))
	}
	if err := rows.Err(); err != nil {
		xx.Oops(w, fmt.Errorf("outbox rows: %w", err))
		return
	}
	page := vocab.OrderedCollectionPage{
		Type:         vocab.OrderedCollectionPageType,
		ID:           vocab.IRI(ActorOutbox + "?page=true"),
		PartOf:       vocab.IRI(ActorOutbox),
		OrderedItems: items,
	}
	data, _ := marshalAS(page)
	w.Write(data)
}

// "GET /d/followers"
func apFollowers(w http.ResponseWriter, r *http.Request) {
	if !wantsJSON(r) {
		http.Redirect(w, r, "/d", http.StatusSeeOther)
		return
	}
	var count int
	if err := xx.DB.QueryRow("select count(*) from followers").Scan(&count); err != nil {
		xx.Oops(w, fmt.Errorf("followers count: %w", err))
		return
	}
	w.Header().Set("Content-Type", "application/activity+json")
	col := vocab.OrderedCollection{
		Type:       vocab.OrderedCollectionType,
		ID:         vocab.IRI(ActorFollowers),
		TotalItems: uint(count),
	}
	data, _ := marshalAS(col)
	w.Write(data)
}

// "GET /d/posts/{id}"
func apPost1(w http.ResponseWriter, r *http.Request) {
	if !wantsJSON(r) {
		http.Redirect(w, r, "/d", 303)
		return
	}
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	var tw Tweet
	err = xx.DB.QueryRow("select id, time, message from tweets where id = $1", id).Scan(&tw.ID, &tw.Time, &tw.Message)
	if err == sql.ErrNoRows {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		xx.Oops(w, fmt.Errorf("post %d: %w", id, err))
		return
	}
	w.Header().Set("Content-Type", "application/activity+json")
	note := noteObject(tw)
	data, _ := marshalAS(note)
	w.Write(data)
}

// "POST /d/inbox"
func apInbox(w http.ResponseWriter, r *http.Request) {
	if r == nil {
		http.Error(w, "bad inbox request", 400)
		return
	}

	if r.Body == nil {
		http.Error(w, "missing inbox request body", 400)
		return
	}

	if inboundVerifier == nil {
		http.Error(w, "inbox server misconfig", 500)
		return
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "inbox bad request", 400)
		return
	}
	defer r.Body.Close()

	// Ignore spoofable proxy headers and pin verification to our canonical inbox host/scheme.
	// go-ap/auth otherwise overrides r.Host from X-Forwarded-Host and scheme from X-Forwarded-Proto.
	r.Header.Del("X-Forwarded-Host")
	r.Header.Del("X-Forwarded-Proto")
	r.Host = inboxHost
	r.Header.Set("Host", inboxHost)
	if r.URL != nil {
		u := *r.URL
		u.Scheme = "https"
		u.Host = inboxHost
		r.URL = &u
	}

	keyIDs, err := validateInboxSignatureRequest(r, body)
	if err != nil || len(keyIDs) == 0 {
		http.Error(w, "inbox signature verification failed", 401)
		return
	}

	// Replace body so the RFC 9421 verifier can read it for Content-Digest verification.
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.GetBody = nil

	// ── Verify inbound request using go-ap/auth (HTTP Signatures) ──
	remoteActor, err := inboundVerifier.Verify(r)
	if err != nil || remoteActor.ID == vocab.PublicNS {
		http.Error(w, "inbox signature verification failed", 401)
		return
	}
	actorURL := remoteActor.ID.String()

	for _, keyID := range keyIDs {
		if !sameOrigin(keyID, actorURL) {
			http.Error(w, "inbox signature key origin mismatch", 401)
			return
		}
	}

	it, err := vocab.UnmarshalJSON(body)
	if err != nil {
		http.Error(w, "bad json", 400)
		return
	}

	var act *vocab.Activity
	if err := vocab.OnActivity(it, func(a *vocab.Activity) error {
		act = a
		return nil
	}); err != nil || act == nil {
		http.Error(w, "not an activity", 400)
		return
	}

	if !itemRefEquals(act.Actor, actorURL) {
		http.Error(w, "activity actor mismatch", 403)
		return
	}

	switch {
	case act.Match(vocab.FollowType):
		remoteInbox := itemToString(remoteActor.Inbox)
		var profile []byte

		if remoteInbox == "" {
			// Dereference actor if metadata is missing
			a, p, err := fetchActor(actorURL)
			if err != nil {
				http.Error(w, "cannot fetch actor", http.StatusBadGateway)
				return
			}
			remoteInbox = itemToString(a.Inbox)
			profile = p
		} else {
			_, p, err := fetchActor(actorURL)
			if err == nil {
				profile = p
			}
		}

		_, err := xx.DB.Exec(
			"insert into followers (actor, inbox, profile) values ($1, $2, $3) on conflict (actor) do update set inbox = $2, profile = $3",
			actorURL, remoteInbox, profile,
		)
		if err != nil {
			xx.Oops(w, fmt.Errorf("save follower %s: %w", actorURL, err))
			return
		}

		// Build Accept activity using the ID of the Follow, rather than the raw interface
		followID := act.ID // from the parsed Follow activity
		accept := vocab.Activity{
			Type:      vocab.AcceptType,
			ID:        vocab.IRI(fmt.Sprintf("%s/activities/accept/%d", ActorID, time.Now().UnixNano())),
			Actor:     vocab.IRI(ActorID),
			Object:    vocab.IRI(followID),                       // IMPORTANT: reference the Follow by ID
			To:        vocab.ItemCollection{vocab.IRI(actorURL)}, // Explicitly addressed
			Published: time.Now().UTC(),
		}
		// Marshal as JSON-LD with @context
		acceptJSON, err := marshalASSec(accept)
		if err != nil {
			log.Printf("follow:accept marshal error: %v", err)
		} else if err := signedPost(remoteInbox, acceptJSON); err != nil {
			log.Printf("SENT follow:accept to %s: %v", remoteInbox, err)
		}
		w.WriteHeader(http.StatusAccepted)

	case act.Match(vocab.UndoType):
		var wasFollow bool
		_ = vocab.OnActivity(act.Object, func(a *vocab.Activity) error {
			if a.Match(vocab.FollowType) {
				wasFollow = true
			}
			return nil
		})
		if wasFollow {
			if _, err := xx.DB.Exec("delete from followers where actor = $1", actorURL); err != nil {
				xx.Oops(w, fmt.Errorf("delete follower %s: %w", actorURL, err))
				return
			}
		}
		w.WriteHeader(http.StatusOK)

	case act.Match(vocab.CreateType):
		var note *vocab.Object
		if err := vocab.OnObject(act.Object, func(o *vocab.Object) error {
			note = o
			return nil
		}); err != nil || note == nil {
			w.WriteHeader(http.StatusOK)
			return
		}
		if note.Match(vocab.NoteType) && mentionsMe(note) {
			noteID := itemToString(note)
			content := vocab.ContentOf(*note)
			var refsID *int
			if inReplyTo := itemToString(note.InReplyTo); inReplyTo != "" {
				refsID = matchPostID(inReplyTo)
			}
			_, err := xx.DB.Exec(
				"insert into mentions (refs_id, userid, message, apub) values ($1, $2, $3, $4)",
				refsID, actorURL, content, noteID,
			)
			if err != nil {
				xx.Oops(w, fmt.Errorf("save mention %s: %w", noteID, err))
				return
			}
		}
		w.WriteHeader(http.StatusOK)

	default:
		w.WriteHeader(http.StatusOK)
	}
}

///////////// HELPERS:

func wantsJSON(r *http.Request) bool {
	accept := r.Header.Get("Accept")
	return strings.Contains(accept, "application/activity+json") ||
		strings.Contains(accept, "application/ld+json")
}

var linkRe = regexp.MustCompile(`(https?://(\S+))`)
var postIDRe = regexp.MustCompile(`^https://sive\.rs/d/posts/(\d+)$`)

func noteObject(tw Tweet) vocab.Object {
	id := vocab.IRI(fmt.Sprintf("%s%d", PostBase, tw.ID))
	content := fmt.Sprintf("<p>%s</p>", linkRe.ReplaceAllString(html.EscapeString(tw.Message), `<a href="$1">$2</a>`))
	return vocab.Object{
		Type:         vocab.NoteType,
		ID:           id,
		URL:          id,
		AttributedTo: vocab.IRI(ActorID),
		MediaType:    vocab.MimeType("text/html"),
		Content: vocab.NaturalLanguageValues{
			vocab.NilLangRef: vocab.Content(content),
		},
		Published: tw.Time.UTC(),
		To: vocab.ItemCollection{
			vocab.IRI("https://www.w3.org/ns/activitystreams#Public"),
		},
		CC: vocab.ItemCollection{
			vocab.IRI(ActorFollowers),
		},
	}
}

func wrapCreate(tw Tweet) vocab.Activity {
	note := noteObject(tw)
	return vocab.Activity{
		Type:      vocab.CreateType,
		ID:        vocab.IRI(fmt.Sprintf("%s%d#create", PostBase, tw.ID)),
		Actor:     vocab.IRI(ActorID),
		Published: tw.Time.UTC(),
		To:        note.To,
		CC:        note.CC,
		Object:    note,
	}
}

func signedPost(inboxURL string, body []byte) error {
	req, err := http.NewRequest("POST", inboxURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/activity+json")
	req.Header.Set("Accept", "application/activity+json")

	sum := sha256.Sum256(body)
	req.Header.Set("Digest", "SHA-256="+base64.StdEncoding.EncodeToString(sum[:]))
	req.Header.Set("Date", time.Now().UTC().Format(http.TimeFormat))
	req.Host = req.URL.Host
	req.Header.Set("Host", req.URL.Host)

	headersToSign := []string{"(request-target)", "host", "date", "digest"}
	signer := httpsig.NewSigner(KeyID, apubPrivateKey, httpsig.RSASHA256, headersToSign)
	if err := signer.Sign(req); err != nil {
		return fmt.Errorf("failed to sign request: %w", err)
	}

	resp, err := outboundHTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return fmt.Errorf("deliver %s: status %d: %s", inboxURL, resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}

func marshalWithContext(ctx any, v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}

	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}

	m["@context"] = ctx
	return json.Marshal(m)
}

func marshalAS(v any) ([]byte, error) {
	return marshalWithContext(asContext, v)
}

func marshalASSec(v any) ([]byte, error) {
	return marshalWithContext(asSecContext, v)
}

func (c *apClient) Do(req *http.Request) (*http.Response, error) {
	return c.hc.Do(req)
}

func (c *apClient) LoadIRI(iri vocab.IRI) (vocab.Item, error) {
	return c.CtxLoadIRI(context.Background(), iri)
}

func (c *apClient) CtxGet(ctx context.Context, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/activity+json")
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	return resp, nil
}

func (c *apClient) CtxLoadIRI(ctx context.Context, iri vocab.IRI) (vocab.Item, error) {
	resp, err := c.CtxGet(ctx, iri.String())
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, fmt.Errorf("nil response loading %s", iri)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("load %s: status %d: %s", iri, resp.StatusCode, strings.TrimSpace(string(b)))
	}
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	it, err := vocab.UnmarshalJSON(b)
	if err != nil {
		return nil, err
	}
	return it, nil
}

func itemToString(it vocab.Item) string {
	if vocab.IsNil(it) {
		return ""
	}
	switch v := it.(type) {
	case vocab.IRI:
		return v.String()
	case *vocab.IRI:
		if v == nil {
			return ""
		}
		return v.String()
	case vocab.Link:
		if v.Href.String() != "" {
			return v.Href.String()
		}
		return v.ID.String()
	case *vocab.Link:
		if v == nil {
			return ""
		}
		if v.Href.String() != "" {
			return v.Href.String()
		}
		return v.ID.String()
	default:
		return it.GetLink().String()
	}
}

func itemRefEquals(it vocab.Item, want string) bool {
	return itemToString(it) == want
}

func fetchActor(actorURL string) (*vocab.Actor, []byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	resp, err := inboundClient.CtxGet(ctx, actorURL)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("fetch %s: status %d", actorURL, resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, err
	}

	it, err := vocab.UnmarshalJSON(body)
	if err != nil {
		return nil, nil, err
	}

	var act *vocab.Actor
	if err := vocab.OnActor(it, func(a *vocab.Actor) error {
		act = a
		return nil
	}); err != nil {
		return nil, nil, err
	}
	if act == nil {
		return nil, nil, fmt.Errorf("actor %s: not an actor", actorURL)
	}
	return act, body, nil
}

// check if to, cc, or tag contains my actorID.
func mentionsMe(note *vocab.Object) bool {
	if note == nil {
		return false
	}
	me := strings.TrimSpace(ActorID)

	checkColl := func(col vocab.ItemCollection) bool {
		for _, it := range col {
			if itemRefEquals(it, me) {
				return true
			}
		}
		return false
	}
	if checkColl(note.To) || checkColl(note.CC) {
		return true
	}

	var found bool
	if err := vocab.OnItemCollection(note.Tag, func(col *vocab.ItemCollection) error {
		found = checkColl(*col)
		return nil
	}); err == nil {
		return found
	}
	return itemRefEquals(note.Tag, me)
}

func validateInboxSignatureRequest(r *http.Request, body []byte) ([]string, error) {
	if len(r.Header.Values("Signature-Input")) > 0 {
		if r.Header.Get("Signature-Input") == "" {
			return nil, fmt.Errorf("empty Signature-Input header")
		}
		return validateRFCSignatureRequest(r)
	}
	return validateDraftSignatureRequest(r, body)
}

func validateDraftSignatureRequest(r *http.Request, body []byte) ([]string, error) {
	sigVals := r.Header.Values("Signature")
	authVals := r.Header.Values("Authorization")

	var raw string
	switch {
	case len(sigVals) > 0:
		if len(sigVals) != 1 || sigVals[0] == "" {
			return nil, fmt.Errorf("invalid Signature header")
		}
		for _, a := range authVals {
			if strings.Contains(a, "keyId") || strings.Contains(a, "headers") || strings.Contains(a, "signature") {
				return nil, fmt.Errorf("conflicting Signature and Authorization headers")
			}
		}
		raw = sigVals[0]
	case len(authVals) > 0:
		if len(authVals) != 1 || !strings.HasPrefix(authVals[0], "Signature ") {
			return nil, fmt.Errorf("invalid Authorization header")
		}
		raw = strings.TrimPrefix(authVals[0], "Signature ")
	default:
		return nil, fmt.Errorf("missing signature header")
	}

	var (
		keyID      string
		signedHdrs map[string]bool
		seenKeyID  bool
		seenHdrs   bool
		seenSig    bool
	)
	for part := range strings.SplitSeq(raw, ",") {
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			return nil, fmt.Errorf("malformed signature parameter")
		}
		// go-fed/httpsig matches exact untrimmed keys and silently falls back to
		// ["date"] if "headers" has surrounding whitespace; reject any mismatch.
		if strings.TrimSpace(k) != k {
			return nil, fmt.Errorf("unexpected whitespace in signature parameter key")
		}
		v = strings.Trim(v, `"`)
		switch k {
		case "keyId":
			if seenKeyID || v == "" {
				return nil, fmt.Errorf("invalid keyId parameter")
			}
			seenKeyID = true
			keyID = v
		case "headers":
			if seenHdrs || v == "" {
				return nil, fmt.Errorf("invalid headers parameter")
			}
			seenHdrs = true
			signedHdrs = make(map[string]bool)
			for h := range strings.SplitSeq(v, " ") {
				if h != "" {
					signedHdrs[strings.ToLower(h)] = true
				}
			}
		case "signature":
			if seenSig || v == "" {
				return nil, fmt.Errorf("invalid signature parameter")
			}
			seenSig = true
		}
	}
	if !seenKeyID || !seenHdrs || !seenSig {
		return nil, fmt.Errorf("missing required signature parameters")
	}

	for _, reqHdr := range []string{"(request-target)", "host", "date", "digest"} {
		if !signedHdrs[reqHdr] {
			return nil, fmt.Errorf("missing required signed header %q", reqHdr)
		}
	}

	if err := verifyFreshDate(r.Header); err != nil {
		return nil, err
	}
	if err := verifyDraftDigest(r.Header, body); err != nil {
		return nil, err
	}
	return []string{keyID}, nil
}

func validateRFCSignatureRequest(r *http.Request) ([]string, error) {
	dict, err := httpsfv.UnmarshalDictionary(r.Header.Values("Signature-Input"))
	if err != nil {
		return nil, fmt.Errorf("invalid Signature-Input: %w", err)
	}
	names := dict.Names()
	if len(names) == 0 {
		return nil, fmt.Errorf("empty Signature-Input dictionary")
	}

	var keyIDs []string
	for _, label := range names {
		member, _ := dict.Get(label)
		list, ok := member.(httpsfv.InnerList)
		if !ok || list.Params == nil {
			return nil, fmt.Errorf("invalid Signature-Input member %q", label)
		}

		rawKeyID, ok := list.Params.Get("keyid")
		keyID, isStr := rawKeyID.(string)
		if !ok || !isStr || keyID == "" {
			return nil, fmt.Errorf("missing keyid in Signature-Input %q", label)
		}
		keyIDs = append(keyIDs, keyID)

		covered := make(map[string]bool, len(list.Items))
		for _, item := range list.Items {
			name, ok := item.Value.(string)
			if !ok {
				return nil, fmt.Errorf("invalid component identifier in Signature-Input %q", label)
			}
			if item.Params != nil {
				if _, hasReq := item.Params.Get("req"); hasReq {
					return nil, fmt.Errorf("unexpected req parameter on %q", name)
				}
				if _, hasKey := item.Params.Get("key"); hasKey {
					continue
				}
			}
			covered[name] = true
		}

		// Require body digest, method, host/authority, and path coverage.
		if !covered["content-digest"] {
			return nil, fmt.Errorf("Signature-Input %q must cover content-digest", label)
		}
		if !covered["@method"] {
			return nil, fmt.Errorf("Signature-Input %q must cover @method", label)
		}
		if !covered["@authority"] && !covered["@target-uri"] && !covered["host"] {
			return nil, fmt.Errorf("Signature-Input %q must cover authority or host", label)
		}
		if !covered["@path"] && !covered["@target-uri"] && !covered["@request-target"] {
			return nil, fmt.Errorf("Signature-Input %q must cover path or target", label)
		}

		if rawCreated, hasCreated := list.Params.Get("created"); hasCreated {
			created, ok := rawCreated.(int64)
			if !ok {
				return nil, fmt.Errorf("invalid created parameter in Signature-Input %q", label)
			}
			diff := time.Since(time.Unix(created, 0))
			if diff < -maxSignatureSkew || diff > maxSignatureSkew {
				return nil, fmt.Errorf("Signature-Input %q created outside allowed window", label)
			}
		} else {
			if !covered["date"] {
				return nil, fmt.Errorf("Signature-Input %q must include created or cover date", label)
			}
			if err := verifyFreshDate(r.Header); err != nil {
				return nil, err
			}
		}
	}
	return keyIDs, nil
}

func verifyFreshDate(h http.Header) error {
	vals := h.Values("Date")
	if len(vals) != 1 {
		return fmt.Errorf("missing or multiple Date headers")
	}
	t, err := http.ParseTime(vals[0])
	if err != nil {
		return fmt.Errorf("invalid Date header: %w", err)
	}
	diff := time.Since(t)
	if diff < -maxSignatureSkew || diff > maxSignatureSkew {
		return fmt.Errorf("Date header outside allowed window")
	}
	return nil
}

func verifyDraftDigest(h http.Header, body []byte) error {
	vals := h.Values("Digest")
	if len(vals) == 0 {
		return fmt.Errorf("missing Digest header")
	}
	want := sha256.Sum256(body)
	foundSHA256 := false
	for _, hdr := range vals {
		for entry := range strings.SplitSeq(hdr, ",") {
			alg, val, ok := strings.Cut(strings.TrimSpace(entry), "=")
			if !ok {
				return fmt.Errorf("malformed Digest entry")
			}
			if strings.EqualFold(strings.TrimSpace(alg), "SHA-256") {
				got, err := base64.StdEncoding.DecodeString(strings.TrimSpace(val))
				if err != nil || subtle.ConstantTimeCompare(got, want[:]) != 1 {
					return fmt.Errorf("SHA-256 Digest mismatch")
				}
				foundSHA256 = true
			}
		}
	}
	if !foundSHA256 {
		return fmt.Errorf("missing SHA-256 Digest")
	}
	return nil
}

func sameOrigin(a, b string) bool {
	ua, err := url.Parse(a)
	if err != nil || ua.Scheme == "" || ua.Host == "" {
		return false
	}
	ub, err := url.Parse(b)
	if err != nil || ub.Scheme == "" || ub.Host == "" {
		return false
	}
	if !strings.EqualFold(ua.Scheme, ub.Scheme) || !strings.EqualFold(ua.Hostname(), ub.Hostname()) {
		return false
	}
	port := func(u *url.URL) string {
		if p := u.Port(); p != "" {
			return p
		}
		switch strings.ToLower(u.Scheme) {
		case "https":
			return "443"
		case "http":
			return "80"
		}
		return ""
	}
	return port(ua) == port(ub)
}

// matchPostID extracts a tweet ID from an exact https://sive.rs/d/posts/{id} URL.
func matchPostID(url string) *int {
	m := postIDRe.FindStringSubmatch(url)
	if m == nil {
		return nil
	}
	id, err := strconv.Atoi(m[1])
	if err != nil {
		return nil
	}
	return &id
}

var profileJSON = []byte(`{"@context":["https://www.w3.org/ns/activitystreams","https://w3id.org/security/v1"],"type":"Person","id":"https://sive.rs/d","name":"Derek Sivers","url":"https://sive.rs","preferredUsername":"d","summary":"Author of <em>Useful Not True</em>, <em>How to Live</em>, <em>Hell Yeah Or No</em>, <em>Anything You Want</em>, and more. I’m a slow thinker, explorer, xenophile, and love a different point of view.","attachment":[{"type":"PropertyValue","name":"Website","value":"<a href=\"https://sive.rs/\" rel=\"me\">sive.rs</a>"},{"type":"PropertyValue","name":"What I’m doing now","value":"<a href=\"https://sive.rs/now\">sive.rs/now</a>"},{"type":"PropertyValue","name":"Location","value":"New Zealand"}],"inbox":"https://sive.rs/d/inbox","outbox":"https://sive.rs/d/outbox","followers":"https://sive.rs/d/followers","endpoints":{"sharedInbox":"https://sive.rs/d/inbox"},"icon":{"type":"Image","mediaType":"image/jpeg","url":"https://m.sive.rs/images/avatar.jpg"},"publicKey":{"id":"https://sive.rs/d#main-key","owner":"https://sive.rs/d","publicKeyPem":"-----BEGIN PUBLIC KEY-----\nMIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8AMIIBCgKCAQEAwGSYvTyaSY2fy0BvHRAV\n+7rbE5yGRLz0O9WoAIWZNDQmXBt8+XC7MEuVlYxprVOAGJOongQb9bmkMuT+mUwF\ncwvpiITRbiJkw7UEe0i9gVEe0TFhMLvgZDRNLweP1x5VzyMQOMe4AyoLiJP3i/aZ\nMISZJV0vn7+4hycXwU9WePVBg3qb/oVFEvxwN462CE0CNs8eta58tIBQUQYVKUFS\nYlQO1rCG6oW941osLlfnSeXvLl0h2kuWhUU0xjM5aiNqgTbwk0izX8A0BOqmpLrc\nYqVQ5jmJmj44XusOJefltdvvesOw81W3wtbfCFJqL/30QZohJzQGyf+a8Hrq/evb\npwIDAQAB\n-----END PUBLIC KEY-----"}}`)
