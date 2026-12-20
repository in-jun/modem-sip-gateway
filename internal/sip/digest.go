package sip

import (
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Digest access authentication (RFC 7616, with the RFC 2617 forms SIP still
// uses): algorithms MD5 and SHA-256, qop "auth" or none.

var digestHashes = map[string]func() hash.Hash{
	"MD5":     md5.New,
	"SHA-256": sha256.New,
}

func digestHex(newHash func() hash.Hash, s string) string {
	h := newHash()
	h.Write([]byte(s))
	return hex.EncodeToString(h.Sum(nil))
}

// authParams parses the comma-separated name=value list that follows the
// scheme in a challenge or in credentials.
func authParams(s string) map[string]string {
	out := map[string]string{}
	for _, part := range splitList(s) {
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		out[strings.ToLower(strings.TrimSpace(k))] = unquote(strings.TrimSpace(v))
	}
	return out
}

func cutScheme(s string) (params string, ok bool) {
	scheme, rest, _ := strings.Cut(strings.TrimSpace(s), " ")
	return rest, strings.EqualFold(scheme, "Digest")
}

// Challenge is a digest challenge from a WWW-Authenticate or
// Proxy-Authenticate header.
type Challenge struct {
	Realm, Nonce, Opaque string
	Algorithm            string // "MD5" or "SHA-256"
	QOP                  bool   // the server offers qop "auth"
	Stale                bool
}

// ParseChallenge parses one challenge. It fails for schemes, algorithms and
// qop values that are not supported.
func ParseChallenge(s string) (Challenge, error) {
	rest, ok := cutScheme(s)
	if !ok {
		return Challenge{}, errors.New("sip: challenge is not Digest")
	}
	p := authParams(rest)
	c := Challenge{Realm: p["realm"], Nonce: p["nonce"], Opaque: p["opaque"],
		Algorithm: strings.ToUpper(p["algorithm"]), Stale: strings.EqualFold(p["stale"], "true")}
	if c.Algorithm == "" {
		c.Algorithm = "MD5"
	}
	if digestHashes[c.Algorithm] == nil {
		return c, fmt.Errorf("sip: unsupported digest algorithm %q", p["algorithm"])
	}
	if c.Nonce == "" {
		return c, errors.New("sip: challenge without nonce")
	}
	if q, ok := p["qop"]; ok {
		for _, v := range strings.Split(q, ",") {
			if strings.EqualFold(strings.TrimSpace(v), "auth") {
				c.QOP = true
			}
		}
		if !c.QOP {
			return c, fmt.Errorf("sip: unsupported qop %q", q)
		}
	}
	return c, nil
}

// PickChallenge returns the strongest supported challenge of the header
// values (RFC 7616 section 3.7).
func PickChallenge(values []string) (Challenge, error) {
	var best Challenge
	err := errors.New("sip: no challenge")
	for _, v := range values {
		c, e := ParseChallenge(v)
		if e != nil {
			if best.Nonce == "" {
				err = e
			}
			continue
		}
		if best.Nonce == "" || (c.Algorithm == "SHA-256" && best.Algorithm != "SHA-256") {
			best = c
		}
	}
	if best.Nonce == "" {
		return best, err
	}
	return best, nil
}

func quote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

func (c Challenge) response(username, password, method, uri, nc, cnonce string) string {
	h := digestHashes[c.Algorithm]
	ha1 := digestHex(h, username+":"+c.Realm+":"+password)
	ha2 := digestHex(h, method+":"+uri)
	if c.QOP {
		return digestHex(h, ha1+":"+c.Nonce+":"+nc+":"+cnonce+":auth:"+ha2)
	}
	return digestHex(h, ha1+":"+c.Nonce+":"+ha2)
}

// Authorize returns the value of the Authorization or Proxy-Authorization
// header that answers the challenge. count is the number of requests sent
// with this nonce, starting at 1.
func (c Challenge) Authorize(username, password, method, uri string, count int, cnonce string) string {
	nc := fmt.Sprintf("%08x", count)
	var b strings.Builder
	fmt.Fprintf(&b, "Digest username=%s, realm=%s, nonce=%s, uri=%s, response=\"%s\", algorithm=%s",
		quote(username), quote(c.Realm), quote(c.Nonce), quote(uri),
		c.response(username, password, method, uri, nc, cnonce), c.Algorithm)
	if c.QOP {
		fmt.Fprintf(&b, ", qop=auth, nc=%s, cnonce=%s", nc, quote(cnonce))
	}
	if c.Opaque != "" {
		fmt.Fprintf(&b, ", opaque=%s", quote(c.Opaque))
	}
	return b.String()
}

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b) // never fails
	return hex.EncodeToString(b)
}

// Authenticator challenges and verifies incoming requests for one user.
type Authenticator struct {
	Realm, Username, Password string

	secret []byte
	now    func() time.Time

	mu   sync.Mutex
	used map[string]uint64 // by nonce, the highest nonce count that was accepted
}

const nonceLifetime = 5 * time.Minute

// NewAuthenticator returns an authenticator with a fresh nonce secret.
func NewAuthenticator(realm, username, password string) *Authenticator {
	secret := make([]byte, 32)
	rand.Read(secret)
	return &Authenticator{Realm: realm, Username: username, Password: password, secret: secret, now: time.Now, used: map[string]uint64{}}
}

// A nonce is its creation time and a keyed hash of it, so that no state is
// kept per challenge.
// nonce returns the nonce made at t with the given random part: no two
// challenges share one, so that each can count its own uses.
func (a *Authenticator) nonce(t time.Time, random string) string {
	head := strconv.FormatInt(t.Unix(), 16) + "." + random
	mac := hmac.New(sha256.New, a.secret)
	mac.Write([]byte(head))
	return head + "." + hex.EncodeToString(mac.Sum(nil)[:16])
}

// checkNonce reports whether the nonce was issued by a and, if so, whether
// it is still within its lifetime.
func (a *Authenticator) checkNonce(nonce string) (issued, fresh bool) {
	f := strings.Split(nonce, ".")
	if len(f) != 3 {
		return false, false
	}
	sec, err := strconv.ParseInt(f[0], 16, 64)
	if err != nil {
		return false, false
	}
	t := time.Unix(sec, 0)
	if subtle.ConstantTimeCompare([]byte(a.nonce(t, f[1])), []byte(nonce)) != 1 {
		return false, false
	}
	age := a.now().Sub(t)
	return true, age >= 0 && age <= nonceLifetime
}

// use records that a response with the nonce and the count was taken, and
// tells whether it is the first such.
func (a *Authenticator) use(nonce string, count uint64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for old := range a.used {
		if _, fresh := a.checkNonce(old); !fresh {
			delete(a.used, old)
		}
	}
	if count <= a.used[nonce] {
		return false
	}
	a.used[nonce] = count
	return true
}

// Challenges returns the values of the WWW-Authenticate headers to send,
// strongest algorithm first.
func (a *Authenticator) Challenges(stale bool) []string {
	nonce := a.nonce(a.now(), randomHex(8))
	var out []string
	for _, alg := range []string{"SHA-256", "MD5"} {
		v := fmt.Sprintf("Digest realm=%s, nonce=%s, algorithm=%s, qop=\"auth\"", quote(a.Realm), quote(nonce), alg)
		if stale {
			v += ", stale=true"
		}
		out = append(out, v)
	}
	return out
}

// Verify checks the Authorization header values of a request with the
// given method and request URI. A response is taken once: its nonce count
// must be above the last one taken with its nonce (RFC 7616 section 3.4).
// stale is true when the credentials are right but the nonce has expired.
func (a *Authenticator) Verify(values []string, method, uri string) (ok, stale bool) {
	for _, v := range values {
		rest, isDigest := cutScheme(v)
		if !isDigest {
			continue
		}
		p := authParams(rest)
		alg := strings.ToUpper(p["algorithm"])
		if alg == "" {
			alg = "MD5"
		}
		if digestHashes[alg] == nil || p["username"] != a.Username || p["realm"] != a.Realm {
			continue
		}
		count, err := strconv.ParseUint(p["nc"], 16, 32)
		if p["qop"] != "auth" || err != nil || p["uri"] != uri {
			continue
		}
		c := Challenge{Realm: a.Realm, Nonce: p["nonce"], Algorithm: alg, QOP: true}
		want := c.response(a.Username, a.Password, method, p["uri"], p["nc"], p["cnonce"])
		if subtle.ConstantTimeCompare([]byte(want), []byte(strings.ToLower(p["response"]))) != 1 {
			continue
		}
		issued, fresh := a.checkNonce(p["nonce"])
		if !issued {
			continue
		}
		if !fresh {
			return false, true
		}
		return a.use(p["nonce"], count), false
	}
	return false, false
}
