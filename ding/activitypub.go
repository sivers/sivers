package main

import (
	"bytes"
	"container/list"
	"context"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/dunglas/httpsfv"
	vocab "github.com/go-ap/activitypub"
	"github.com/go-ap/auth"
	"github.com/go-ap/filters"
	"github.com/go-ap/httpsig"
	"golang.org/x/net/publicsuffix"
	"sive.rs/sivers/internal/xx"
)

const (
	ActorID                = "https://sive.rs/d"
	ActorInbox             = "https://sive.rs/d/inbox"
	ActorOutbox            = "https://sive.rs/d/outbox"
	ActorFollowers         = "https://sive.rs/d/followers"
	KeyID                  = "https://sive.rs/d#main-key"
	PostBase               = "https://sive.rs/d/posts/" // + Tweet.ID
	inboxHost              = "sive.rs"
	maxSignatureSkew       = 5 * time.Minute
	maxInboxBodyBytes      = 1 << 20 // 1 MiB
	maxRemoteBodyBytes     = 1 << 20 // 1 MiB
	maxProfileBytes        = 4 << 10 // 4 KiB cap on followers.profile
	outboxPageSize         = 20
	maxFollowers           = 10000
	maxFollowersPerDomain  = maxFollowers / 10 // per registrable domain or IP block
	maxDeliveryConcurrency = 8
	maxDeliveryBudget      = 10 * time.Minute // bounds one post's whole fan-out
	maxInboxFailures       = 5                // misses before an inbox is skipped
	inboxFailureCooldown   = 30 * time.Minute
	maxInboxHealthEntries  = 4096
	maxAcceptConcurrency   = 8
	maxInboxConcurrency    = 8
	maxRFCSignatureLabels  = 2
	inboxWindow            = time.Minute
	inboxPerIPLimit        = 60
	inboxGlobalLimit       = 180
	inboxVerifyTimeout     = 8 * time.Second
	remoteKeyCacheSize     = 256
	remoteKeyCacheTTL      = 5 * time.Minute
	followWindow           = time.Minute
	followPerOriginLimit   = 10
	followGlobalLimit      = 60
	createWindow           = time.Minute
	createPerOriginLimit   = 10
	createGlobalLimit      = 60
	maxMentions            = 10000
	maxMentionBytes        = 16 << 10 // 16 KiB
)

type inboxKeyIDsCtxKey struct{}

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

// appCtx scopes outbound ActivityPub work that must outlive the request that
// triggered it. main cancels it on shutdown so deliveries stop promptly.
var appCtx, appCancel = context.WithCancel(context.Background())

var (
	apubPrivateKey  *rsa.PrivateKey
	outboundHTTP    *http.Client
	inboundClient   *apClient
	inboundVerifier actorVerifier
	inboxLimiter    = newRateLimiter(inboxWindow, inboxPerIPLimit, inboxGlobalLimit)
	inboxSem        = make(chan struct{}, maxInboxConcurrency)
	remoteKeys      = newRemoteKeyCache(remoteKeyCacheSize, remoteKeyCacheTTL)
	followLimiter   = newFollowRateLimiter(followWindow, followPerOriginLimit, followGlobalLimit)
	createLimiter   = newRateLimiter(createWindow, createPerOriginLimit, createGlobalLimit)
	acceptSem       = make(chan struct{}, maxAcceptConcurrency)
	inboxHealth     = newInboxHealthTracker(maxInboxHealthEntries, maxInboxFailures, inboxFailureCooldown)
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

	safeTransport := newSafeTransport(net.DefaultResolver)
	outboundHTTP = &http.Client{
		Transport:     safeTransport,
		Timeout:       15 * time.Second,
		CheckRedirect: disallowRedirects,
	}

	inboundClient = &apClient{hc: &http.Client{
		Transport:     safeTransport,
		Timeout:       inboxVerifyTimeout,
		CheckRedirect: disallowRedirects,
	}}
	// Create a fresh verifier per request because go-ap/auth's RFC 9421 verifier
	// stores the resolved actor on a mutable field of its key loader.
	inboundVerifier = actorVerifierFunc(func(r *http.Request) (vocab.Actor, error) {
		ctx, cancel := context.WithTimeout(r.Context(), inboxVerifyTimeout)
		defer cancel()
		keyIDs, _ := r.Context().Value(inboxKeyIDsCtxKey{}).([]string)
		vc := newVerifyAPClient(ctx, inboundClient, keyIDs)
		opts := []auth.InitFn{auth.WithClient(vc)}
		if ks := newCachedKeyStore(remoteKeys, keyIDs); ks != nil {
			opts = append(opts, auth.WithStorage(ks))
		}
		return auth.HTTPSignature(opts...).Verify(r)
	})

	return nil
}

/////////////// LISTENER-TRIGGERED:

func post2Fedi(ctx context.Context, tw Tweet) {
	log.Printf("Fedi got Tweet ID=%d message=%s", tw.ID, tw.Message)
	create := wrapCreate(tw)
	body, err := marshalAS(create)
	if err != nil {
		log.Printf("Fedi marshal error: %v", err)
		return
	}
	rows, err := xx.DB.Query("select distinct inbox from followers where inbox is not null and inbox <> '' order by inbox")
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

	deliverToInboxes(ctx, inboxes, body)
}

// deliverToInboxes fans body out to inboxes with a bounded worker pool and an
// overall budget, so a set of slow or tarpitting inboxes cannot hold the post
// (or process shutdown) hostage. Inboxes that keep failing are skipped until
// their cooldown expires.
func deliverToInboxes(ctx context.Context, inboxes []string, body []byte) {
	if len(inboxes) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, maxDeliveryBudget)
	defer cancel()

	seen := make(map[string]struct{}, len(inboxes))
	targets := make(chan string)
	var wg sync.WaitGroup
	for range maxDeliveryConcurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for target := range targets {
				if err := signedPost(ctx, target, body); err != nil {
					inboxHealth.fail(target)
					log.Printf("Fedi FAILED to %s: %v", target, err)
				} else {
					inboxHealth.succeed(target)
					log.Printf("Fedi DONE to %s", target)
				}
			}
		}()
	}

	var skipped int
producer:
	for _, inbox := range inboxes {
		if _, dup := seen[inbox]; dup {
			continue
		}
		seen[inbox] = struct{}{}
		if !inboxHealth.allow(inbox) {
			skipped++
			continue
		}
		select {
		case targets <- inbox:
		case <-ctx.Done():
			break producer
		}
	}
	close(targets)
	wg.Wait()
	if skipped > 0 {
		log.Printf("Fedi skipped %d unhealthy inboxes", skipped)
	}
	if err := ctx.Err(); err != nil && len(seen) > skipped {
		log.Printf("Fedi delivery stopped early: %v", err)
	}
}

func deliverAsync(ctx context.Context, inboxURL string, body []byte) {
	select {
	case acceptSem <- struct{}{}:
		go func() {
			defer func() { <-acceptSem }()
			if err := signedPost(ctx, inboxURL, body); err != nil {
				log.Printf("SENT follow:accept to %s: %v", inboxURL, err)
			}
		}()
	default:
		log.Printf("follow:accept queue full, dropping delivery to %s", inboxURL)
	}
}

// inboxHealthTracker remembers inboxes that keep failing so a hostile follower
// cannot tarpit every future delivery. Entries expire so a flaky server can
// recover on its own.
type inboxHealthTracker struct {
	mu       sync.Mutex
	maxSize  int
	limit    int
	cooldown time.Duration
	entries  map[string]*inboxFailure
}

type inboxFailure struct {
	count   int
	retryAt time.Time
}

func newInboxHealthTracker(maxSize, limit int, cooldown time.Duration) *inboxHealthTracker {
	return &inboxHealthTracker{
		maxSize:  maxSize,
		limit:    limit,
		cooldown: cooldown,
		entries:  make(map[string]*inboxFailure),
	}
}

func (h *inboxHealthTracker) allow(inbox string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	e, ok := h.entries[inbox]
	if !ok || e.count < h.limit {
		return true
	}
	if !time.Now().Before(e.retryAt) {
		delete(h.entries, inbox)
		return true
	}
	return false
}

func (h *inboxHealthTracker) succeed(inbox string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.entries, inbox)
}

func (h *inboxHealthTracker) fail(inbox string) {
	now := time.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	e, ok := h.entries[inbox]
	if !ok {
		if len(h.entries) >= h.maxSize {
			h.pruneLocked(now)
			if len(h.entries) >= h.maxSize {
				return
			}
		}
		e = &inboxFailure{}
		h.entries[inbox] = e
	}
	if e.count < h.limit {
		e.count++
	}
	if e.count >= h.limit {
		e.retryAt = now.Add(h.cooldown)
	}
}

func (h *inboxHealthTracker) pruneLocked(now time.Time) {
	for inbox, e := range h.entries {
		if !now.Before(e.retryAt) {
			delete(h.entries, inbox)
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
	var (
		rows     *sql.Rows
		err      error
		pageID   = ActorOutbox + "?page=true"
		maxIDStr = r.URL.Query().Get("max_id")
	)
	if maxIDStr != "" {
		maxID, err := strconv.Atoi(maxIDStr)
		if err != nil || maxID <= 0 {
			http.Error(w, "invalid max_id", http.StatusBadRequest)
			return
		}
		pageID = fmt.Sprintf("%s?page=true&max_id=%d", ActorOutbox, maxID)
		rows, err = xx.DB.Query("select id, time, message from tweets where id < $1 order by id desc limit $2", maxID, outboxPageSize+1)
	} else {
		rows, err = xx.DB.Query("select id, time, message from tweets order by id desc limit $1", outboxPageSize+1)
	}
	if err != nil {
		xx.Oops(w, fmt.Errorf("outbox query: %w", err))
		return
	}
	defer rows.Close()
	var tweets []Tweet
	for rows.Next() {
		var tw Tweet
		if err := rows.Scan(&tw.ID, &tw.Time, &tw.Message); err != nil {
			xx.Oops(w, fmt.Errorf("outbox row: %w", err))
			return
		}
		tweets = append(tweets, tw)
	}
	if err := rows.Err(); err != nil {
		xx.Oops(w, fmt.Errorf("outbox rows: %w", err))
		return
	}
	hasMore := len(tweets) > outboxPageSize
	if hasMore {
		tweets = tweets[:outboxPageSize]
	}
	items := make(vocab.ItemCollection, 0, len(tweets))
	for _, tw := range tweets {
		items = append(items, wrapCreate(tw))
	}
	page := vocab.OrderedCollectionPage{
		Type:         vocab.OrderedCollectionPageType,
		ID:           vocab.IRI(pageID),
		PartOf:       vocab.IRI(ActorOutbox),
		OrderedItems: items,
	}
	if hasMore && len(tweets) > 0 {
		lastID := tweets[len(tweets)-1].ID
		page.Next = vocab.IRI(fmt.Sprintf("%s?page=true&max_id=%d", ActorOutbox, lastID))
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

	if !inboxLimiter.allow(clientIP(r)) {
		http.Error(w, "too many inbox requests", http.StatusTooManyRequests)
		return
	}
	select {
	case inboxSem <- struct{}{}:
		defer func() { <-inboxSem }()
	default:
		http.Error(w, "inbox busy", http.StatusServiceUnavailable)
		return
	}

	origBody := http.MaxBytesReader(w, r.Body, maxInboxBodyBytes)
	defer origBody.Close()
	body, err := io.ReadAll(origBody)
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			http.Error(w, "inbox payload too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "inbox bad request", 400)
		return
	}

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
	for _, keyID := range keyIDs {
		if _, err := validateRemoteURL(keyID); err != nil {
			http.Error(w, "inbox signature key invalid", 401)
			return
		}
		if !sameOrigin(keyID, keyIDs[0]) {
			http.Error(w, "inbox signature key origin mismatch", 401)
			return
		}
	}

	// Replace body so the RFC 9421 verifier can read it for Content-Digest verification.
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.GetBody = nil

	verifyReq := r.WithContext(context.WithValue(r.Context(), inboxKeyIDsCtxKey{}, keyIDs))

	// ── Verify inbound request using go-ap/auth (HTTP Signatures) ──
	remoteActor, err := inboundVerifier.Verify(verifyReq)
	if err != nil || remoteActor.ID == vocab.PublicNS {
		http.Error(w, "inbox signature verification failed", 401)
		return
	}
	actorURL := remoteActor.ID.String()
	if _, err := validateRemoteURL(actorURL); err != nil {
		http.Error(w, "inbox actor url invalid", 401)
		return
	}

	for _, keyID := range keyIDs {
		if !sameOrigin(keyID, actorURL) {
			http.Error(w, "inbox signature key origin mismatch", 401)
			return
		}
	}
	if allSameString(keyIDs) {
		remoteKeys.put(keyIDs[0], remoteActor)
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
		if !itemRefEquals(act.Object, ActorID) {
			http.Error(w, "follow target mismatch", http.StatusBadRequest)
			return
		}
		group := followGroupKey(actorURL)
		if group == "" {
			group = urlOrigin(actorURL)
		}
		if group == "" || !followLimiter.allow(group) {
			http.Error(w, "too many follow requests", http.StatusTooManyRequests)
			return
		}

		// Signature verification already loaded the actor (with its inbox)
		// from the remote, so only fetch the document when the inbox is
		// missing from what we have.
		remoteInbox := itemToString(remoteActor.Inbox)
		var profile []byte
		if remoteInbox == "" {
			a, raw, err := fetchActorContext(r.Context(), actorURL)
			if err != nil {
				http.Error(w, "cannot fetch actor", http.StatusBadGateway)
				return
			}
			if a.ID.String() != actorURL {
				http.Error(w, "actor id mismatch", http.StatusBadGateway)
				return
			}
			remoteInbox = itemToString(a.Inbox)
			profile = storedProfile(a, raw)
		} else {
			profile = storedProfile(&remoteActor, nil)
		}

		if _, err := validateRemoteURL(remoteInbox); err != nil || !sameOrigin(remoteInbox, actorURL) {
			http.Error(w, "invalid remote inbox", http.StatusBadRequest)
			return
		}

		limited, err := saveFollower(r.Context(), actorURL, remoteInbox, group, profile)
		if err != nil {
			xx.Oops(w, fmt.Errorf("save follower %s: %w", actorURL, err))
			return
		}
		if limited {
			http.Error(w, "follower limit reached", http.StatusServiceUnavailable)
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
		} else {
			deliverAsync(appCtx, remoteInbox, acceptJSON)
		}
		w.WriteHeader(http.StatusAccepted)

	case act.Match(vocab.UndoType):
		var wasFollow bool
		var badTarget bool
		var actorMismatch bool
		_ = vocab.OnActivity(act.Object, func(a *vocab.Activity) error {
			if a.Match(vocab.FollowType) {
				if !vocab.IsNil(a.Actor) && !itemRefEquals(a.Actor, actorURL) {
					actorMismatch = true
					return nil
				}
				if !itemRefEquals(a.Object, ActorID) {
					badTarget = true
					return nil
				}
				wasFollow = true
			}
			return nil
		})
		if actorMismatch {
			http.Error(w, "undo follow actor mismatch", http.StatusForbidden)
			return
		}
		if badTarget {
			http.Error(w, "undo follow target mismatch", http.StatusBadRequest)
			return
		}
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
		if !vocab.IsNil(note.AttributedTo) && !itemRefEquals(note.AttributedTo, actorURL) {
			http.Error(w, "note attribution mismatch", http.StatusForbidden)
			return
		}
		if note.Match(vocab.NoteType) && mentionsMe(note) {
			if !itemRefEquals(note.AttributedTo, actorURL) {
				http.Error(w, "note attribution mismatch", http.StatusForbidden)
				return
			}
			noteID := itemToString(note)
			if noteID == "" {
				http.Error(w, "note id missing", http.StatusBadRequest)
				return
			}
			if !sameOrigin(noteID, actorURL) {
				http.Error(w, "note id origin mismatch", http.StatusForbidden)
				return
			}
			if !createLimiter.allow(followGroupKey(actorURL)) {
				http.Error(w, "too many mentions", http.StatusTooManyRequests)
				return
			}
			content := cleanMentionContent(vocab.ContentOf(*note))
			if content == "" {
				w.WriteHeader(http.StatusOK)
				return
			}
			var refsID *int
			if inReplyTo := itemToString(note.InReplyTo); inReplyTo != "" {
				refsID = matchPostID(inReplyTo)
			}
			// Bound the table, and treat replayed note ids as already seen.
			res, err := xx.DB.Exec(
				"insert into mentions (refs_id, userid, message, apub) select $1, $2, $3, $4 where (select count(*) from mentions) < $5 on conflict (apub) do nothing",
				refsID, actorURL, content, noteID, maxMentions,
			)
			if err != nil {
				xx.Oops(w, fmt.Errorf("save mention %s: %w", noteID, err))
				return
			}
			if n, err := res.RowsAffected(); err == nil && n == 0 {
				var exists bool
				if err := xx.DB.QueryRow("select exists(select 1 from mentions where apub = $1)", noteID).Scan(&exists); err != nil {
					xx.Oops(w, fmt.Errorf("check mention %s: %w", noteID, err))
					return
				}
				if !exists {
					http.Error(w, "mentions limit reached", http.StatusServiceUnavailable)
					return
				}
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

func signedPost(ctx context.Context, inboxURL string, body []byte) error {
	if _, err := validateRemoteURL(inboxURL); err != nil {
		return fmt.Errorf("invalid inbox url %q: %w", inboxURL, err)
	}
	req, err := http.NewRequestWithContext(ctx, "POST", inboxURL, bytes.NewReader(body))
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
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	return limitResponseBody(resp, maxRemoteBodyBytes), nil
}

func (c *apClient) LoadIRI(iri vocab.IRI) (vocab.Item, error) {
	return c.CtxLoadIRI(context.Background(), iri)
}

func (c *apClient) CtxGet(ctx context.Context, rawURL string) (*http.Response, error) {
	if _, err := validateRemoteURL(rawURL); err != nil {
		return nil, fmt.Errorf("invalid url %q: %w", rawURL, err)
	}
	req, err := http.NewRequestWithContext(ctx, "GET", rawURL, nil)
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
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return nil, fmt.Errorf("load %s: status %d: %s", iri, resp.StatusCode, strings.TrimSpace(string(b)))
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxRemoteBodyBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxRemoteBodyBytes {
		return nil, fmt.Errorf("load %s: response too large", iri)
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
	return fetchActorContext(context.Background(), actorURL)
}

func fetchActorContext(parent context.Context, actorURL string) (*vocab.Actor, []byte, error) {
	ctx, cancel := context.WithTimeout(parent, inboxVerifyTimeout)
	defer cancel()

	resp, err := inboundClient.CtxGet(ctx, actorURL)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("fetch %s: status %d", actorURL, resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxRemoteBodyBytes+1))
	if err != nil {
		return nil, nil, err
	}
	if len(body) > maxRemoteBodyBytes {
		return nil, nil, fmt.Errorf("fetch %s: response too large", actorURL)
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

var tagRe = regexp.MustCompile(`(?s)<[^>]*>`)

// Remote note content is HTML. mentions.message is plain text, so strip markup
// (after decoding entities, so escaped markup is stripped too) and cap length.
func cleanMentionContent(s string) string {
	s = truncateUTF8(s, maxMentionBytes)
	s = html.UnescapeString(s)
	s = tagRe.ReplaceAllString(s, " ")
	s = strings.ReplaceAll(s, "<", "")
	s = strings.Join(strings.Fields(s), " ")
	return truncateUTF8(s, maxMentionBytes)
}

func truncateUTF8(s string, max int) string {
	if max < 0 {
		max = 0
	}
	if len(s) <= max {
		return s
	}
	for max > 0 && !utf8.RuneStart(s[max]) {
		max--
	}
	return s[:max]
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
	if len(names) > maxRFCSignatureLabels {
		return nil, fmt.Errorf("too many signatures in Signature-Input (%d > %d)", len(names), maxRFCSignatureLabels)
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

// followGroupKey groups every host that a single party can cheaply control:
// the registrable domain for hostnames (*.evil.example all collapse to
// evil.example) and the surrounding address block for IP literals. Used to key
// rate limits and the per-group follower cap.
func followGroupKey(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return urlOrigin(rawURL)
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" {
		return urlOrigin(rawURL)
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		ip = ip.Unmap()
		if ip.Is4() {
			return netip.PrefixFrom(ip, 24).Masked().String()
		}
		return netip.PrefixFrom(ip, 64).Masked().String()
	}
	if domain, err := publicsuffix.EffectiveTLDPlusOne(host); err == nil {
		return domain
	}
	return host
}

// followerGroupMatch turns a followGroupKey into the equality value and LIKE
// pattern used by followerGroupCountSQL to count followers in the same group.
func followerGroupMatch(group string) (exact, pattern string) {
	if p, err := netip.ParsePrefix(group); err == nil {
		addr := p.Masked().Addr()
		if addr.Is4() {
			// "203.0.113" matches every host in the /24.
			prefix := strings.TrimSuffix(addr.String(), ".0")
			return prefix, prefix + ".%"
		}
		return addr.String(), addr.String()
	}
	return group, "%." + group
}

// followerGroupCountSQL counts followers whose actor host belongs to the same
// client group as $1/$2. actors are validated https URLs, so the host is the
// scheme-less authority.
const followerGroupCountSQL = `
select count(*) from followers
where regexp_replace(lower(split_part(regexp_replace(actor, '^[a-zA-Z][a-zA-Z0-9+.-]*://', ''), '/', 1)), ':[0-9]+$', '') = $1
   or regexp_replace(lower(split_part(regexp_replace(actor, '^[a-zA-Z][a-zA-Z0-9+.-]*://', ''), '/', 1)), ':[0-9]+$', '') like $2`

// followersLockKey serializes follower writes so the global and per-group caps
// cannot be raced by concurrent follows.
const followersLockKey = int64(0x666f6c6c6f77) // "follow"

// saveFollower inserts or refreshes a follower under an advisory lock. It
// reports limited when the follow would exceed maxFollowers or
// maxFollowersPerDomain. The checks and the write happen in one transaction,
// so concurrent follows cannot slip past the caps.
func saveFollower(ctx context.Context, actorURL, inbox, group string, profile []byte) (limited bool, err error) {
	tx, err := xx.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, "select pg_advisory_xact_lock($1)", followersLockKey); err != nil {
		return false, err
	}

	var exists bool
	if err := tx.QueryRowContext(ctx, "select exists(select 1 from followers where actor = $1)", actorURL).Scan(&exists); err != nil {
		return false, err
	}
	if !exists {
		var count int
		if err := tx.QueryRowContext(ctx, "select count(*) from followers").Scan(&count); err != nil {
			return false, err
		}
		if count >= maxFollowers {
			return true, nil
		}
		exact, pattern := followerGroupMatch(group)
		var groupCount int
		if err := tx.QueryRowContext(ctx, followerGroupCountSQL, exact, pattern).Scan(&groupCount); err != nil {
			return false, err
		}
		if groupCount >= maxFollowersPerDomain {
			return true, nil
		}
	}

	if _, err := tx.ExecContext(ctx,
		"insert into followers (actor, inbox, profile) values ($1, $2, $3) on conflict (actor) do update set inbox = $2, profile = $3",
		actorURL, inbox, profile,
	); err != nil {
		return false, err
	}
	return false, tx.Commit()
}

// storedProfile keeps followers.profile small. The raw actor document is kept
// when it already fits; otherwise only the fields we might display are stored.
// Without a cap a remote could park maxRemoteBodyBytes per follower.
func storedProfile(actor *vocab.Actor, raw []byte) []byte {
	if len(raw) > 0 && len(raw) <= maxProfileBytes {
		return raw
	}
	if actor == nil {
		return nil
	}
	b, err := marshalAS(vocab.Actor{
		ID:                actor.ID,
		Type:              actor.Type,
		Name:              actor.Name,
		URL:               actor.URL,
		PreferredUsername: actor.PreferredUsername,
		Inbox:             actor.Inbox,
		Published:         actor.Published,
	})
	if err != nil || len(b) > maxProfileBytes {
		return nil
	}
	return b
}

func urlOrigin(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	port := u.Port()
	if port == "" {
		switch scheme {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	return scheme + "://" + net.JoinHostPort(host, port)
}

func sameOrigin(a, b string) bool {
	oa := urlOrigin(a)
	ob := urlOrigin(b)
	return oa != "" && oa == ob
}

var blockedIPPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),       // RFC 1122 "this network"
	netip.MustParsePrefix("100.64.0.0/10"),   // RFC 6598 shared address space (CGNAT)
	netip.MustParsePrefix("192.0.0.0/24"),    // RFC 6890 IETF protocol assignments
	netip.MustParsePrefix("192.0.2.0/24"),    // RFC 5737 TEST-NET-1
	netip.MustParsePrefix("198.18.0.0/15"),   // RFC 2544 benchmarking
	netip.MustParsePrefix("198.51.100.0/24"), // RFC 5737 TEST-NET-2
	netip.MustParsePrefix("203.0.113.0/24"),  // RFC 5737 TEST-NET-3
	netip.MustParsePrefix("240.0.0.0/4"),     // RFC 1112 reserved
	netip.MustParsePrefix("100::/64"),        // RFC 6666 discard-only
	netip.MustParsePrefix("2001:db8::/32"),   // RFC 3849 documentation
	netip.MustParsePrefix("64:ff9b::/96"),    // RFC 6052 NAT64 well-known
	netip.MustParsePrefix("64:ff9b:1::/48"),  // RFC 8215 NAT64 local-use
	netip.MustParsePrefix("fec0::/10"),       // RFC 3879 deprecated site-local
}

func isPublicIP(ip netip.Addr) bool {
	if !ip.IsValid() || ip.Zone() != "" {
		return false
	}
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	for _, pfx := range blockedIPPrefixes {
		if pfx.Contains(ip) {
			return false
		}
	}
	return true
}

var localPublicHosts = []string{
	inboxHost,
	"nownownow.com",
	"sivers.org",
}

// Collected at init before OpenBSD pledge() restricts interface enumeration.
var localPublicIPs = collectLocalPublicIPs()

func collectLocalPublicIPs() map[netip.Addr]struct{} {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	res := make(map[netip.Addr]struct{})
	for _, a := range addrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if ip == nil {
			continue
		}
		if addr, ok := netip.AddrFromSlice(ip); ok {
			addr = addr.Unmap()
			if isPublicIP(addr) {
				res[addr] = struct{}{}
			}
		}
	}
	return res
}

func isAllowedRemoteIP(ip netip.Addr) bool {
	if !isPublicIP(ip) {
		return false
	}
	_, isLocal := localPublicIPs[ip.Unmap()]
	return !isLocal
}

func isBlockedHostname(host string) bool {
	h := strings.TrimRight(strings.ToLower(host), ".")
	if h == "" || h == "localhost" ||
		strings.HasSuffix(h, ".localhost") ||
		strings.HasSuffix(h, ".local") ||
		strings.HasSuffix(h, ".internal") {
		return true
	}
	for _, localHost := range localPublicHosts {
		if h == localHost || strings.HasSuffix(h, "."+localHost) {
			return true
		}
	}
	return false
}

func validateRemoteURL(rawURL string) (*url.URL, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("parse url: %w", err)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return nil, fmt.Errorf("scheme %q is not https", u.Scheme)
	}
	if u.Opaque != "" {
		return nil, fmt.Errorf("opaque url not allowed")
	}
	if u.User != nil {
		return nil, fmt.Errorf("userinfo not allowed in url")
	}
	host := u.Hostname()
	if host == "" {
		return nil, fmt.Errorf("missing host")
	}
	if p := u.Port(); p != "" && p != "443" {
		return nil, fmt.Errorf("port %q not allowed", p)
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if !isAllowedRemoteIP(ip) {
			return nil, fmt.Errorf("IP %s not allowed", ip)
		}
		return u, nil
	}
	if isBlockedHostname(host) {
		return nil, fmt.Errorf("host %q not allowed", host)
	}
	return u, nil
}

type netIPResolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

var errResponseBodyTooLarge = errors.New("remote response body too large")

type limitedReadCloser struct {
	rc        io.ReadCloser
	remaining int64
}

func (l *limitedReadCloser) Read(p []byte) (int, error) {
	if l.remaining <= 0 {
		var probe [1]byte
		n, err := l.rc.Read(probe[:])
		if n > 0 {
			return 0, errResponseBodyTooLarge
		}
		if err == nil {
			return 0, nil
		}
		return 0, err
	}
	if int64(len(p)) > l.remaining {
		p = p[:l.remaining]
	}
	n, err := l.rc.Read(p)
	l.remaining -= int64(n)
	return n, err
}

func (l *limitedReadCloser) Close() error {
	return l.rc.Close()
}

func limitResponseBody(resp *http.Response, limit int64) *http.Response {
	if resp == nil || resp.Body == nil {
		return resp
	}
	if _, ok := resp.Body.(*limitedReadCloser); !ok {
		resp.Body = &limitedReadCloser{rc: resp.Body, remaining: limit}
	}
	return resp
}

type safeRoundTripper struct {
	base http.RoundTripper
}

func (rt *safeRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL == nil {
		return nil, fmt.Errorf("missing request url")
	}
	if _, err := validateRemoteURL(req.URL.String()); err != nil {
		return nil, err
	}
	resp, err := rt.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	return limitResponseBody(resp, maxRemoteBodyBytes), nil
}

func disallowRedirects(_ *http.Request, _ []*http.Request) error {
	return fmt.Errorf("redirects are not allowed")
}

func safeDialContext(dialer *net.Dialer, resolver netIPResolver) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("invalid dial address %q: %w", addr, err)
		}
		if port != "443" {
			return nil, fmt.Errorf("blocked connection to non-443 port %q", port)
		}
		if ip, err := netip.ParseAddr(host); err == nil {
			if !isAllowedRemoteIP(ip) {
				return nil, fmt.Errorf("blocked connection to disallowed IP %s", ip)
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
		}
		if isBlockedHostname(host) {
			return nil, fmt.Errorf("blocked connection to host %q", host)
		}
		ips, err := resolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("no IP addresses resolved for host %q", host)
		}
		for _, ip := range ips {
			if !isAllowedRemoteIP(ip) {
				return nil, fmt.Errorf("blocked connection to host %q resolving to disallowed IP %s", host, ip)
			}
		}
		var lastErr error
		for _, ip := range ips {
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		return nil, lastErr
	}
}

func newSafeTransport(resolver netIPResolver) http.RoundTripper {
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.Proxy = nil
	base.DialContext = safeDialContext(dialer, resolver)
	return &safeRoundTripper{base: base}
}

type rateLimiter struct {
	mu          sync.Mutex
	window      time.Duration
	perKey      int
	globalLimit int
	buckets     map[string][]time.Time
	global      []time.Time
}

func newRateLimiter(window time.Duration, perKey, globalLimit int) *rateLimiter {
	return &rateLimiter{
		window:      window,
		perKey:      perKey,
		globalLimit: globalLimit,
		buckets:     make(map[string][]time.Time),
	}
}

func newFollowRateLimiter(window time.Duration, perOrigin, globalLimit int) *rateLimiter {
	return newRateLimiter(window, perOrigin, globalLimit)
}

func pruneTimes(ts []time.Time, cutoff time.Time) []time.Time {
	i := 0
	for i < len(ts) && !ts[i].After(cutoff) {
		i++
	}
	if i == 0 {
		return ts
	}
	return append(ts[:0], ts[i:]...)
}

func (rl *rateLimiter) allow(key string) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	now := time.Now()
	cutoff := now.Add(-rl.window)

	rl.global = pruneTimes(rl.global, cutoff)
	if len(rl.global) >= rl.globalLimit {
		return false
	}

	if len(rl.buckets) > rl.globalLimit*2 {
		for k, ts := range rl.buckets {
			ts = pruneTimes(ts, cutoff)
			if len(ts) == 0 {
				delete(rl.buckets, k)
			} else {
				rl.buckets[k] = ts
			}
		}
	}

	ts := pruneTimes(rl.buckets[key], cutoff)
	if len(ts) >= rl.perKey {
		if len(ts) == 0 {
			delete(rl.buckets, key)
		} else {
			rl.buckets[key] = ts
		}
		return false
	}
	rl.buckets[key] = append(ts, now)
	rl.global = append(rl.global, now)
	return true
}

func clientIP(r *http.Request) string {
	if ip := strings.TrimSpace(r.Header.Get("X-Real-IP")); ip != "" {
		if addr, err := netip.ParseAddr(ip); err == nil {
			return addr.Unmap().String()
		}
		return ip
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil && host != "" {
		if addr, err := netip.ParseAddr(host); err == nil {
			return addr.Unmap().String()
		}
		return host
	}
	return r.RemoteAddr
}

func allSameString(xs []string) bool {
	if len(xs) == 0 {
		return false
	}
	for _, x := range xs[1:] {
		if x != xs[0] {
			return false
		}
	}
	return true
}

type verifyAPClient struct {
	base          *apClient
	ctx           context.Context
	allowedOrigin string

	mu         sync.Mutex
	lastOrigin string
}

func newVerifyAPClient(ctx context.Context, base *apClient, keyIDs []string) *verifyAPClient {
	allowedOrigin := ""
	if len(keyIDs) > 0 {
		allowedOrigin = urlOrigin(keyIDs[0])
	}
	return &verifyAPClient{
		base:          base,
		ctx:           ctx,
		allowedOrigin: allowedOrigin,
	}
}

func (c *verifyAPClient) Do(req *http.Request) (*http.Response, error) {
	if c.base == nil {
		return nil, fmt.Errorf("missing inbound client")
	}
	if req == nil || req.URL == nil {
		return nil, fmt.Errorf("missing request url")
	}
	rawURL := req.URL.String()
	if _, err := validateRemoteURL(rawURL); err != nil {
		return nil, fmt.Errorf("invalid url %q: %w", rawURL, err)
	}
	origin := urlOrigin(rawURL)
	if origin == "" {
		return nil, fmt.Errorf("invalid origin for %q", rawURL)
	}
	if c.allowedOrigin != "" && origin != c.allowedOrigin {
		return nil, fmt.Errorf("key fetch origin %q does not match allowed origin %q", origin, c.allowedOrigin)
	}
	c.mu.Lock()
	c.lastOrigin = origin
	c.mu.Unlock()

	return c.base.Do(req.Clone(c.ctx))
}

func (c *verifyAPClient) CtxLoadIRI(_ context.Context, iri vocab.IRI) (vocab.Item, error) {
	if c.base == nil {
		return nil, fmt.Errorf("missing inbound client")
	}
	rawURL := iri.String()
	if _, err := validateRemoteURL(rawURL); err != nil {
		return nil, fmt.Errorf("invalid url %q: %w", rawURL, err)
	}
	c.mu.Lock()
	expectedOrigin := c.lastOrigin
	c.mu.Unlock()
	if expectedOrigin == "" {
		expectedOrigin = c.allowedOrigin
	}
	if expectedOrigin == "" || urlOrigin(rawURL) != expectedOrigin {
		return nil, fmt.Errorf("cross-origin key owner %q does not match key origin %q", rawURL, expectedOrigin)
	}
	return c.base.CtxLoadIRI(c.ctx, iri)
}

type cachedKeyEntry struct {
	keyID     string
	actor     vocab.Actor
	expiresAt time.Time
}

type remoteKeyCache struct {
	mu      sync.Mutex
	maxSize int
	ttl     time.Duration
	ll      *list.List
	entries map[string]*list.Element
}

func newRemoteKeyCache(maxSize int, ttl time.Duration) *remoteKeyCache {
	return &remoteKeyCache{
		maxSize: maxSize,
		ttl:     ttl,
		ll:      list.New(),
		entries: make(map[string]*list.Element),
	}
}

func (c *remoteKeyCache) get(keyID string) (vocab.Actor, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	elem, ok := c.entries[keyID]
	if !ok {
		return vocab.Actor{}, false
	}
	entry := elem.Value.(*cachedKeyEntry)
	if time.Now().After(entry.expiresAt) {
		c.ll.Remove(elem)
		delete(c.entries, keyID)
		return vocab.Actor{}, false
	}
	c.ll.MoveToFront(elem)
	return entry.actor, true
}

func (c *remoteKeyCache) put(keyID string, actor vocab.Actor) {
	if keyID == "" || c.maxSize <= 0 || c.ttl <= 0 || actor.PublicKey.PublicKeyPem == "" {
		return
	}
	minimal := vocab.Actor{
		ID:        actor.ID,
		Type:      actor.Type,
		PublicKey: actor.PublicKey,
	}
	if inbox := itemToString(actor.Inbox); inbox != "" {
		minimal.Inbox = vocab.IRI(inbox)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	now := time.Now()
	if elem, ok := c.entries[keyID]; ok {
		entry := elem.Value.(*cachedKeyEntry)
		if !now.After(entry.expiresAt) &&
			entry.actor.ID == minimal.ID &&
			entry.actor.PublicKey.PublicKeyPem == minimal.PublicKey.PublicKeyPem {
			c.ll.MoveToFront(elem)
			return
		}
		entry.actor = minimal
		entry.expiresAt = now.Add(c.ttl)
		c.ll.MoveToFront(elem)
		return
	}
	elem := c.ll.PushFront(&cachedKeyEntry{
		keyID:     keyID,
		actor:     minimal,
		expiresAt: now.Add(c.ttl),
	})
	c.entries[keyID] = elem
	for c.ll.Len() > c.maxSize {
		back := c.ll.Back()
		if back == nil {
			break
		}
		evicted := back.Value.(*cachedKeyEntry)
		c.ll.Remove(back)
		delete(c.entries, evicted.keyID)
	}
}

func (c *remoteKeyCache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ll.Init()
	clear(c.entries)
}

var errKeyCacheMiss = errors.New("key not in cache")

type cachedKeyStore struct {
	cache  *remoteKeyCache
	byBase map[string]string
}

func stripFragment(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	if u.Fragment != "" {
		u.Fragment = ""
		return u.String()
	}
	return rawURL
}

func newCachedKeyStore(cache *remoteKeyCache, keyIDs []string) *cachedKeyStore {
	if cache == nil || len(keyIDs) == 0 {
		return nil
	}
	byBase := make(map[string]string, len(keyIDs))
	ambiguous := make(map[string]bool)
	for _, keyID := range keyIDs {
		base := stripFragment(keyID)
		if base == "" {
			continue
		}
		if prev, exists := byBase[base]; exists && prev != keyID {
			ambiguous[base] = true
			continue
		}
		byBase[base] = keyID
	}
	for base := range ambiguous {
		delete(byBase, base)
	}
	if len(byBase) == 0 {
		return nil
	}
	return &cachedKeyStore{cache: cache, byBase: byBase}
}

func (s *cachedKeyStore) Load(iri vocab.IRI, _ ...filters.Check) (vocab.Item, error) {
	keyID, ok := s.byBase[iri.String()]
	if !ok {
		return nil, errKeyCacheMiss
	}
	actor, ok := s.cache.get(keyID)
	if !ok {
		return nil, errKeyCacheMiss
	}
	return &actor, nil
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
