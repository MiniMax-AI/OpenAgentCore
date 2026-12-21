package store

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// WorkTokenClaims identifies an authenticated in-sandbox Worker bound to (session_id, generation).
type WorkTokenClaims struct {
	SessionID  string `json:"sid"`
	Generation int64  `json:"gen"`
	ExpMs      int64  `json:"exp"`
	IdleMs     int64  `json:"idle,omitempty"`
}

// WorkID formats the canonical work_<generation>_<session_id> identifier.
func WorkID(sessionID string, generation int64) string {
	return fmt.Sprintf("work_%d_%s", generation, sessionID)
}

// ParseWorkID parses work_<generation>_<session_id>.
func ParseWorkID(workID string) (sessionID string, generation int64, ok bool) {
	if !strings.HasPrefix(workID, "work_") {
		return "", 0, false
	}
	rest := strings.TrimPrefix(workID, "work_")
	us := strings.IndexByte(rest, '_')
	if us <= 0 || us+1 >= len(rest) {
		return "", 0, false
	}
	gen, err := strconv.ParseInt(rest[:us], 10, 64)
	if err != nil || gen < 1 {
		return "", 0, false
	}
	return rest[us+1:], gen, true
}

// SignWorkToken signs an HMAC-SHA256 bearer token scoped to (session_id, generation).
func SignWorkToken(secret []byte, sessionID string, generation int64, ttl time.Duration) (string, error) {
	return signWorkToken(secret, sessionID, generation, ttl, 0)
}

func signWorkToken(secret []byte, sessionID string, generation int64, ttl time.Duration, idleMs int64) (string, error) {
	if len(secret) < 16 {
		return "", fmt.Errorf("work secret must be at least 16 bytes")
	}
	if sessionID == "" || generation < 1 {
		return "", fmt.Errorf("invalid sessionID or generation for work token")
	}
	exp := int64(0)
	if ttl > 0 {
		exp = time.Now().Add(ttl).UnixMilli()
	}
	raw, err := json.Marshal(WorkTokenClaims{SessionID: sessionID, Generation: generation, ExpMs: exp, IdleMs: idleMs})
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(payload))
	return "wrk." + payload + "." + hex.EncodeToString(mac.Sum(nil)), nil
}

// VerifyWorkToken verifies an HMAC-SHA256 work token and checks optional expiry.
func VerifyWorkToken(secret []byte, token string) (*WorkTokenClaims, bool) {
	return VerifyWorkTokenAt(secret, token, time.Now().UnixMilli())
}

// VerifyWorkTokenAt verifies an HMAC-SHA256 work token against nowMs.
func VerifyWorkTokenAt(secret []byte, token string, nowMs int64) (*WorkTokenClaims, bool) {
	if len(secret) < 16 || !strings.HasPrefix(token, "wrk.") {
		return nil, false
	}
	rest := strings.TrimPrefix(token, "wrk.")
	dot := strings.IndexByte(rest, '.')
	if dot <= 0 {
		return nil, false
	}
	payload, sigHex := rest[:dot], rest[dot+1:]
	sig, err := hex.DecodeString(sigHex)
	if err != nil {
		return nil, false
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(payload))
	if !hmac.Equal(sig, mac.Sum(nil)) {
		return nil, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return nil, false
	}
	var claims WorkTokenClaims
	if err := json.Unmarshal(raw, &claims); err != nil || claims.SessionID == "" || claims.Generation < 1 {
		return nil, false
	}
	if claims.ExpMs > 0 && nowMs > claims.ExpMs {
		return nil, false
	}
	return &claims, true
}
