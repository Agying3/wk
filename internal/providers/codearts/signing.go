// Huawei SDK signing adapted from HITZY2002/codearts2api (MIT).
package codearts

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

const signingAlgorithm = "SDK-HMAC-SHA256"

func sha256Hex(data []byte) string { value := sha256.Sum256(data); return hex.EncodeToString(value[:]) }

func signRequest(req *http.Request, body []byte, cred Credential, now time.Time) error {
	if cred.AccessKey == "" || cred.SecretKey == "" || cred.SecurityToken == "" {
		return localError(KindAuthExpired)
	}
	date := now.UTC().Format("20060102T150405Z")
	req.Header.Set("X-Sdk-Date", date)
	req.Header.Set("Host", req.URL.Host)
	req.Header.Set("X-Security-Token", cred.SecurityToken)
	payloadHash := sha256Hex(body)
	req.Header.Set("X-Sdk-Content-Sha256", payloadHash)
	req.Header.Del("Authorization")
	headers, names := canonicalHeaders(req.Header)
	canonical := strings.Join([]string{req.Method, canonicalURI(req.URL.Path), canonicalQuery(req.URL.Query()), headers, names, payloadHash}, "\n")
	stringToSign := signingAlgorithm + "\n" + date + "\n" + sha256Hex([]byte(canonical))
	signer := hmac.New(sha256.New, []byte(cred.SecretKey))
	_, _ = signer.Write([]byte(stringToSign))
	req.Header.Set("Authorization", signingAlgorithm+" Access="+cred.AccessKey+", SignedHeaders="+names+", Signature="+hex.EncodeToString(signer.Sum(nil)))
	return nil
}

func canonicalHeaders(header http.Header) (string, string) {
	values := make(map[string][]string, len(header))
	for key, items := range header {
		lower := strings.ToLower(key)
		if lower == "authorization" {
			continue
		}
		for _, value := range items {
			values[lower] = append(values[lower], strings.TrimSpace(value))
		}
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var result strings.Builder
	for _, key := range keys {
		result.WriteString(key + ":" + strings.Join(values[key], ",") + "\n")
	}
	return result.String(), strings.Join(keys, ";")
}

func canonicalURI(path string) string {
	segments := strings.Split(path, "/")
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}
	result := strings.Join(segments, "/")
	if !strings.HasSuffix(result, "/") {
		result += "/"
	}
	return result
}

func canonicalQuery(query url.Values) string {
	keys := make([]string, 0, len(query))
	for key := range query {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var fields []string
	for _, key := range keys {
		values := append([]string(nil), query[key]...)
		sort.Strings(values)
		for _, value := range values {
			fields = append(fields, url.QueryEscape(key)+"="+url.QueryEscape(value))
		}
	}
	return strings.Join(fields, "&")
}
