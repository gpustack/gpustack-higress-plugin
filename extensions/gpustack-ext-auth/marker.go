package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
	"time"
)

// The marker is an HS256 JWT carrying the caller's identity across an Envoy
// internal redirect. It exists because ai-proxy replaces `Authorization` with
// the provider credential before the request goes upstream: on the fallback
// pass the client's key is simply gone, so no credential-based check can
// succeed and the marker is the only surviving statement of who is calling.
//
// It is a bearer credential, so it is deliberately narrow: bound to one model,
// valid for five minutes, and never returned to a client -- it rides the
// upstream request, not the response.
//
// Riding the upstream request does mean the model backend receives it, and for
// a route pointing at a third-party provider that is off-premises. This is
// accepted rather than solved, because it cannot be solved here: the fallback
// pass is an internal redirect that replays the request *as ai-proxy left it*,
// so a marker stripped before the upstream call is a marker the fallback pass
// does not have either. Removing it would trade an outbound bearer for a
// fallback that no longer works without a live server.
//
// What the holder of a leaked one can do is bounded by the same three
// properties: act as that caller, against that one model, on this gateway, for
// at most five minutes. It carries no key material, so the API key behind it
// stays secret, and the server does not accept it -- the server signs its own
// with a different key. Revocation reaches it too: the identity a marker names
// is re-checked against `keys` / `refs` before use, so deleting the key
// invalidates every marker naming it, in flight or not.

// jwtHeaderB64 is the encoded `{"alg":"HS256","typ":"JWT"}`, precomputed
// because it never varies.
//
// Verification requires this exact prefix rather than decoding the header and
// reading `alg`. Dispatching on a token's own algorithm claim is how `alg:none`
// forgeries get in, and here that would hand an attacker the one credential
// that bypasses tier 1 on the fallback pass.
const jwtHeaderB64 = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9"

// markerTTL matches the server's hard-coded five minutes. Not configurable, on
// purpose: the only thing raising it buys is a longer replay window on a bearer
// credential, and a redirect follows its original request within milliseconds.
//
// A redirect that arrives later than this is refused rather than served, and
// that is the intent, not an oversight (gpustack/gpustack#7177). A fallback
// triggered by Envoy's own timeout -- stream idle, request timeout -- lands
// here only after the upstream has held the request for at least that long;
// Envoy resets the upstream stream as it redirects, so the work is already
// spent, and re-running the same inference on the fallback would spend it a
// second time for a client that has usually timed out as well. The marker's
// expiry is what stops that, so it is kept short and the refusal is made
// explicit upstream -- see onHttpRequestHeaders.
const markerTTL = 5 * time.Minute

// Normalized identity prefixes, as used by the marker's `id` claim and by the
// verification cache. The prefix says which table answers a lookup: `keys` for
// ak, `refs` for ref.
const (
	identityPrefixAccessKey = "ak:"
	identityPrefixRef       = "ref:"

	// identityAnonymousID names a caller that presented no credential at all.
	// Unprefixed because it has no payload: it is a whole identity, not a
	// reference to one. Honouring it is confined to public routes -- see
	// resolveFromMarker.
	identityAnonymousID = "anon"
)

// markerClaims is the payload's `data` object.
//
// `id` is what makes a plugin-minted marker useful to the plugin: the server's
// own marker carries only a consumer, which is enough for the server to answer
// with but not enough for the gateway to re-assert an identity. There is no
// `token` claim -- the server's has one holding the upstream credential, which
// ai-proxy now holds statically, and which this plugin must never possess.
type markerClaims struct {
	ID       string `json:"id"`
	Consumer string `json:"consumer"`
	Model    string `json:"model"`
	// Conn identifies the downstream connection the marker was minted on, as
	// `<ip>:<port>`. It is what tells the pass this marker exists for from a
	// replay: an internal redirect runs on the very same client connection,
	// while anyone else presenting the marker necessarily has their own. See
	// resolveFromMarker.
	Conn string `json:"conn"`
}

type markerPayload struct {
	Data markerClaims `json:"data"`
	Exp  int64        `json:"exp"`
}

// signMarker produces `<header>.<payload>.<signature>`, base64url without
// padding, byte-compatible with what PyJWT emits for the same claims.
func signMarker(key []byte, claims markerClaims, expiresAt time.Time) (string, error) {
	payload, err := json.Marshal(markerPayload{Data: claims, Exp: expiresAt.Unix()})
	if err != nil {
		return "", err
	}
	signingInput := jwtHeaderB64 + "." + base64.RawURLEncoding.EncodeToString(payload)
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(markerSignature(key, signingInput)), nil
}

// verifyMarker checks a marker and returns its claims.
//
// The signature is computed over the received substring, never over a
// re-serialised payload: Go and Python order and space JSON differently, so
// re-encoding before hashing would reject every token the server ever signed.
// The signature is also checked before the payload is parsed, so malformed
// claims cannot be reached without the key.
func verifyMarker(key []byte, token string, now time.Time) (markerClaims, bool) {
	payload, ok := decodeSignedMarker(key, token, now)
	if !ok {
		return markerClaims{}, false
	}
	if payload.Expired {
		return markerClaims{}, false
	}
	return payload.Data, true
}

// signedMarker is a marker whose signature this plugin verified: whatever it
// says, this plugin said it. Expired reports that it is past its `exp`.
type signedMarker struct {
	Data    markerClaims
	Expired bool
}

// decodeSignedMarker verifies the signature and parses the payload, stopping
// short of the expiry check so the caller can tell an expired marker of ours
// apart from a token that is not ours at all.
//
// That distinction is load-bearing on a redirect pass. A marker this plugin
// signed and that has expired can never be honoured by anyone: the server
// signs with a different key and never sees this token as valid. The server's
// own marker, which this plugin cannot verify, fails the signature here and
// must still be forwarded -- the server may well accept it.
func decodeSignedMarker(key []byte, token string, now time.Time) (signedMarker, bool) {
	lastDot := strings.LastIndexByte(token, '.')
	if lastDot < 0 {
		return signedMarker{}, false
	}
	signingInput, signatureB64 := token[:lastDot], token[lastDot+1:]
	if !strings.HasPrefix(signingInput, jwtHeaderB64+".") {
		return signedMarker{}, false
	}
	signature, err := base64.RawURLEncoding.DecodeString(signatureB64)
	if err != nil {
		return signedMarker{}, false
	}
	if !hmac.Equal(signature, markerSignature(key, signingInput)) {
		return signedMarker{}, false
	}

	payloadJSON, err := base64.RawURLEncoding.DecodeString(signingInput[len(jwtHeaderB64)+1:])
	if err != nil {
		return signedMarker{}, false
	}
	var payload markerPayload
	if err := json.Unmarshal(payloadJSON, &payload); err != nil {
		return signedMarker{}, false
	}
	// A missing exp is treated as expired rather than as "never expires": an
	// unbounded marker is an unbounded bearer credential.
	return signedMarker{Data: payload.Data, Expired: payload.Exp == 0 || now.Unix() >= payload.Exp}, true
}

func markerSignature(key []byte, signingInput string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(signingInput))
	return mac.Sum(nil)
}

// splitNormalizedID takes an `id` claim apart into whichever half it holds.
// Exactly one of the two is non-empty on success.
func splitNormalizedID(id string) (accessKey, ref string, ok bool) {
	switch {
	case strings.HasPrefix(id, identityPrefixAccessKey):
		accessKey = strings.TrimPrefix(id, identityPrefixAccessKey)
		return accessKey, "", accessKey != ""
	case strings.HasPrefix(id, identityPrefixRef):
		ref = strings.TrimPrefix(id, identityPrefixRef)
		return "", ref, ref != ""
	}
	return "", "", false
}
