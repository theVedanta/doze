package daemon

// Web Push (RFC 8030) with VAPID (RFC 8292) and aes128gcm payload encryption (RFC 8291),
// standard library only. The board's phone page subscribes through the browser's push
// service; the daemon encrypts each notification for that subscription and POSTs it there.

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var b64u = base64.RawURLEncoding

// decodeB64 accepts base64url or std base64, padded or not (browsers emit unpadded base64url).
func decodeB64(s string) ([]byte, error) {
	s = strings.TrimRight(strings.TrimSpace(s), "=")
	s = strings.NewReplacer("+", "-", "/", "_").Replace(s)
	return b64u.DecodeString(s)
}

// pushRecordSize is the aes128gcm record size; one record holds the whole message.
const pushRecordSize = 4096

// encryptPayload encrypts plain for a subscription (RFC 8291 §3.4) with the given
// ephemeral server key and salt. It returns the aes128gcm body: header || ciphertext.
func encryptPayload(plain, uaPublic, authSecret []byte, asPriv *ecdh.PrivateKey, salt []byte) ([]byte, error) {
	if len(authSecret) != 16 {
		return nil, fmt.Errorf("auth secret must be 16 bytes, got %d", len(authSecret))
	}
	if len(salt) != 16 {
		return nil, errors.New("salt must be 16 bytes")
	}
	// header (86) + plaintext + delimiter (1) + tag (16) must fit one record
	if len(plain)+1+16 > pushRecordSize-86 {
		return nil, fmt.Errorf("payload too large (%d bytes)", len(plain))
	}
	uaPub, err := ecdh.P256().NewPublicKey(uaPublic)
	if err != nil {
		return nil, fmt.Errorf("p256dh: %w", err)
	}
	ecdhSecret, err := asPriv.ECDH(uaPub)
	if err != nil {
		return nil, err
	}
	asPublic := asPriv.PublicKey().Bytes()
	keyInfo := append(append([]byte("WebPush: info\x00"), uaPublic...), asPublic...)
	ikm, err := hkdf.Key(sha256.New, ecdhSecret, authSecret, string(keyInfo), 32)
	if err != nil {
		return nil, err
	}
	prk, err := hkdf.Extract(sha256.New, ikm, salt)
	if err != nil {
		return nil, err
	}
	cek, err := hkdf.Expand(sha256.New, prk, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, err
	}
	nonce, err := hkdf.Expand(sha256.New, prk, "Content-Encoding: nonce\x00", 12)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	var hdr bytes.Buffer
	hdr.Write(salt)
	_ = binary.Write(&hdr, binary.BigEndian, uint32(pushRecordSize))
	hdr.WriteByte(byte(len(asPublic)))
	hdr.Write(asPublic)
	rec := append(append([]byte{}, plain...), 0x02) // last-record padding delimiter
	return gcm.Seal(hdr.Bytes(), nonce, rec, nil), nil
}

// vapidKey is the daemon's application server identity, persisted in <data>/vapid.pem.
type vapidKey struct {
	priv *ecdsa.PrivateKey
	pub  []byte // uncompressed P-256 point, the browser's applicationServerKey
}

// loadOrCreateVAPID reads the VAPID key from path, generating and saving one when missing.
func loadOrCreateVAPID(path string) (*vapidKey, error) {
	if b, err := os.ReadFile(path); err == nil {
		blk, _ := pem.Decode(b)
		if blk == nil {
			return nil, fmt.Errorf("%s: no PEM block", path)
		}
		k, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		ek, ok := k.(*ecdsa.PrivateKey)
		if !ok || ek.Curve != elliptic.P256() {
			return nil, fmt.Errorf("%s: not a P-256 key", path)
		}
		return newVAPID(ek)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	ek, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(ek)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp, path); err != nil {
		return nil, err
	}
	return newVAPID(ek)
}

func newVAPID(ek *ecdsa.PrivateKey) (*vapidKey, error) {
	pk, err := ek.PublicKey.ECDH()
	if err != nil {
		return nil, err
	}
	return &vapidKey{priv: ek, pub: pk.Bytes()}, nil
}

// PublicB64 is the applicationServerKey the page passes to pushManager.subscribe.
func (k *vapidKey) PublicB64() string { return b64u.EncodeToString(k.pub) }

// jwt signs a VAPID token (ES256) for the push service at aud.
func (k *vapidKey) jwt(aud, sub string, exp time.Time) (string, error) {
	h := b64u.EncodeToString([]byte(`{"typ":"JWT","alg":"ES256"}`))
	cl, _ := json.Marshal(map[string]any{"aud": aud, "exp": exp.Unix(), "sub": sub})
	in := h + "." + b64u.EncodeToString(cl)
	sum := sha256.Sum256([]byte(in))
	r, s, err := ecdsa.Sign(rand.Reader, k.priv, sum[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return in + "." + b64u.EncodeToString(sig), nil
}

// pushSub is one browser subscription (PushSubscription.toJSON()).
type pushSub struct {
	Endpoint string `json:"endpoint"`
	Keys     struct {
		P256dh string `json:"p256dh"`
		Auth   string `json:"auth"`
	} `json:"keys"`
}

// validate checks the endpoint is an https URL on a named host and the keys decode to
// the sizes RFC 8291 requires.
func (s pushSub) validate() error {
	u, err := url.Parse(s.Endpoint)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return errors.New("endpoint must be an https URL")
	}
	if h := u.Hostname(); !strings.Contains(h, ".") || strings.Trim(h, "0123456789.") == "" || strings.Contains(h, ":") {
		return errors.New("endpoint must be a push service host name")
	}
	p, err := decodeB64(s.Keys.P256dh)
	if err != nil || len(p) != 65 {
		return errors.New("keys.p256dh must be a 65-byte P-256 point")
	}
	if _, err := ecdh.P256().NewPublicKey(p); err != nil {
		return errors.New("keys.p256dh is not a valid P-256 point")
	}
	if a, err := decodeB64(s.Keys.Auth); err != nil || len(a) != 16 {
		return errors.New("keys.auth must be 16 bytes")
	}
	return nil
}

// pushPayload is what the service worker receives (sw.js).
type pushPayload struct {
	Title string `json:"title"`
	Body  string `json:"body,omitempty"`
	URL   string `json:"url,omitempty"`
	Tag   string `json:"tag,omitempty"`
}

// errPushGone means the push service no longer knows the subscription (404/410).
var errPushGone = errors.New("subscription expired")

// webPush encrypts payload for sub and POSTs it to the push service.
func webPush(ctx context.Context, hc *http.Client, k *vapidKey, sub pushSub, payload []byte, contact, urgency string) error {
	ua, err := decodeB64(sub.Keys.P256dh)
	if err != nil {
		return err
	}
	auth, err := decodeB64(sub.Keys.Auth)
	if err != nil {
		return err
	}
	eph, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return err
	}
	body, err := encryptPayload(payload, ua, auth, eph, salt)
	if err != nil {
		return err
	}
	u, err := url.Parse(sub.Endpoint)
	if err != nil {
		return err
	}
	tok, err := k.jwt(u.Scheme+"://"+u.Host, contact, time.Now().Add(12*time.Hour))
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", sub.Endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("TTL", "86400")
	if urgency == "" {
		urgency = "normal"
	}
	req.Header.Set("Urgency", urgency)
	req.Header.Set("Authorization", "vapid t="+tok+", k="+k.PublicB64())
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	switch {
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		return errPushGone
	case resp.StatusCode >= 300:
		return fmt.Errorf("push service %s: %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	return nil
}
