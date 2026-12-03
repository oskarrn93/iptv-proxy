package iptvproxy

import (
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"net/url"
	"strings"
)

// originParam carries, on a stream link whose upstream URI is on another host
// than the configured one (a CDN, a redirect target, a multi-host M3U), that
// scheme://host sealed so only this proxy can have written it.
const originParam = "proxy_origin"

// originSealer seals the origins of one feed's off-host links. The key comes
// from the feed's config rather than being random, since IPTV apps keep
// playlists across restarts of this proxy.
type originSealer struct {
	aead     cipher.AEAD
	nonceKey []byte
}

func newOriginSealer(cfg FeedConfig) originSealer {
	derive := func(purpose string) []byte {
		mac := hmac.New(sha256.New, []byte(cfg.UpstreamURL+"\x00"+cfg.Password))
		mac.Write([]byte(purpose + "\x00" + cfg.Name))
		return mac.Sum(nil)
	}
	return originSealer{aead: newAEAD(derive("origin key")), nonceKey: derive("origin nonce")}
}

// seal binds u's origin to its path, so a client can't point another link at
// that host. The nonce is derived from both, which keeps a link identical
// across playlist refreshes and only ever repeats for identical input.
func (s originSealer) seal(u *url.URL) string {
	origin := []byte(u.Scheme + "://" + u.Host)
	path := []byte(strings.Trim(u.Path, "/"))
	mac := hmac.New(sha256.New, s.nonceKey)
	mac.Write(origin)
	mac.Write([]byte{0})
	mac.Write(path)
	nonce := mac.Sum(nil)[:s.aead.NonceSize()]
	return base64.RawURLEncoding.EncodeToString(s.aead.Seal(nonce, nonce, origin, path))
}

// open returns the origin sealed for path.
func (s originSealer) open(sealed, path string) (*url.URL, bool) {
	data, err := base64.RawURLEncoding.DecodeString(sealed)
	if err != nil || len(data) < s.aead.NonceSize() {
		return nil, false
	}
	nonce, ciphertext := data[:s.aead.NonceSize()], data[s.aead.NonceSize():]
	plain, err := s.aead.Open(nil, nonce, ciphertext, []byte(strings.Trim(path, "/")))
	if err != nil {
		return nil, false
	}
	u, err := url.Parse(string(plain))
	if err != nil {
		return nil, false
	}
	return u, true
}

// cutOriginParam removes originParam from rawQuery, leaving the rest exactly
// as spelled.
func cutOriginParam(rawQuery string) (rest, sealed string) {
	if !strings.Contains(rawQuery, originParam+"=") {
		return rawQuery, ""
	}
	var kept []string
	for pair := range strings.SplitSeq(rawQuery, "&") {
		if value, ok := strings.CutPrefix(pair, originParam+"="); ok {
			sealed = value
			continue
		}
		kept = append(kept, pair)
	}
	return strings.Join(kept, "&"), sealed
}
