// P-256 DPoP and PKCE protocol adapted from codearts2api, MIT.
package codearts

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"time"
)

func randomHex(size int) (string, error) {
	value := make([]byte, size)
	if _, err := rand.Read(value); err != nil {
		return "", localError(KindProtocol)
	}
	return hex.EncodeToString(value), nil
}

func newDPoPKey() (PrivateJWK, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return PrivateJWK{}, localError(KindProtocol)
	}
	enc := func(n *big.Int) string { return base64.RawURLEncoding.EncodeToString(n.FillBytes(make([]byte, 32))) }
	return PrivateJWK{Kty: "EC", Crv: "P-256", X: enc(key.X), Y: enc(key.Y), D: enc(key.D)}, nil
}

func privateKey(jwk PrivateJWK) (*ecdsa.PrivateKey, error) {
	if jwk.Kty != "EC" || jwk.Crv != "P-256" {
		return nil, localError(KindDPoPBinding)
	}
	decode := func(value string) (*big.Int, bool) {
		data, err := base64.RawURLEncoding.DecodeString(value)
		if err != nil || len(data) != 32 {
			return nil, false
		}
		return new(big.Int).SetBytes(data), true
	}
	x, okX := decode(jwk.X)
	y, okY := decode(jwk.Y)
	d, okD := decode(jwk.D)
	curve := elliptic.P256()
	if !okX || !okY || !okD || d.Sign() <= 0 || d.Cmp(curve.Params().N) >= 0 || !curve.IsOnCurve(x, y) {
		return nil, localError(KindDPoPBinding)
	}
	checkX, checkY := curve.ScalarBaseMult(d.Bytes())
	if checkX.Cmp(x) != 0 || checkY.Cmp(y) != 0 {
		return nil, localError(KindDPoPBinding)
	}
	return &ecdsa.PrivateKey{PublicKey: ecdsa.PublicKey{Curve: curve, X: x, Y: y}, D: d}, nil
}

func dpopProof(jwk PrivateJWK, method, endpoint string, now time.Time) (string, error) {
	key, err := privateKey(jwk)
	if err != nil {
		return "", err
	}
	jti, err := randomHex(16)
	if err != nil {
		return "", err
	}
	header, _ := json.Marshal(map[string]any{
		"alg": "ES256", "typ": "dpop+jwt",
		"jwk": map[string]string{"kty": jwk.Kty, "crv": jwk.Crv, "x": jwk.X, "y": jwk.Y},
	})
	payload, _ := json.Marshal(map[string]any{"htm": method, "htu": endpoint, "iat": now.Unix(), "jti": jti})
	enc := base64.RawURLEncoding.EncodeToString
	signing := enc(header) + "." + enc(payload)
	digest := sha256.Sum256([]byte(signing))
	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		return "", localError(KindProtocol)
	}
	// Low-S makes the serialized proof canonical without changing its key.
	half := new(big.Int).Rsh(new(big.Int).Set(key.Params().N), 1)
	if s.Cmp(half) > 0 {
		s.Sub(key.Params().N, s)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return signing + "." + enc(sig), nil
}
