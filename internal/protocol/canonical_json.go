package protocol

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"sort"
	"strconv"
	"strings"
)

// CanonicalizeJSON parses one JSON value and re-encodes it deterministically:
// object keys sorted lexicographically, no insignificant whitespace, and numeric
// values normalized so equal numbers have one representation. It is used to bind
// persisted tool_use arguments to approval snapshots and execution claims
// without depending on provider-specific formatting or key order.
func CanonicalizeJSON(raw []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return nil, fmt.Errorf("canonical json: decode: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err == nil {
		return nil, errors.New("canonical json: trailing value after JSON document")
	} else if !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("canonical json: trailing data: %w", err)
	}
	var out bytes.Buffer
	if err := writeCanonicalJSON(&out, value); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// JSONFingerprint returns the SHA-256 hex digest of the canonical JSON form.
func JSONFingerprint(raw []byte) (string, error) {
	canonical, err := CanonicalizeJSON(raw)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}

// RedactedJSONFingerprint redacts secrets before canonicalizing and hashing.
// Approval records persist redacted arguments, so node execution claims and
// Hub validation derive the same stable identity without storing raw secrets.
func RedactedJSONFingerprint(raw []byte) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		trimmed = []byte("{}")
	}
	redacted, _ := DefaultRedactor.RedactJSON(trimmed)
	if len(bytes.TrimSpace(redacted)) == 0 {
		redacted = trimmed
	}
	return JSONFingerprint(redacted)
}

// CanonicalJSONEqual reports whether two JSON documents normalize to the same
// value. Invalid JSON on either side is never equal.
func CanonicalJSONEqual(left, right []byte) bool {
	lc, err := CanonicalizeJSON(left)
	if err != nil {
		return false
	}
	rc, err := CanonicalizeJSON(right)
	if err != nil {
		return false
	}
	return bytes.Equal(lc, rc)
}

func writeCanonicalJSON(out *bytes.Buffer, value any) error {
	switch v := value.(type) {
	case nil:
		out.WriteString("null")
	case bool:
		if v {
			out.WriteString("true")
		} else {
			out.WriteString("false")
		}
	case string:
		encoded, err := json.Marshal(v)
		if err != nil {
			return err
		}
		out.Write(encoded)
	case json.Number:
		normalized, err := canonicalNumber(v.String())
		if err != nil {
			return err
		}
		out.WriteString(normalized)
	case float64:
		normalized, err := canonicalNumber(strconv.FormatFloat(v, 'g', -1, 64))
		if err != nil {
			return err
		}
		out.WriteString(normalized)
	case []any:
		out.WriteByte('[')
		for i, item := range v {
			if i > 0 {
				out.WriteByte(',')
			}
			if err := writeCanonicalJSON(out, item); err != nil {
				return err
			}
		}
		out.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		out.WriteByte('{')
		for i, key := range keys {
			if i > 0 {
				out.WriteByte(',')
			}
			encodedKey, err := json.Marshal(key)
			if err != nil {
				return err
			}
			out.Write(encodedKey)
			out.WriteByte(':')
			if err := writeCanonicalJSON(out, v[key]); err != nil {
				return err
			}
		}
		out.WriteByte('}')
	default:
		return fmt.Errorf("canonical json: unsupported value type %T", value)
	}
	return nil
}

func canonicalNumber(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("canonical json: empty number")
	}
	rat, ok := new(big.Rat).SetString(trimmed)
	if !ok {
		return "", fmt.Errorf("canonical json: invalid number %q", raw)
	}
	if rat.IsInt() {
		return rat.Num().String(), nil
	}
	f, _ := rat.Float64()
	return strconv.FormatFloat(f, 'g', -1, 64), nil
}
