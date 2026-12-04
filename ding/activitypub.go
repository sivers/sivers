package main

// This file is the bridge: serves the actor and its posts,
// manages follows, sends tweets, collects replies and mentions.
//
// Inbox authentication in activitypub_verify.go 
// Remote HTTP policy in activitypub_http.go
// ... so the account logic doesn't have to handle either.

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	vocab "github.com/go-ap/activitypub"
	"sive.rs/sivers/internal/xx"
)

const (
	ActorID            = "https://sive.rs/d"
	ActorOutbox        = "https://sive.rs/d/outbox"
	ActorFollowers     = "https://sive.rs/d/followers"
	KeyID              = "https://sive.rs/d#main-key"
	PostBase           = "https://sive.rs/d/posts/" // + Tweet.ID
	maxInboxBodyBytes  = 1 << 20                    // 1 MiB
	maxFollowers       = 10000
	maxTweetDeliveries = 8
	outboxPageSize     = 20
	maxMentions        = 10000
	maxMentionBytes    = 16 << 10 // 16 KiB
)

// appCtx scopes outbound ActivityPub work that must outlive the request that
// triggered it. main cancels it on shutdown so deliveries stop promptly.
var appCtx, appCancel = context.WithCancel(context.Background())

var (
	apubPrivateKey  *rsa.PrivateKey
	outboundHTTP    *http.Client
	tweetDeliveries = make(chan struct{}, maxTweetDeliveries)
	inboundHTTP     *http.Client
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

	inboundHTTP = &http.Client{
		Transport:     safeTransport,
		Timeout:       inboxVerifyTimeout,
		CheckRedirect: disallowRedirects,
	}

	return nil
}

/////////////// LISTENER-TRIGGERED:

// post2Fedi fans out a tweet using delivery slots shared across tweets.
func post2Fedi(ctx context.Context, tw Tweet) {
	log.Printf("Fedi got Tweet ID=%d message=%s", tw.ID, tw.Message)
	create := wrapCreate(tw)
	body, err := marshalAS(create)
	if err != nil {
		log.Printf("Fedi marshal error: %v", err)
		return
	}
	rows, err := xx.DB.QueryContext(ctx, "select distinct inbox from followers where inbox is not null and inbox <> ''")
	if err != nil {
		log.Printf("Fedi error getting followers: %v", err)
		return
	}
	var inboxes []string
	for rows.Next() {
		var inbox string
		if err := rows.Scan(&inbox); err != nil {
			log.Printf("Fedi error reading inbox: %v", err)
			continue
		}
		inboxes = append(inboxes, inbox)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		log.Printf("Fedi error reading followers: %v", err)
		return
	}

	var wg sync.WaitGroup
	defer wg.Wait()
	for _, inbox := range inboxes {
		select {
		case tweetDeliveries <- struct{}{}:
		case <-ctx.Done():
			return
		}
		wg.Go(func() {
			defer func() { <-tweetDeliveries }()
			if err := signedPost(ctx, inbox, body); err != nil {
				log.Printf("Fedi FAILED to %s: %v", inbox, err)
			}
		})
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
		var count uint
		if err := xx.DB.QueryRowContext(r.Context(), "select count(*) from (select 1 from tweets where message is not null limit $1) recent", outboxPageSize).Scan(&count); err != nil {
			xx.Oops(w, fmt.Errorf("outbox count: %w", err))
			return
		}
		col := vocab.OrderedCollection{
			Type:       vocab.OrderedCollectionType,
			ID:         vocab.IRI(ActorOutbox),
			TotalItems: count,
			First:      vocab.IRI(ActorOutbox + "?page=true"),
		}
		data, _ := marshalAS(col)
		w.Write(data)
		return
	}
	rows, err := xx.DB.QueryContext(r.Context(), "select id, time, message from tweets where message is not null order by time desc, id desc limit $1", outboxPageSize)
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
	err = xx.DB.QueryRowContext(r.Context(), "select id, time, message from tweets where id = $1 and message is not null", id).Scan(&tw.ID, &tw.Time, &tw.Message)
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

	if inboundHTTP == nil {
		http.Error(w, "inbox server misconfig", 500)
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

	remoteActor, err := verifyInbox(r, body)
	if err != nil {
		http.Error(w, "inbox signature verification failed", http.StatusUnauthorized)
		return
	}
	actorURL := remoteActor.ID.String()

	it, err := vocab.UnmarshalJSON(body)
	if err != nil {
		http.Error(w, "bad json", 400)
		return
	}

	act, err := vocab.ToActivity(it)
	if err != nil || act == nil {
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

		remoteInbox := itemToString(remoteActor.Inbox)
		if _, err := validateRemoteURL(remoteInbox); err != nil || !sameOrigin(remoteInbox, actorURL) {
			http.Error(w, "invalid remote inbox", http.StatusBadRequest)
			return
		}

		limited, err := saveFollower(actorURL, remoteInbox)
		if err != nil {
			xx.Oops(w, fmt.Errorf("save follower %s: %w", actorURL, err))
			return
		}
		if limited {
			http.Error(w, "follower limit reached", http.StatusServiceUnavailable)
			return
		}

		accept := vocab.Activity{
			Type:      vocab.AcceptType,
			ID:        vocab.IRI(fmt.Sprintf("%s/activities/accept/%d", ActorID, time.Now().UnixNano())),
			Actor:     vocab.IRI(ActorID),
			Object:    vocab.IRI(act.ID),
			To:        vocab.ItemCollection{vocab.IRI(actorURL)},
			Published: time.Now().UTC(),
		}
		acceptJSON, err := marshalASSec(accept)
		if err != nil {
			log.Printf("follow:accept marshal error: %v", err)
		} else if err := signedPost(appCtx, remoteInbox, acceptJSON); err != nil {
			log.Printf("follow:accept to %s failed: %v", remoteInbox, err)
		}
		w.WriteHeader(http.StatusAccepted)

	case act.Match(vocab.UndoType):
		follow, err := vocab.ToActivity(act.Object)
		if err != nil || follow == nil || !follow.Match(vocab.FollowType) {
			w.WriteHeader(http.StatusOK)
			return
		}
		if !vocab.IsNil(follow.Actor) && !itemRefEquals(follow.Actor, actorURL) {
			http.Error(w, "undo follow actor mismatch", http.StatusForbidden)
			return
		}
		if !itemRefEquals(follow.Object, ActorID) {
			http.Error(w, "undo follow target mismatch", http.StatusBadRequest)
			return
		}
		if _, err := xx.DB.ExecContext(r.Context(), "delete from followers where actor = $1", actorURL); err != nil {
			xx.Oops(w, fmt.Errorf("delete follower %s: %w", actorURL, err))
			return
		}
		w.WriteHeader(http.StatusOK)

	case act.Match(vocab.CreateType):
		apCreate(w, r, act, actorURL)

	default:
		w.WriteHeader(http.StatusOK)
	}
}

func apCreate(w http.ResponseWriter, r *http.Request, act *vocab.Activity, actorURL string) {
	note, err := vocab.ToObject(act.Object)
	if err != nil || note == nil {
		w.WriteHeader(http.StatusOK)
		return
	}
	if !vocab.IsNil(note.AttributedTo) && !itemRefEquals(note.AttributedTo, actorURL) {
		http.Error(w, "note attribution mismatch", http.StatusForbidden)
		return
	}
	if !note.Match(vocab.NoteType) {
		w.WriteHeader(http.StatusOK)
		return
	}

	ctx := r.Context()
	refsID := matchPostID(itemToString(note.InReplyTo))
	if refsID != nil {
		var exists bool
		err := xx.DB.QueryRowContext(ctx, "select exists(select 1 from tweets where id = $1 and message is not null)", *refsID).Scan(&exists)
		if err != nil {
			xx.Oops(w, fmt.Errorf("check reply target %d: %w", *refsID, err))
			return
		}
		if !exists {
			refsID = nil
		}
	}
	if refsID == nil && !mentionsMe(note) {
		w.WriteHeader(http.StatusOK)
		return
	}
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
	content := cleanMentionContent(vocab.ContentOf(*note))
	if content == "" {
		w.WriteHeader(http.StatusOK)
		return
	}

	// Bound the table, and treat replayed note ids as already seen.
	res, err := xx.DB.ExecContext(ctx,
		"insert into mentions (refs_id, userid, message, apub) select $1, $2, $3, $4 where (select count(*) from mentions) < $5 on conflict (apub) do nothing",
		refsID, actorURL, content, noteID, maxMentions,
	)
	if err != nil {
		xx.Oops(w, fmt.Errorf("save mention %s: %w", noteID, err))
		return
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		var exists bool
		if err := xx.DB.QueryRowContext(ctx, "select exists(select 1 from mentions where apub = $1)", noteID).Scan(&exists); err != nil {
			xx.Oops(w, fmt.Errorf("check mention %s: %w", noteID, err))
			return
		}
		if !exists {
			http.Error(w, "mentions limit reached", http.StatusServiceUnavailable)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}

///////////// HELPERS:

func wantsJSON(r *http.Request) bool {
	accept := r.Header.Get("Accept")
	return strings.Contains(accept, "application/activity+json") ||
		strings.Contains(accept, "application/ld+json")
}

var linkRe = regexp.MustCompile(`(https?://(\S+))`)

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

// saveFollower adds or refreshes a follower. It reports limited when the
// table already holds maxFollowers and this actor isn't one of them.
func saveFollower(actorURL, inbox string) (limited bool, err error) {
	res, err := xx.DB.Exec(
		"insert into followers (actor, inbox) select $1, $2 where (select count(*) from followers) < $3 on conflict (actor) do update set inbox = $2",
		actorURL, inbox, maxFollowers,
	)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		var exists bool
		if err := xx.DB.QueryRow("select exists(select 1 from followers where actor = $1)", actorURL).Scan(&exists); err != nil {
			return false, err
		}
		if !exists {
			return true, nil // table full and this is a new follower
		}
	}
	return false, nil
}

// matchPostID recognizes the exact URL we publish for a tweet.
func matchPostID(rawURL string) *int {
	suffix, ok := strings.CutPrefix(rawURL, PostBase)
	if !ok {
		return nil
	}
	n, err := strconv.ParseInt(suffix, 10, 32)
	if err != nil || strconv.FormatInt(n, 10) != suffix {
		return nil
	}
	id := int(n)
	return &id
}

var profileJSON = []byte(`{"@context":["https://www.w3.org/ns/activitystreams","https://w3id.org/security/v1"],"type":"Person","id":"https://sive.rs/d","name":"Derek Sivers","url":"https://sive.rs","preferredUsername":"d","summary":"Author of <em>Useful Not True</em>, <em>How to Live</em>, <em>Hell Yeah Or No</em>, <em>Anything You Want</em>, and more. I’m a slow thinker, explorer, xenophile, and love a different point of view.","attachment":[{"type":"PropertyValue","name":"Website","value":"<a href=\"https://sive.rs/\" rel=\"me\">sive.rs</a>"},{"type":"PropertyValue","name":"What I’m doing now","value":"<a href=\"https://sive.rs/now\">sive.rs/now</a>"},{"type":"PropertyValue","name":"Location","value":"New Zealand"}],"inbox":"https://sive.rs/d/inbox","outbox":"https://sive.rs/d/outbox","followers":"https://sive.rs/d/followers","endpoints":{"sharedInbox":"https://sive.rs/d/inbox"},"icon":{"type":"Image","mediaType":"image/jpeg","url":"https://m.sive.rs/images/avatar.jpg"},"publicKey":{"id":"https://sive.rs/d#main-key","owner":"https://sive.rs/d","publicKeyPem":"-----BEGIN PUBLIC KEY-----\nMIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8AMIIBCgKCAQEAwGSYvTyaSY2fy0BvHRAV\n+7rbE5yGRLz0O9WoAIWZNDQmXBt8+XC7MEuVlYxprVOAGJOongQb9bmkMuT+mUwF\ncwvpiITRbiJkw7UEe0i9gVEe0TFhMLvgZDRNLweP1x5VzyMQOMe4AyoLiJP3i/aZ\nMISZJV0vn7+4hycXwU9WePVBg3qb/oVFEvxwN462CE0CNs8eta58tIBQUQYVKUFS\nYlQO1rCG6oW941osLlfnSeXvLl0h2kuWhUU0xjM5aiNqgTbwk0izX8A0BOqmpLrc\nYqVQ5jmJmj44XusOJefltdvvesOw81W3wtbfCFJqL/30QZohJzQGyf+a8Hrq/evb\npwIDAQAB\n-----END PUBLIC KEY-----"}}`)
