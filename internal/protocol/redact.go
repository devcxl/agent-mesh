package protocol

import (
	"bytes"
	"encoding/json"
	"io"
	"regexp"
	"sort"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

const redactionReplacement = "[REDACTED]"

// RedactionFinding records a single secret match removed by the redactor.
type RedactionFinding struct {
	Rule  string `json:"rule"`
	Start int    `json:"start"`
	End   int    `json:"end"`
}

type redactionRule struct {
	name     string
	pattern  *regexp.Regexp
	priority int
	// spanGroup selects a submatch group to redact when non-zero; 0 redacts the full match.
	spanGroup int
	// spanEndGroup optionally extends the redacted span from spanGroup's start to spanEndGroup's end.
	spanEndGroup int
}

var (
	// Private key blocks include OpenSSL (RSA/EC/OPENSSH/ENCRYPTED ... PRIVATE KEY)
	// and PGP armored blocks ("-----BEGIN PGP PRIVATE KEY BLOCK-----").
	pemBeginPattern = regexp.MustCompile(`-----BEGIN (?:[A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?)-----`)
	pemEndPattern   = regexp.MustCompile(`-----END (?:[A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?)-----`)
)

// Redactor scans text and JSON payloads for credentials and secrets before they cross
// any of the 3 system exits: cloud LLM/classifier calls, PostgreSQL persistence, or object storage.
type Redactor struct {
	rules []redactionRule
}

// DefaultRedactor is the shared package-level 3-exit secret redactor.
var DefaultRedactor = NewRedactor()

// NewRedactor constructs a Redactor initialized with all built-in credential patterns.
func NewRedactor() *Redactor {
	return &Redactor{
		rules: []redactionRule{
			{
				name:     "aws_access_key",
				pattern:  regexp.MustCompile(`\b(?:AKIA|ASIA|AGPA|AIDA|AROA|AIPA|ANPA|ANVA|A3T[0-9A-Z])[0-9A-Z]{16}\b`),
				priority: 95,
			},
			{
				name:     "github_token",
				pattern:  regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{22,255}\b`),
				priority: 95,
			},
			{
				name:     "github_token",
				pattern:  regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9_]{16,255}\b`),
				priority: 95,
			},
			{
				name:     "gitlab_token",
				pattern:  regexp.MustCompile(`\bglpat-[A-Za-z0-9_-]{16,255}\b`),
				priority: 95,
			},
			{
				name:     "anthropic_api_key",
				pattern:  regexp.MustCompile(`\bsk-ant-(?:api\d+-)?[A-Za-z0-9_-]{16,255}\b`),
				priority: 95,
			},
			{
				name:     "stripe_key",
				pattern:  regexp.MustCompile(`\b(?:sk|rk)_live_[0-9A-Za-z]{16,255}\b`),
				priority: 95,
			},
			{
				name:     "openai_api_key",
				pattern:  regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{20,255}\b`),
				priority: 85,
			},
			{
				name:     "google_api_key",
				pattern:  regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`),
				priority: 90,
			},
			{
				name:     "slack_token",
				pattern:  regexp.MustCompile(`\bxox[baprs]-[0-9A-Za-z-]{10,255}\b`),
				priority: 90,
			},
			{
				name:      "bearer_jwt",
				pattern:   regexp.MustCompile(`(?i)\bBearer\s+(eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+)\b`),
				priority:  90,
				spanGroup: 1,
			},
			{
				// Opaque bearer tokens (agent-node local-service.token, Hub device
				// tokens, OAuth access tokens) are not all JWTs. Match any long
				// token-shaped value after a Bearer scheme; JWT-matching above keeps
				// priority so the jwt rule wins for dotted tokens.
				name:      "bearer_token",
				pattern:   regexp.MustCompile(`(?i)\bBearer\s+([A-Za-z0-9._~+/=-]{16,})`),
				priority:  80,
				spanGroup: 1,
			},
			{
				// One-shot WireGuard enrollment secrets minted by wgrelay.
				name:     "mesh_enroll_token",
				pattern:  regexp.MustCompile(`\bmesh_enroll_[A-Za-z0-9_-]{8,}\b`),
				priority: 95,
			},
			{
				// Common secret assignments in logs, .env dumps and config output.
				// The value class excludes brackets/braces/quotes so the [REDACTED]
				// marker (and template references like ${VAR}) are never re-matched.
				name:      "secret_assignment",
				pattern:   regexp.MustCompile(`(?i)\b[A-Z0-9_-]*(?:PASSWORD|PASSWD|SECRET|TOKEN|API[-_]?KEY|APIKEY|PRIVATE[-_]?KEY|ACCESS[-_]?KEY|CLIENT[-_]?SECRET)[A-Z0-9_-]*["']?\s*[:=]\s*["']?([A-Za-z0-9_\-+/=]{8,})`),
				priority:  80,
				spanGroup: 1,
			},
			{
				name:         "uri_credentials",
				pattern:      regexp.MustCompile(`(?i)\b(?:postgres|postgresql|mysql|redis|amqps?|https?)://([^:\s/@"']+):([^@\s/"']+)@`),
				priority:     88,
				spanGroup:    1,
				spanEndGroup: 2,
			},
		},
	}
}

// RedactText scans input using DefaultRedactor and replaces detected secrets with [REDACTED].
func RedactText(input string) (string, []RedactionFinding) {
	return DefaultRedactor.RedactText(input)
}

// RedactJSON scans JSON keys and string values using DefaultRedactor while preserving valid JSON structure.
func RedactJSON(raw []byte) ([]byte, []RedactionFinding) {
	return DefaultRedactor.RedactJSON(raw)
}

type candidateMatch struct {
	rule     string
	start    int
	end      int
	priority int
}

// RedactText replaces all matched secrets in input with [REDACTED] and returns the findings.
func (r *Redactor) RedactText(input string) (string, []RedactionFinding) {
	if input == "" {
		return "", nil
	}

	candidates := findPEMCandidates(input)
	for _, rule := range r.rules {
		if rule.spanGroup == 0 {
			locs := rule.pattern.FindAllStringIndex(input, -1)
			for _, loc := range locs {
				candidates = append(candidates, candidateMatch{
					rule:     rule.name,
					start:    loc[0],
					end:      loc[1],
					priority: rule.priority,
				})
			}
			continue
		}

		submatches := rule.pattern.FindAllStringSubmatchIndex(input, -1)
		for _, loc := range submatches {
			startIdx := loc[rule.spanGroup*2]
			endIdx := loc[rule.spanGroup*2+1]
			if rule.spanEndGroup > 0 {
				endIdx = loc[rule.spanEndGroup*2+1]
			}
			if startIdx >= 0 && endIdx > startIdx {
				candidates = append(candidates, candidateMatch{
					rule:     rule.name,
					start:    startIdx,
					end:      endIdx,
					priority: rule.priority,
				})
			}
		}
	}

	if len(candidates) == 0 {
		return input, nil
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].start != candidates[j].start {
			return candidates[i].start < candidates[j].start
		}
		if candidates[i].priority != candidates[j].priority {
			return candidates[i].priority > candidates[j].priority
		}
		lenI := candidates[i].end - candidates[i].start
		lenJ := candidates[j].end - candidates[j].start
		if lenI != lenJ {
			return lenI > lenJ
		}
		return candidates[i].rule < candidates[j].rule
	})

	var findings []RedactionFinding
	var b strings.Builder
	b.Grow(len(input))

	cursor := 0
	for _, m := range candidates {
		if m.start < cursor {
			continue
		}
		b.WriteString(input[cursor:m.start])
		b.WriteString(redactionReplacement)
		findings = append(findings, RedactionFinding{
			Rule:  m.rule,
			Start: m.start,
			End:   m.end,
		})
		cursor = m.end
	}
	b.WriteString(input[cursor:])

	return b.String(), findings
}

// findPEMCandidates detects both complete PEM private key blocks and truncated PEM blocks
// (e.g. cut off at a 32KB output boundary before the closing END marker).
func findPEMCandidates(input string) []candidateMatch {
	var matches []candidateMatch
	offset := 0
	for offset < len(input) {
		beginLoc := pemBeginPattern.FindStringIndex(input[offset:])
		if beginLoc == nil {
			break
		}
		absBegin := offset + beginLoc[0]
		searchFrom := offset + beginLoc[1]

		endLoc := pemEndPattern.FindStringIndex(input[searchFrom:])
		nextBeginLoc := pemBeginPattern.FindStringIndex(input[searchFrom:])

		switch {
		case endLoc != nil && (nextBeginLoc == nil || endLoc[0] < nextBeginLoc[0]):
			absEnd := searchFrom + endLoc[1]
			matches = append(matches, candidateMatch{
				rule:     "pem_private_key",
				start:    absBegin,
				end:      absEnd,
				priority: 100,
			})
			offset = absEnd
		case nextBeginLoc != nil:
			absEnd := searchFrom + nextBeginLoc[0]
			matches = append(matches, candidateMatch{
				rule:     "pem_private_key",
				start:    absBegin,
				end:      absEnd,
				priority: 100,
			})
			offset = absEnd
		default:
			matches = append(matches, candidateMatch{
				rule:     "pem_private_key",
				start:    absBegin,
				end:      len(input),
				priority: 100,
			})
			offset = len(input)
		}
	}
	return matches
}

// RedactJSON decodes raw as JSON, redacts all object keys and string values recursively,
// and re-encodes valid JSON. If raw is malformed or truncated JSON, it normalizes JSON
// escape sequences before scanning and maps findings back to the raw input.
func (r *Redactor) RedactJSON(raw []byte) ([]byte, []RedactionFinding) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		out := make([]byte, len(raw))
		copy(out, raw)
		return out, nil
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()

	var doc any
	if err := dec.Decode(&doc); err != nil {
		return r.redactMalformedJSON(raw)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return r.redactMalformedJSON(raw)
	}

	var findings []RedactionFinding
	redactedDoc := r.redactJSONValue(doc, &findings)

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(redactedDoc); err != nil {
		return r.redactMalformedJSON(raw)
	}
	out := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	return out, findings
}

func (r *Redactor) redactJSONValue(v any, findings *[]RedactionFinding) any {
	switch val := v.(type) {
	case string:
		redacted, f := r.RedactText(val)
		if len(f) > 0 {
			*findings = append(*findings, f...)
		}
		return redacted
	case []any:
		out := make([]any, len(val))
		for i, item := range val {
			out[i] = r.redactJSONValue(item, findings)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(val))
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			redactedKey, kf := r.RedactText(k)
			if len(kf) > 0 {
				*findings = append(*findings, kf...)
			}
			out[redactedKey] = r.redactJSONValue(val[k], findings)
		}
		return out
	default:
		return val
	}
}

func (r *Redactor) redactMalformedJSON(raw []byte) ([]byte, []RedactionFinding) {
	rawStr := string(raw)
	norm, origStart, origEnd := unescapeJSONWithOffsets(rawStr)
	if strings.ContainsRune(norm, '\\') {
		norm2, s2, e2 := unescapeJSONWithOffsets(norm)
		if len(norm2) > 0 {
			composedStart := make([]int, len(norm2))
			composedEnd := make([]int, len(norm2))
			for idx := range norm2 {
				composedStart[idx] = origStart[s2[idx]]
				composedEnd[idx] = origEnd[e2[idx]-1]
			}
			norm = norm2
			origStart = composedStart
			origEnd = composedEnd
		}
	}

	_, normFindings := r.RedactText(norm)
	if len(normFindings) == 0 {
		out := make([]byte, len(raw))
		copy(out, raw)
		return out, nil
	}

	var rawFindings []RedactionFinding
	var b strings.Builder
	b.Grow(len(rawStr))

	cursor := 0
	for _, nf := range normFindings {
		if nf.Start < 0 || nf.End <= nf.Start || nf.End > len(norm) {
			continue
		}
		rs := origStart[nf.Start]
		re := origEnd[nf.End-1]
		if rs < cursor || re <= rs {
			continue
		}
		b.WriteString(rawStr[cursor:rs])
		b.WriteString(redactionReplacement)
		rawFindings = append(rawFindings, RedactionFinding{
			Rule:  nf.Rule,
			Start: rs,
			End:   re,
		})
		cursor = re
	}
	b.WriteString(rawStr[cursor:])

	if len(rawFindings) == 0 {
		out := make([]byte, len(raw))
		copy(out, raw)
		return out, nil
	}
	return []byte(b.String()), rawFindings
}

func unescapeJSONWithOffsets(raw string) (string, []int, []int) {
	var b strings.Builder
	b.Grow(len(raw))
	origStart := make([]int, 0, len(raw))
	origEnd := make([]int, 0, len(raw))

	appendByte := func(c byte, start, end int) {
		b.WriteByte(c)
		origStart = append(origStart, start)
		origEnd = append(origEnd, end)
	}

	appendRune := func(rn rune, start, end int) {
		var tmp [utf8.UTFMax]byte
		n := utf8.EncodeRune(tmp[:], rn)
		for j := 0; j < n; j++ {
			appendByte(tmp[j], start, end)
		}
	}

	for i := 0; i < len(raw); {
		if raw[i] != '\\' || i+1 >= len(raw) {
			appendByte(raw[i], i, i+1)
			i++
			continue
		}

		switch raw[i+1] {
		case '/', '\\', '"':
			appendByte(raw[i+1], i, i+2)
			i += 2
		case 'b':
			appendByte('\b', i, i+2)
			i += 2
		case 'f':
			appendByte('\f', i, i+2)
			i += 2
		case 'n':
			appendByte('\n', i, i+2)
			i += 2
		case 'r':
			appendByte('\r', i, i+2)
			i += 2
		case 't':
			appendByte('\t', i, i+2)
			i += 2
		case 'u':
			if i+6 <= len(raw) {
				if r1, ok := parseHex4(raw[i+2 : i+6]); ok {
					if utf16.IsSurrogate(r1) && i+12 <= len(raw) && raw[i+6] == '\\' && raw[i+7] == 'u' {
						if r2, ok2 := parseHex4(raw[i+8 : i+12]); ok2 {
							decoded := utf16.DecodeRune(r1, r2)
							if decoded != utf8.RuneError {
								appendRune(decoded, i, i+12)
								i += 12
								continue
							}
						}
					}
					appendRune(r1, i, i+6)
					i += 6
					continue
				}
			}
			appendByte(raw[i], i, i+1)
			i++
		default:
			appendByte(raw[i], i, i+1)
			i++
		}
	}

	return b.String(), origStart, origEnd
}

func parseHex4(s string) (rune, bool) {
	if len(s) != 4 {
		return 0, false
	}
	var val rune
	for i := 0; i < 4; i++ {
		c := s[i]
		val <<= 4
		switch {
		case c >= '0' && c <= '9':
			val |= rune(c - '0')
		case c >= 'a' && c <= 'f':
			val |= rune(c-'a') + 10
		case c >= 'A' && c <= 'F':
			val |= rune(c-'A') + 10
		default:
			return 0, false
		}
	}
	return val, true
}
