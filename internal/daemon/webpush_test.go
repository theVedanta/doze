package daemon

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func mustB64(t *testing.T, s string) []byte {
	t.Helper()
	b, err := decodeB64(strings.Join(strings.Fields(s), ""))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// RFC 8291 Section 5 / Appendix A.
const (
	rfcPlain   = "V2hlbiBJIGdyb3cgdXAsIEkgd2FudCB0byBiZSBhIHdhdGVybWVsb24"
	rfcASPriv  = "yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw"
	rfcASPub   = "BP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A8"
	rfcUAPub   = "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"
	rfcUAPriv  = "q1dXpw3UpT5VOmu_cf_v6ih07Aems3njxI-JWgLcM94"
	rfcSalt    = "DGv6ra1nlYgDCS1FRnbzlw"
	rfcAuth    = "BTBZMqHH6r4Tts7J_aSIgg"
	rfcMessage = `DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27ml
	mlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPT
	pK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN`
)

func TestEncryptPayloadRFC8291(t *testing.T) {
	asPriv, err := ecdh.P256().NewPrivateKey(mustB64(t, rfcASPriv))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(asPriv.PublicKey().Bytes(), mustB64(t, rfcASPub)) {
		t.Fatal("as_public mismatch")
	}
	got, err := encryptPayload(mustB64(t, rfcPlain), mustB64(t, rfcUAPub), mustB64(t, rfcAuth), asPriv, mustB64(t, rfcSalt))
	if err != nil {
		t.Fatal(err)
	}
	if want := mustB64(t, rfcMessage); !bytes.Equal(got, want) {
		t.Fatalf("ciphertext mismatch\n got %s\nwant %s", b64u.EncodeToString(got), b64u.EncodeToString(want))
	}
	// and the user agent side decrypts it
	plain, err := decryptPayload(t, got, mustB64(t, rfcUAPriv), mustB64(t, rfcAuth))
	if err != nil {
		t.Fatal(err)
	}
	if string(plain) != "When I grow up, I want to be a watermelon" {
		t.Fatalf("plaintext %q", plain)
	}
}

// decryptPayload is the receiving side of RFC 8291 (what the browser does).
func decryptPayload(t *testing.T, msg, uaPrivRaw, auth []byte) ([]byte, error) {
	t.Helper()
	salt, rs, idlen := msg[:16], binary.BigEndian.Uint32(msg[16:20]), int(msg[20])
	if rs != pushRecordSize {
		t.Fatalf("rs %d", rs)
	}
	asPublic := msg[21 : 21+idlen]
	ct := msg[21+idlen:]
	uaPriv, err := ecdh.P256().NewPrivateKey(uaPrivRaw)
	if err != nil {
		return nil, err
	}
	asPub, err := ecdh.P256().NewPublicKey(asPublic)
	if err != nil {
		return nil, err
	}
	secret, err := uaPriv.ECDH(asPub)
	if err != nil {
		return nil, err
	}
	info := append(append([]byte("WebPush: info\x00"), uaPriv.PublicKey().Bytes()...), asPublic...)
	ikm, _ := hkdf.Key(sha256.New, secret, auth, string(info), 32)
	prk, _ := hkdf.Extract(sha256.New, ikm, salt)
	cek, _ := hkdf.Expand(sha256.New, prk, "Content-Encoding: aes128gcm\x00", 16)
	nonce, _ := hkdf.Expand(sha256.New, prk, "Content-Encoding: nonce\x00", 12)
	blk, _ := aes.NewCipher(cek)
	gcm, _ := cipher.NewGCM(blk)
	p, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return nil, err
	}
	if len(p) == 0 || p[len(p)-1] != 0x02 {
		t.Fatalf("missing padding delimiter")
	}
	return p[:len(p)-1], nil
}

func TestVAPIDPersistAndJWT(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vapid.pem")
	k1, err := loadOrCreateVAPID(path)
	if err != nil {
		t.Fatal(err)
	}
	k2, err := loadOrCreateVAPID(path)
	if err != nil {
		t.Fatal(err)
	}
	if k1.PublicB64() != k2.PublicB64() || len(k1.pub) != 65 {
		t.Fatal("key not persisted")
	}
	tok, err := k1.jwt("https://push.example.net", "mailto:a@b.c", time.Unix(2e9, 0))
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("jwt %q", tok)
	}
	var cl map[string]any
	_ = json.Unmarshal(mustB64(t, parts[1]), &cl)
	if cl["aud"] != "https://push.example.net" || cl["sub"] != "mailto:a@b.c" || cl["exp"] != float64(2e9) {
		t.Fatalf("claims %v", cl)
	}
	sig := mustB64(t, parts[2])
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	r, s := new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])
	if !ecdsa.Verify(&k2.priv.PublicKey, sum[:], r, s) {
		t.Fatal("bad signature")
	}
}

func testSub(t *testing.T, endpoint string) (pushSub, *ecdh.PrivateKey, []byte) {
	t.Helper()
	ua, _ := ecdh.P256().GenerateKey(rand.Reader)
	auth := make([]byte, 16)
	_, _ = rand.Read(auth)
	var s pushSub
	s.Endpoint = endpoint
	s.Keys.P256dh = b64u.EncodeToString(ua.PublicKey().Bytes())
	s.Keys.Auth = b64u.EncodeToString(auth)
	return s, ua, auth
}

func TestWebPushRequest(t *testing.T) {
	k, err := loadOrCreateVAPID(filepath.Join(t.TempDir(), "v.pem"))
	if err != nil {
		t.Fatal(err)
	}
	var got *http.Request
	var body []byte
	status := 201
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		body, _ = io.ReadAll(r.Body)
		w.WriteHeader(status)
	}))
	defer srv.Close()
	sub, ua, auth := testSub(t, srv.URL+"/push/abc")
	if err := webPush(context.Background(), srv.Client(), k, sub, []byte(`{"title":"hi"}`), "mailto:x@y.z", "high"); err != nil {
		t.Fatal(err)
	}
	if got.Header.Get("Content-Encoding") != "aes128gcm" || got.Header.Get("Urgency") != "high" || got.Header.Get("TTL") == "" {
		t.Fatalf("headers %v", got.Header)
	}
	if a := got.Header.Get("Authorization"); !strings.HasPrefix(a, "vapid t=") || !strings.HasSuffix(a, ", k="+k.PublicB64()) {
		t.Fatalf("authorization %q", a)
	}
	plain, err := decryptPayload(t, body, ua.Bytes(), auth)
	if err != nil || string(plain) != `{"title":"hi"}` {
		t.Fatalf("decrypt %q %v", plain, err)
	}
	status = 410
	if err := webPush(context.Background(), srv.Client(), k, sub, []byte(`{}`), "mailto:x@y.z", ""); err != errPushGone {
		t.Fatalf("410: %v", err)
	}
}

func TestPushSubValidate(t *testing.T) {
	good, _, _ := testSub(t, "https://web.push.apple.com/QGxyz")
	if err := good.validate(); err != nil {
		t.Fatal(err)
	}
	for _, ep := range []string{"http://web.push.apple.com/x", "https://10.0.0.1/x", "https://localhost/x", "https://[::1]/x", "nope"} {
		s := good
		s.Endpoint = ep
		if s.validate() == nil {
			t.Errorf("%s accepted", ep)
		}
	}
	bad := good
	bad.Keys.Auth = "AAAA"
	if bad.validate() == nil {
		t.Error("short auth accepted")
	}
}
