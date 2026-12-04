package main

// This file checks inbox signatures and identifies the signing actor. It uses
// the safe transport in activitypub_http.go to fetch keys and their owners,
// leaving activitypub.go to decide what to do with the authenticated activity.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/dunglas/httpsfv"
	vocab "github.com/go-ap/activitypub"
	"github.com/go-ap/auth"
)

const (
	inboxHost             = "sive.rs"
	inboxVerifyTimeout    = 8 * time.Second
	maxSignatureSkew      = 5 * time.Minute
	maxRFCSignatureLabels = 2
)

func verifyInbox(r *http.Request, body []byte) (vocab.Actor, error) {
	// go-ap/auth otherwise trusts forwarded headers for the host and scheme.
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
	if err != nil {
		return vocab.Actor{}, err
	}
	if len(keyIDs) == 0 {
		return vocab.Actor{}, fmt.Errorf("missing signature key ID")
	}
	origin := urlOrigin(keyIDs[0])
	for _, keyID := range keyIDs {
		if _, err := validateRemoteURL(keyID); err != nil {
			return vocab.Actor{}, err
		}
		if urlOrigin(keyID) != origin {
			return vocab.Actor{}, fmt.Errorf("signature key origin mismatch")
		}
	}

	// The RFC 9421 verifier reads Body to verify Content-Digest.
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.GetBody = nil

	ctx, cancel := context.WithTimeout(r.Context(), inboxVerifyTimeout)
	defer cancel()
	client := &verifyAPClient{hc: inboundHTTP, ctx: ctx, origin: origin}
	// The verifier's key loader stores the resolved actor, so don't share it.
	actor, err := auth.HTTPSignature(auth.WithClient(client)).Verify(r)
	if err != nil {
		return vocab.Actor{}, err
	}
	actorURL := actor.ID.String()
	if _, err := validateRemoteURL(actorURL); err != nil {
		return vocab.Actor{}, err
	}
	if actor.ID == vocab.PublicNS || urlOrigin(actorURL) != origin {
		return vocab.Actor{}, fmt.Errorf("signature actor origin mismatch")
	}
	return actor, nil
}

// go-ap/auth loads keys through Do and their owners through CtxLoadIRI.
// Pin both to the same origin and deadline, even when auth uses Background.
type verifyAPClient struct {
	hc     *http.Client
	ctx    context.Context
	origin string
}

func (c *verifyAPClient) Do(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil || c.origin == "" || urlOrigin(req.URL.String()) != c.origin {
		return nil, fmt.Errorf("key or owner URL outside signature key origin")
	}
	return c.hc.Do(req.Clone(c.ctx))
}

func (c *verifyAPClient) CtxLoadIRI(_ context.Context, iri vocab.IRI) (vocab.Item, error) {
	req, err := http.NewRequest(http.MethodGet, iri.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/activity+json")
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("load %s: status %d", iri, resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body) // safeRoundTripper caps the response.
	if err != nil {
		return nil, err
	}
	return vocab.UnmarshalJSON(body)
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
