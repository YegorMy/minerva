package longmemeval

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"time"

	"github.com/YegorMy/minerva/experiments/e1/artifact"
	"github.com/YegorMy/minerva/internal/app"
)

// OpaqueIDLen is the number of hex characters of an opaque id body.
const OpaqueIDLen = 32

// Opaque id kinds (HMAC domains).
const (
	KindCase    = "case"
	KindSpace   = "space"
	KindSession = "session"
)

// OpaqueID is "<prefix>_" + hex(HMAC-SHA256(secret, compact JSON [OpaqueIDScheme, kind, parts...]))[:32].
// Parts are length-safe because they are JSON array items.
func OpaqueID(secret []byte, prefix, kind string, parts ...string) (string, error) {
	if len(secret) < 16 {
		return "", errors.New("id secret too short")
	}
	items := []any{OpaqueIDScheme, kind}
	for _, p := range parts {
		items = append(items, p)
	}
	b, err := artifact.Marshal(items)
	if err != nil {
		return "", err
	}
	m := hmac.New(sha256.New, secret)
	m.Write(b)
	return prefix + "_" + hex.EncodeToString(m.Sum(nil))[:OpaqueIDLen], nil
}

// CaseID is the opaque case id of an original question id.
func CaseID(secret []byte, questionID string) (string, error) {
	return OpaqueID(secret, "case", KindCase, questionID)
}

// NamespaceID is the opaque namespace (= Minerva space) id of a question.
func NamespaceID(secret []byte, questionID string) (string, error) {
	return OpaqueID(secret, "ns", KindSpace, questionID)
}

// SessionKey is the opaque session id, scoped by question and haystack ordinal (so repeated
// original session ids never collide inside or across namespaces).
func SessionKey(secret []byte, questionID string, ordinal int, sessionID string) (string, error) {
	return OpaqueID(secret, "sess", KindSession, questionID, strconv.Itoa(ordinal), sessionID)
}

// TurnKey is the Minerva message key of turn ordinal i.
func TurnKey(i int) string { return fmt.Sprintf("m%04d", i) }

// ContextID is the e1-export context id of a session: app.ConversationID(space, provider,
// origin, key). It is the Minerva conversation id ("conv_..."), not the store context ("ctx_...").
func ContextID(namespaceID, sessionKey string) string {
	return app.ConversationID(namespaceID, Provider, Origin, sessionKey)
}

// EventID is the Minerva event id of turn i of a session.
func EventID(namespaceID, sessionKey string, i int) string {
	return app.EventID(namespaceID, Provider, Origin, sessionKey, TurnKey(i))
}

var timeRx = regexp.MustCompile(`^(\d{4})/(\d\d)/(\d\d) \((Mon|Tue|Wed|Thu|Fri|Sat|Sun)\) (\d\d):(\d\d)$`)

// ParseTime applies lme-time/1 to a dataset date string. The calendar date must be real and the
// weekday must match; no timezone is applied.
func ParseTime(original, basis string) (SessionTime, error) {
	m := timeRx.FindStringSubmatch(original)
	if m == nil {
		return SessionTime{}, fmt.Errorf("unparsable date")
	}
	n := func(s string) int { v, _ := strconv.Atoi(s); return v }
	y, mo, d, h, mi := n(m[1]), n(m[2]), n(m[3]), n(m[5]), n(m[6])
	t := time.Date(y, time.Month(mo), d, h, mi, 0, 0, time.UTC)
	if t.Year() != y || int(t.Month()) != mo || t.Day() != d || h > 23 || mi > 59 {
		return SessionTime{}, fmt.Errorf("not a real calendar date or time")
	}
	if t.Weekday().String()[:3] != m[4] {
		return SessionTime{}, errWeekday
	}
	return SessionTime{Original: original, Normal: t.Format("2006-01-02T15:04:05Z"), Precision: PrecisionMinute, Basis: basis}, nil
}

var errWeekday = errors.New("weekday does not match date")
