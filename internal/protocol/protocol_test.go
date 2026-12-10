package protocol

import (
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

func TestParseUSDAndString(t *testing.T) {
	t.Parallel()

	tests := []struct {
		input   string
		want    USDAmount
		wantStr string
	}{
		{"0", 0, "0.000000"},
		{"0.0", 0, "0.000000"},
		{"-0.000000", 0, "0.000000"},
		{"0.000001", 1, "0.000001"},
		{"-0.000001", -1, "-0.000001"},
		{"1", 1_000_000, "1.000000"},
		{"+1.5", 1_500_000, "1.500000"},
		{"-1.25", -1_250_000, "-1.250000"},
		{".5", 500_000, "0.500000"},
		{"-.000005", -5, "-0.000005"},
		{"12345.678901", 12_345_678_901, "12345.678901"},
		{"9223372036854.775807", USDAmount(math.MaxInt64), "9223372036854.775807"},
		{"-9223372036854.775808", USDAmount(math.MinInt64), "-9223372036854.775808"},
	}

	for _, tc := range tests {
		got, err := ParseUSD(tc.input)
		if err != nil {
			t.Fatalf("ParseUSD(%q) unexpected error: %v", tc.input, err)
		}
		if got != tc.want {
			t.Fatalf("ParseUSD(%q) = %d, want %d", tc.input, got, tc.want)
		}
		if got.String() != tc.wantStr {
			t.Fatalf("USDAmount(%d).String() = %q, want %q", got, got.String(), tc.wantStr)
		}
	}
}

func TestParseUSDRejectsInvalid(t *testing.T) {
	t.Parallel()

	invalid := []string{
		"",
		" ",
		" 1.00",
		"1.00 ",
		"+",
		"-",
		".",
		"-.",
		"1.",
		"1.2.3",
		"NaN",
		"nan",
		"Inf",
		"-Infinity",
		"1e-6",
		"1E6",
		"0.0000001",
		"1.1234567",
		"1_000.00",
		"$1.00",
		"9223372036854.775808",
		"-9223372036854.775809",
		"99999999999999999.000000",
	}

	for _, s := range invalid {
		if got, err := ParseUSD(s); err == nil {
			t.Fatalf("ParseUSD(%q) expected error, got %d", s, got)
		}
	}
}

func TestCheckedAddSub(t *testing.T) {
	t.Parallel()

	sum, err := CheckedAdd(USDAmount(500_000), USDAmount(750_000))
	if err != nil || sum != USDAmount(1_250_000) {
		t.Fatalf("CheckedAdd failed: sum=%d err=%v", sum, err)
	}

	diff, err := CheckedSub(USDAmount(500_000), USDAmount(750_000))
	if err != nil || diff != USDAmount(-250_000) {
		t.Fatalf("CheckedSub failed: diff=%d err=%v", diff, err)
	}

	if _, err := CheckedAdd(USDAmount(math.MaxInt64), 1); !errors.Is(err, ErrUSDOverflow) {
		t.Fatalf("expected overflow on MaxInt64 + 1, got %v", err)
	}
	if _, err := CheckedAdd(USDAmount(math.MinInt64), -1); !errors.Is(err, ErrUSDOverflow) {
		t.Fatalf("expected overflow on MinInt64 + -1, got %v", err)
	}
	if _, err := CheckedSub(USDAmount(math.MinInt64), 1); !errors.Is(err, ErrUSDOverflow) {
		t.Fatalf("expected overflow on MinInt64 - 1, got %v", err)
	}
	if _, err := CheckedSub(USDAmount(math.MaxInt64), -1); !errors.Is(err, ErrUSDOverflow) {
		t.Fatalf("expected overflow on MaxInt64 - (-1), got %v", err)
	}
}

func TestMulTokens(t *testing.T) {
	t.Parallel()

	tests := []struct {
		tokens     int64
		pricePer1M USDAmount
		want       USDAmount
	}{
		{0, 3_000_000, 0},
		{1_000_000, 3_000_000, 3_000_000},
		{1, 1_000_000, 1},
		// Half-up rounding: 1 * 500_000 / 1_000_000 = 0.5 -> 1
		{1, 500_000, 1},
		// 1 * 499_999 / 1_000_000 = 0.499999 -> 0
		{1, 499_999, 0},
		// 3 * 500_000 / 1_000_000 = 1.5 -> 2
		{3, 500_000, 2},
		// Negative half-up (away from zero): -1 * 500_000 / 1_000_000 = -0.5 -> -1
		{-1, 500_000, -1},
		// Avoid int64 intermediate overflow: 10^10 * 10^10 / 10^6 = 10^14 (fits int64!)
		{10_000_000_000, 10_000_000_000, 100_000_000_000_000},
	}

	for _, tc := range tests {
		got, err := MulTokens(tc.tokens, tc.pricePer1M)
		if err != nil {
			t.Fatalf("MulTokens(%d, %d) unexpected error: %v", tc.tokens, tc.pricePer1M, err)
		}
		if got != tc.want {
			t.Fatalf("MulTokens(%d, %d) = %d, want %d", tc.tokens, tc.pricePer1M, got, tc.want)
		}
	}

	if _, err := MulTokens(math.MaxInt64, 1_000_001); !errors.Is(err, ErrUSDOverflow) {
		t.Fatalf("expected ErrUSDOverflow, got %v", err)
	}
}

func TestPGNumericRoundTripAndJSON(t *testing.T) {
	t.Parallel()

	amounts := []USDAmount{
		0,
		1,
		-1,
		1_250_000,
		-99_999_999,
		USDAmount(math.MaxInt64),
		USDAmount(math.MinInt64),
	}

	for _, amt := range amounts {
		n := amt.ToPGNumeric()
		if !n.Valid || n.Exp != -6 {
			t.Fatalf("ToPGNumeric(%d) invalid metadata: %+v", amt, n)
		}
		back, err := FromPGNumeric(n)
		if err != nil {
			t.Fatalf("FromPGNumeric(%+v) error: %v", n, err)
		}
		if back != amt {
			t.Fatalf("round-trip mismatch: got %d, want %d", back, amt)
		}
	}

	// Scaling from other exponents without float64.
	scaledCases := []struct {
		num  pgtype.Numeric
		want USDAmount
	}{
		{pgtype.Numeric{Int: big.NewInt(5), Exp: 0, Valid: true}, 5_000_000},
		{pgtype.Numeric{Int: big.NewInt(15), Exp: -1, Valid: true}, 1_500_000},
		{pgtype.Numeric{Int: big.NewInt(125000000), Exp: -8, Valid: true}, 1_250_000},
		{pgtype.Numeric{Int: big.NewInt(0), Exp: -200, Valid: true}, 0},
	}
	for _, tc := range scaledCases {
		got, err := FromPGNumeric(tc.num)
		if err != nil {
			t.Fatalf("FromPGNumeric(%+v) error: %v", tc.num, err)
		}
		if got != tc.want {
			t.Fatalf("FromPGNumeric(%+v) = %d, want %d", tc.num, got, tc.want)
		}
	}

	invalidPG := []pgtype.Numeric{
		{Valid: false},
		{NaN: true, Valid: true},
		{InfinityModifier: pgtype.Infinity, Valid: true},
		{InfinityModifier: pgtype.NegativeInfinity, Valid: true},
		{Int: big.NewInt(1234567), Exp: -7, Valid: true}, // > 6 decimal places
		{Int: big.NewInt(1), Exp: -500000, Valid: true},  // tiny non-zero
		{Int: big.NewInt(1), Exp: 30, Valid: true},       // overflow
	}
	for _, n := range invalidPG {
		if _, err := FromPGNumeric(n); err == nil {
			t.Fatalf("expected error for invalid pgtype.Numeric %+v", n)
		}
	}

	type dto struct {
		Cost USDAmount `json:"cost"`
	}
	raw, err := json.Marshal(dto{Cost: 1_000_001})
	if err != nil {
		t.Fatalf("json.Marshal error: %v", err)
	}
	if string(raw) != `{"cost":"1.000001"}` {
		t.Fatalf("unexpected JSON encoding: %s", string(raw))
	}
	var decoded dto
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal error: %v", err)
	}
	if decoded.Cost != 1_000_001 {
		t.Fatalf("JSON round-trip got %d, want 1000001", decoded.Cost)
	}
}

func TestRedactorSecretsAndNoFalsePositives(t *testing.T) {
	t.Parallel()

	secrets := []struct {
		name   string
		input  string
		secret string
	}{
		{"aws", "AWS_ACCESS_KEY_ID=AKIAIOSFODNN7EXAMPLE", "AKIAIOSFODNN7EXAMPLE"},
		{"github_ghp", "token=ghp_1234567890abcdef1234567890abcdef1234", "ghp_1234567890abcdef1234567890abcdef1234"},
		{"github_gho", "gho_abcdefghijklmnopqrstuvwxyz123456", "gho_abcdefghijklmnopqrstuvwxyz123456"},
		{"github_ghu", "ghu_abcdefghijklmnopqrstuvwxyz123456", "ghu_abcdefghijklmnopqrstuvwxyz123456"},
		{"github_ghs", "ghs_abcdefghijklmnopqrstuvwxyz123456", "ghs_abcdefghijklmnopqrstuvwxyz123456"},
		{"github_ghr", "ghr_abcdefghijklmnopqrstuvwxyz123456", "ghr_abcdefghijklmnopqrstuvwxyz123456"},
		{"github_pat", "github_pat_11ABCDEFG0123456789_ABCDEFGHIJKLMNOPQRSTUVWXYZ", "github_pat_11ABCDEFG0123456789_ABCDEFGHIJKLMNOPQRSTUVWXYZ"},
		{"gitlab", "glpat-abcdef1234567890ABCD", "glpat-abcdef1234567890ABCD"},
		{"anthropic", "ANTHROPIC_API_KEY=sk-ant-api03-abcdef1234567890_XYZ", "sk-ant-api03-abcdef1234567890_XYZ"},
		{"openai", "OPENAI_API_KEY=sk-proj-1234567890abcdefghijKLMN", "sk-proj-1234567890abcdefghijKLMN"},
		{"opencode", "OPENCODE_API_KEY=sk-opencode1234567890abcdef", "sk-opencode1234567890abcdef"},
		{"google", "AIzaSyDaGmWKa4JsXZ-HjGw7ISLn_3namBGewQe", "AIzaSyDaGmWKa4JsXZ-HjGw7ISLn_3namBGewQe"},
		{"slack_bot", "xoxb-123456789012-1234567890123-abcdefghijklmnopqrstuvwx", "xoxb-123456789012-1234567890123-abcdefghijklmnopqrstuvwx"},
		{"slack_app", "xoxa-2-123456789012-abcdef", "xoxa-2-123456789012-abcdef"},
		{"stripe_sk", "sk_live_51H1234567890abcdefghij", "sk_live_51H1234567890abcdefghij"},
		{"stripe_rk", "rk_live_51H1234567890abcdefghij", "rk_live_51H1234567890abcdefghij"},
		{"pem", "-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEAtestkeymaterial\n-----END RSA PRIVATE KEY-----", "MIIEowIBAAKCAQEAtestkeymaterial"},
		{"jwt", "Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjMifQ.signature_part_123", "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjMifQ.signature_part_123"},
		{"pg_dsn", "postgres://agent_mesh:super_secret_pw@10.0.0.5:5432/agent_mesh?sslmode=require", "super_secret_pw"},
		{"pg_dsn_long", "postgresql://admin:p4ssw0rd@db.local:5432/app", "p4ssw0rd"},
		{"mysql_dsn", "mysql://root:mysqlpass@localhost:3306/db", "mysqlpass"},
		{"redis_dsn", "redis://default:redispw@cache:6379/0", "redispw"},
		{"amqp_dsn", "amqp://guest:guestpw@mq:5672/", "guestpw"},
		{"https_creds", "https://ci_user:deploy_secret@git.example.com/org/repo.git", "deploy_secret"},
	}

	for _, tc := range secrets {
		out, findings := RedactText(tc.input)
		if len(findings) == 0 {
			t.Fatalf("[%s] expected redaction finding for %q", tc.name, tc.input)
		}
		if strings.Contains(out, tc.secret) {
			t.Fatalf("[%s] secret leaked in redacted output: %q", tc.name, out)
		}
		if !strings.Contains(out, redactionReplacement) {
			t.Fatalf("[%s] missing redaction marker in output: %q", tc.name, out)
		}
		for _, f := range findings {
			if f.Start < 0 || f.End <= f.Start || f.End > len(tc.input) || f.Rule == "" {
				t.Fatalf("[%s] invalid finding metadata: %+v", tc.name, f)
			}
		}
		// Idempotent re-scan.
		out2, findings2 := RedactText(out)
		if out2 != out || len(findings2) != 0 {
			t.Fatalf("[%s] expected idempotent re-scan, got %d findings: %q", tc.name, len(findings2), out2)
		}
	}

	benign := []struct {
		name  string
		input string
	}{
		{"git_sha_40", "commit 1b5a3f7e8c9d0a1b2c3d4e5f6a7b8c9d0e1f2a3b merged"},
		{"sha256_64", "sha256=e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"},
		{"uuid", "workspace_id=a9000000-0000-4000-8000-000000000003"},
		{"base64_blob", "fixture=SGVsbG8gd29ybGQsIHRoaXMgaXMgYSBiYXNlNjQgZml4dHVyZSBzdHJpbmch"},
		{"base64_eyJ_no_bearer", "payload=eyJmb28iOiJiYXIifQ=="},
		{"identifiers", "func sk_test_helper(ghp_id string, sk_short string) { task_classification_runs() }"},
		{"clean_urls", "url=https://api.github.com/repos/devcxl/agent-mesh dsn=postgres://db.internal:5432/agent_mesh"},
	}

	for _, tc := range benign {
		out, findings := RedactText(tc.input)
		if len(findings) != 0 || out != tc.input {
			t.Fatalf("[%s] false positive redaction: findings=%+v out=%q", tc.name, findings, out)
		}
	}
}

func TestRedactJSONPreservesStructure(t *testing.T) {
	t.Parallel()

	input := []byte(`{
		"commit_sha": "1b5a3f7e8c9d0a1b2c3d4e5f6a7b8c9d0e1f2a3b",
		"file_sha256": "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		"id": "a9000000-0000-4000-8000-000000000003",
		"count": 42,
		"enabled": true,
		"nested": {
			"dsn": "postgres://user:secret_pass@db.internal:5432/app",
			"key": "sk-ant-api03-supersecretkey12345678",
			"pem": "-----BEGIN PRIVATE KEY-----\nABC123\n-----END PRIVATE KEY-----",
			"arr": ["ghp_1234567890abcdef12345678", "safe & sound <ok>"]
		}
	}`)

	out, findings := RedactJSON(input)
	if !json.Valid(out) {
		t.Fatalf("RedactJSON produced invalid JSON: %s", string(out))
	}
	if len(findings) != 4 {
		t.Fatalf("expected 4 findings, got %d: %+v", len(findings), findings)
	}

	var parsed map[string]any
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("unmarshal redacted JSON failed: %v", err)
	}
	if parsed["commit_sha"] != "1b5a3f7e8c9d0a1b2c3d4e5f6a7b8c9d0e1f2a3b" {
		t.Fatalf("commit_sha was altered: %v", parsed["commit_sha"])
	}
	if parsed["id"] != "a9000000-0000-4000-8000-000000000003" {
		t.Fatalf("uuid was altered: %v", parsed["id"])
	}
	nested := parsed["nested"].(map[string]any)
	if nested["dsn"] != "postgres://[REDACTED]@db.internal:5432/app" {
		t.Fatalf("unexpected redacted dsn: %v", nested["dsn"])
	}
	if nested["key"] != "[REDACTED]" {
		t.Fatalf("unexpected redacted key: %v", nested["key"])
	}
	if nested["pem"] != "[REDACTED]" {
		t.Fatalf("unexpected redacted pem: %v", nested["pem"])
	}
	arr := nested["arr"].([]any)
	if arr[0] != "[REDACTED]" || arr[1] != "safe & sound <ok>" {
		t.Fatalf("unexpected redacted array: %v", arr)
	}
}

func TestBlockAssemblerStreamingThrottlingAndSignatures(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 7, 22, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	asm := NewBlockAssembler(WithFlushInterval(600*time.Millisecond), WithClock(clock))
	msgID := uuid.New()
	toolID := uuid.New()

	// Thinking block with Anthropic signature, then Gemini thought_signature on another block.
	if _, err := asm.ApplyDelta(BlockDelta{
		MessageID: msgID,
		SeqIndex:  0,
		BlockType: BlockTypeThinking,
		Thinking: &ThinkingPayload{
			Provider: "anthropic",
			Thinking: "Let me ",
		},
	}); err != nil {
		t.Fatalf("ApplyDelta thinking 1 error: %v", err)
	}
	if _, err := asm.ApplyDelta(BlockDelta{
		MessageID: msgID,
		SeqIndex:  0,
		BlockType: BlockTypeThinking,
		Thinking: &ThinkingPayload{
			Thinking:  "check that.",
			Signature: "anth-sig-opaque-xyz",
		},
	}); err != nil {
		t.Fatalf("ApplyDelta thinking 2 error: %v", err)
	}

	// Text block.
	if _, err := asm.ApplyDelta(BlockDelta{
		MessageID: msgID,
		SeqIndex:  1,
		BlockType: BlockTypeText,
		TextDelta: "Hello ",
	}); err != nil {
		t.Fatalf("ApplyDelta text 1 error: %v", err)
	}

	// Before 600ms throttle window, DrainDirty returns nothing.
	advance(400 * time.Millisecond)
	if drained := asm.DrainDirty(); len(drained) != 0 {
		t.Fatalf("expected 0 drained before throttle interval, got %d", len(drained))
	}

	// Complete a tool_use block via incremental JSON deltas -> forced flush immediately even before interval!
	if _, err := asm.ApplyDelta(BlockDelta{
		MessageID:      msgID,
		SeqIndex:       2,
		BlockType:      BlockTypeToolUse,
		ToolID:         &toolID,
		ToolCallID:     "call_123",
		InputJSONDelta: `{"path":"README`,
	}); err != nil {
		t.Fatalf("ApplyDelta tool_use 1 error: %v", err)
	}
	if _, err := asm.ApplyDelta(BlockDelta{
		MessageID:      msgID,
		SeqIndex:       2,
		BlockType:      BlockTypeToolUse,
		InputJSONDelta: `.md"}`,
		Completed:      true,
	}); err != nil {
		t.Fatalf("ApplyDelta tool_use 2 error: %v", err)
	}

	// At +400ms total, only completed block 2 is flushed immediately.
	drained := asm.DrainDirty()
	if len(drained) != 1 || drained[0].SeqIndex != 2 {
		t.Fatalf("expected only completed block 2 on immediate DrainDirty, got %+v", drained)
	}
	if string(drained[0].Payload) != `{"path":"README.md"}` {
		t.Fatalf("unexpected tool_use payload: %s", string(drained[0].Payload))
	}

	// Advance +250ms (total 650ms >= 600ms): blocks 0 and 1 drain together.
	advance(250 * time.Millisecond)
	drained = asm.DrainDirty()
	if len(drained) != 2 || drained[0].SeqIndex != 0 || drained[1].SeqIndex != 1 {
		t.Fatalf("expected blocks 0 and 1 after throttle interval, got %+v", drained)
	}
	if drained[0].Thinking == nil || drained[0].Thinking.Thinking != "Let me check that." || drained[0].Thinking.Signature != "anth-sig-opaque-xyz" {
		t.Fatalf("thinking payload/signature not preserved: %+v", drained[0].Thinking)
	}
	var payloadCheck ThinkingPayload
	if err := json.Unmarshal(drained[0].Payload, &payloadCheck); err != nil {
		t.Fatalf("unmarshal thinking payload failed: %v", err)
	}
	if payloadCheck.Signature != "anth-sig-opaque-xyz" || payloadCheck.Provider != "anthropic" {
		t.Fatalf("thinking payload JSON mismatch: %+v", payloadCheck)
	}

	// Gemini thought_signature + FlushAll on status transition/error.
	msg2 := uuid.New()
	if _, err := asm.ApplyDelta(BlockDelta{
		MessageID: msg2,
		SeqIndex:  0,
		BlockType: BlockTypeThinking,
		Thinking: &ThinkingPayload{
			Provider:         "gemini",
			Thinking:         "Reasoning...",
			ThoughtSignature: "gem-thought-sig-999",
		},
	}); err != nil {
		t.Fatalf("ApplyDelta gemini thinking error: %v", err)
	}
	if _, err := asm.ApplyDelta(BlockDelta{
		MessageID: msgID,
		SeqIndex:  1,
		BlockType: BlockTypeText,
		TextDelta: "world!",
	}); err != nil {
		t.Fatalf("ApplyDelta text 2 error: %v", err)
	}

	// Immediately FlushAll without advancing clock.
	allFlushed := asm.FlushAll()
	if len(allFlushed) != 2 {
		t.Fatalf("expected 2 blocks from FlushAll, got %d", len(allFlushed))
	}
	if asm.DirtyCount() != 0 {
		t.Fatalf("expected 0 dirty blocks after FlushAll, got %d", asm.DirtyCount())
	}

	// Verify Gemini thought_signature preserved.
	gemBlock, ok := asm.GetBlock(msg2, 0)
	if !ok || gemBlock.Thinking == nil || gemBlock.Thinking.ThoughtSignature != "gem-thought-sig-999" {
		t.Fatalf("gemini thought_signature lost: %+v", gemBlock)
	}

	// Reject type change on existing (message_id, seq_index).
	if _, err := asm.ApplyDelta(BlockDelta{
		MessageID: msgID,
		SeqIndex:  1,
		BlockType: BlockTypeToolResult,
	}); !errors.Is(err, ErrBlockTypeChanged) {
		t.Fatalf("expected ErrBlockTypeChanged, got %v", err)
	}

	// Evict message clears memory.
	asm.EvictMessage(msgID)
	if len(asm.MessageBlocks(msgID)) != 0 {
		t.Fatalf("expected msgID blocks evicted")
	}
}

func TestUSDBoundaryAndOverflowEdgeCases(t *testing.T) {
	t.Parallel()

	// CheckedSub MinInt64 boundary: 0 - MinInt64 overflows; -1 - MinInt64 == MaxInt64; MinInt64 - MinInt64 == 0.
	if _, err := CheckedSub(0, USDAmount(math.MinInt64)); !errors.Is(err, ErrUSDOverflow) {
		t.Fatalf("expected ErrUSDOverflow for 0 - MinInt64, got %v", err)
	}
	if got, err := CheckedSub(-1, USDAmount(math.MinInt64)); err != nil || got != USDAmount(math.MaxInt64) {
		t.Fatalf("expected -1 - MinInt64 == MaxInt64, got %d err=%v", got, err)
	}
	if got, err := CheckedSub(USDAmount(math.MinInt64), USDAmount(math.MinInt64)); err != nil || got != 0 {
		t.Fatalf("expected MinInt64 - MinInt64 == 0, got %d err=%v", got, err)
	}

	// MulTokens MinInt64 boundaries.
	if got, err := MulTokens(math.MinInt64, USDAmount(MicrosPerUSD)); err != nil || got != USDAmount(math.MinInt64) {
		t.Fatalf("expected MulTokens(MinInt64, 1.0) == MinInt64, got %d err=%v", got, err)
	}
	if _, err := MulTokens(math.MinInt64, USDAmount(-MicrosPerUSD)); !errors.Is(err, ErrUSDOverflow) {
		t.Fatalf("expected ErrUSDOverflow for MulTokens(MinInt64, -1.0), got %v", err)
	}

	// FromPGNumeric trailing zeros beyond 6 decimal places vs sub-micro-dollar non-zero.
	if got, err := FromPGNumeric(pgtype.Numeric{Int: big.NewInt(100), Exp: -8, Valid: true}); err != nil || got != 1 {
		t.Fatalf("expected 100e-8 == 1 micro, got %d err=%v", got, err)
	}
	if _, err := FromPGNumeric(pgtype.Numeric{Int: big.NewInt(10), Exp: -8, Valid: true}); !errors.Is(err, ErrUSDScaleExceeded) {
		t.Fatalf("expected ErrUSDScaleExceeded for 10e-8, got %v", err)
	}
	if _, err := FromPGNumeric(pgtype.Numeric{Int: big.NewInt(1), Exp: 13, Valid: true}); !errors.Is(err, ErrUSDOverflow) {
		t.Fatalf("expected ErrUSDOverflow for 1e13 USD, got %v", err)
	}

	// UnmarshalText rejects invalid/sub-micro strings.
	for _, bad := range []string{`"NaN"`, `"0.0000001"`, `"-0.0000001"`, `"1e-6"`} {
		var u USDAmount
		if err := json.Unmarshal([]byte(bad), &u); err == nil {
			t.Fatalf("expected Unmarshal(%s) to fail", bad)
		}
	}
}

func TestRedactorExtendedBypassesAndFalsePositives(t *testing.T) {
	t.Parallel()

	// Multiline PEM variants (CRLF, OpenSSH, Encrypted, multiple consecutive PEMs).
	crlfPEM := "-----BEGIN EC PRIVATE KEY-----\r\nMHcCAQEEIK1234567890\r\n-----END EC PRIVATE KEY-----"
	if out, findings := RedactText(crlfPEM); len(findings) != 1 || out != "[REDACTED]" {
		t.Fatalf("CRLF PEM redaction failed: out=%q findings=%+v", out, findings)
	}
	opensshPEM := "-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNzaC1rZXktdjE=\n-----END OPENSSH PRIVATE KEY-----"
	if out, findings := RedactText(opensshPEM); len(findings) != 1 || out != "[REDACTED]" {
		t.Fatalf("OpenSSH PEM redaction failed: out=%q findings=%+v", out, findings)
	}
	multiPEM := "first:\n-----BEGIN PRIVATE KEY-----\nAAA\n-----END PRIVATE KEY-----\nkeep-me\n-----BEGIN RSA PRIVATE KEY-----\nBBB\n-----END RSA PRIVATE KEY-----"
	if out, findings := RedactText(multiPEM); len(findings) != 2 || !strings.Contains(out, "keep-me") || strings.Contains(out, "AAA") || strings.Contains(out, "BBB") {
		t.Fatalf("multi-PEM redaction failed: out=%q findings=%+v", out, findings)
	}

	// Valid JSON with unicode/slash escapes and nested stringified JSON secrets.
	escapedJSON := []byte(`{"k":"\u0073\u006b-ant-api03-abcdef1234567890_XYZ","dsn":"postgres:\/\/u:secret_pw@db:5432\/app","nested":"{\"token\":\"ghp_1234567890abcdef12345678\"}"}`)
	outJSON, findings := RedactJSON(escapedJSON)
	if !json.Valid(outJSON) || len(findings) != 3 {
		t.Fatalf("escaped JSON redaction failed: out=%s findings=%+v", string(outJSON), findings)
	}
	if strings.Contains(string(outJSON), "abcdef1234567890") || strings.Contains(string(outJSON), "secret_pw") || strings.Contains(string(outJSON), "ghp_") {
		t.Fatalf("escaped JSON leaked secret: %s", string(outJSON))
	}

	// Uppercase 40/64-char SHAs and hyphenated identifiers must not false-positive.
	for _, benign := range []string{
		"1B5A3F7E8C9D0A1B2C3D4E5F6A7B8C9D0E1F2A3B",
		"E3B0C44298FC1C149AFBF4C8996FB92427AE41E4649B934CA495991B7852B855",
		"task-12345678901234567890",
		"disk-12345678901234567890",
		"A9000000-0000-4000-8000-000000000003",
	} {
		if out, f := RedactText(benign); len(f) != 0 || out != benign {
			t.Fatalf("false positive on %q: out=%q findings=%+v", benign, out, f)
		}
	}
}

func TestBlockAssemblerConcurrentRace(t *testing.T) {
	t.Parallel()

	asm := NewBlockAssembler(WithFlushInterval(500 * time.Millisecond))
	msgIDs := []uuid.UUID{uuid.New(), uuid.New(), uuid.New(), uuid.New()}

	var wg sync.WaitGroup
	// Writers applying deltas across multiple messages and blocks.
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			msgID := msgIDs[worker%len(msgIDs)]
			seq := int32(worker % 3)
			for i := 0; i < 50; i++ {
				snap, err := asm.ApplyDelta(BlockDelta{
					MessageID: msgID,
					SeqIndex:  seq,
					BlockType: BlockTypeText,
					TextDelta: "x",
					Completed: i == 49,
				})
				if err != nil {
					t.Errorf("ApplyDelta error: %v", err)
					return
				}
				// Mutate returned snapshot fields to verify deep-copy isolation.
				if len(snap.Payload) > 0 {
					snap.Payload[0] = 'X'
				}
				if i%10 == 0 {
					_, _ = asm.GetBlock(msgID, seq)
					_ = asm.MessageBlocks(msgID)
					_ = asm.DirtyCount()
				}
			}
		}(w)
	}

	// Concurrent drainers / flushers.
	for d := 0; d < 4; d++ {
		wg.Add(1)
		go func(drainer int) {
			defer wg.Done()
			for i := 0; i < 30; i++ {
				_ = asm.DrainDirty()
				if i%5 == 0 {
					_ = asm.FlushMessage(msgIDs[drainer%len(msgIDs)])
				}
				if i%11 == 0 {
					_ = asm.FlushAll()
				}
				time.Sleep(time.Millisecond)
			}
		}(d)
	}

	wg.Wait()
	_ = asm.FlushAndEvictMessage(msgIDs[0])
	asm.EvictMessage(msgIDs[1])
}

func TestSSEMalformedCursorAndFormatSafety(t *testing.T) {
	t.Parallel()

	malformed := []string{
		"",
		"   ",
		"+1:abc",
		"-0:abc",
		"9223372036854775808:abc",
		"1:abc\rdef",
		"1:abc\ndef",
	}
	for _, raw := range malformed {
		if _, err := ParseCursor(raw); err == nil {
			t.Fatalf("ParseCursor(%q) expected error, got nil", raw)
		}
	}

	// Multiline pretty-printed Payload must compact to a single SSE data: line.
	ev := SSEEvent{
		ID:        Cursor{Seq: 7, ID: "evt\r\n-inject"},
		Topic:     SessionTopic("s1\nevent: fake"),
		Kind:      "delta\ninjected: true",
		Timestamp: time.Now(),
		Payload:   json.RawMessage("{\n  \"a\": 1,\n  \"b\": \"x\"\n}"),
	}
	if err := ev.Validate(); err == nil {
		t.Fatalf("expected Validate() to reject newline in Topic/Kind/Cursor")
	}
	wire := ev.FormatSSE()
	if !strings.HasSuffix(wire, "\n\n") {
		t.Fatalf("FormatSSE missing double newline: %q", wire)
	}
	lines := strings.Split(strings.TrimSuffix(wire, "\n\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("FormatSSE broke SSE line framing (got %d lines): %q", len(lines), wire)
	}
	if lines[0] != "id: 7:evt-inject" || lines[1] != "event: deltainjected: true" {
		t.Fatalf("FormatSSE failed to sanitize header lines: %+v", lines)
	}

	// Non-JSON payload falls back to encoded JSON string cleanly.
	evBadJSON := SSEEvent{
		ID:      Cursor{Seq: 8, ID: "evt-8"},
		Topic:   WorkspaceBoardTopic("ws-1"),
		Kind:    SSEKindSnapshot,
		Payload: json.RawMessage(`{broken`),
	}
	wireBad := evBadJSON.FormatSSE()
	dataLine := strings.TrimPrefix(strings.Split(strings.TrimSuffix(wireBad, "\n\n"), "\n")[2], "data: ")
	if !json.Valid([]byte(dataLine)) {
		t.Fatalf("FormatSSE produced invalid JSON data line for broken payload: %s", dataLine)
	}
}

func TestSSECursorAndFormatting(t *testing.T) {
	t.Parallel()

	c := Cursor{Seq: 42, ID: "evt-uuid:abc"}
	encoded := c.Encode()
	if encoded != "42:evt-uuid:abc" {
		t.Fatalf("unexpected encoded cursor: %q", encoded)
	}
	parsed, err := ParseCursor(encoded)
	if err != nil {
		t.Fatalf("ParseCursor(%q) error: %v", encoded, err)
	}
	if parsed != c {
		t.Fatalf("ParseCursor round-trip got %+v, want %+v", parsed, c)
	}

	lastIDHeader := FormatLastEventID(c)
	parsedHeader, err := ParseLastEventID(lastIDHeader)
	if err != nil || parsedHeader != c {
		t.Fatalf("Last-Event-ID round-trip failed: got %+v err=%v", parsedHeader, err)
	}
	if _, err := ParseLastEventID("   "); !errors.Is(err, ErrEmptyCursor) {
		t.Fatalf("expected ErrEmptyCursor for blank Last-Event-ID, got %v", err)
	}

	invalidCursors := []string{"42", "42:", ":abc", "-1:abc", "abc:def", "1:bad\nid"}
	for _, s := range invalidCursors {
		if _, err := ParseCursor(s); err == nil {
			t.Fatalf("expected error for invalid cursor %q", s)
		}
	}

	if (Cursor{Seq: 1, ID: "b"}).Compare(Cursor{Seq: 2, ID: "a"}) >= 0 {
		t.Fatalf("expected Seq 1 < Seq 2")
	}

	ts := time.Date(2026, 12, 7, 22, 30, 0, 123456000, time.FixedZone("UTC+8", 8*3600))
	ev := SSEEvent{
		ID:        c,
		Topic:     SessionTopic("sess-1"),
		Kind:      SSEKindDelta,
		Timestamp: ts,
		Payload:   json.RawMessage(`{"text":"hello"}`),
	}
	if err := ev.Validate(); err != nil {
		t.Fatalf("SSEEvent.Validate() unexpected error: %v", err)
	}
	wire := ev.FormatSSE()
	if !strings.HasSuffix(wire, "\n\n") {
		t.Fatalf("SSE wire output must end with double newline: %q", wire)
	}
	lines := strings.Split(strings.TrimSuffix(wire, "\n\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 SSE lines, got %d: %q", len(lines), wire)
	}
	if lines[0] != "id: 42:evt-uuid:abc" {
		t.Fatalf("unexpected id line: %q", lines[0])
	}
	if lines[1] != "event: delta" {
		t.Fatalf("unexpected event line: %q", lines[1])
	}
	if !strings.HasPrefix(lines[2], "data: ") {
		t.Fatalf("unexpected data line: %q", lines[2])
	}

	var decoded struct {
		ID        string          `json:"id"`
		Topic     string          `json:"topic"`
		Kind      string          `json:"kind"`
		Timestamp string          `json:"timestamp"`
		Payload   json.RawMessage `json:"payload"`
	}
	if err := json.Unmarshal([]byte(strings.TrimPrefix(lines[2], "data: ")), &decoded); err != nil {
		t.Fatalf("data JSON invalid: %v", err)
	}
	if decoded.ID != "42:evt-uuid:abc" || decoded.Topic != "session/sess-1" || decoded.Kind != "delta" {
		t.Fatalf("unexpected decoded SSE envelope: %+v", decoded)
	}
	if decoded.Timestamp != "2026-12-07T14:30:00.123456Z" {
		t.Fatalf("unexpected UTC timestamp: %q", decoded.Timestamp)
	}
}

func TestRedactorKeysTruncatedPEMAndMalformedJSON(t *testing.T) {
	t.Parallel()

	// 1. JSON object keys containing credentials/secrets must be redacted.
	keySecretJSON := []byte(`{
		"postgres://admin:secret_pw@db:5432/app": "ok",
		"ghp_1234567890abcdef12345678": {
			"sk-ant-api03-abcdef1234567890_XYZ": "val"
		},
		"safe_key": "a9000000-0000-4000-8000-000000000003"
	}`)
	outKeyJSON, keyFindings := RedactJSON(keySecretJSON)
	if !json.Valid(outKeyJSON) {
		t.Fatalf("RedactJSON produced invalid JSON: %s", string(outKeyJSON))
	}
	if len(keyFindings) != 3 {
		t.Fatalf("expected 3 key findings, got %d: %+v", len(keyFindings), keyFindings)
	}
	outKeyStr := string(outKeyJSON)
	for _, leaked := range []string{"secret_pw", "ghp_1234567890abcdef12345678", "sk-ant-api03-abcdef1234567890_XYZ"} {
		if strings.Contains(outKeyStr, leaked) {
			t.Fatalf("secret key leaked in JSON output: %s", outKeyStr)
		}
	}
	if !strings.Contains(outKeyStr, `"postgres://[REDACTED]@db:5432/app":"ok"`) {
		t.Fatalf("expected redacted URI key preserved, got: %s", outKeyStr)
	}
	if !strings.Contains(outKeyStr, `"safe_key":"a9000000-0000-4000-8000-000000000003"`) {
		t.Fatalf("expected benign key/UUID preserved, got: %s", outKeyStr)
	}

	// 2. Truncated PEM private keys (no closing END line, e.g., 32KB boundary truncation).
	truncPEM := "prefix\n-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEAtruncbody12345"
	outPEM, pemFindings := RedactText(truncPEM)
	if len(pemFindings) != 1 || pemFindings[0].Rule != "pem_private_key" {
		t.Fatalf("expected 1 pem_private_key finding for truncated PEM, got %+v", pemFindings)
	}
	if outPEM != "prefix\n[REDACTED]" || strings.Contains(outPEM, "MIIEowIBAA") {
		t.Fatalf("truncated PEM leaked or unexpected output: %q", outPEM)
	}

	mixedPEM := "-----BEGIN PRIVATE KEY-----\nAAA\n-----END PRIVATE KEY-----\nkeep-me\n-----BEGIN OPENSSH PRIVATE KEY-----\nBBB_TRUNCATED"
	outMixedPEM, mixedFindings := RedactText(mixedPEM)
	if len(mixedFindings) != 2 || outMixedPEM != "[REDACTED]\nkeep-me\n[REDACTED]" {
		t.Fatalf("mixed complete+truncated PEM failed: out=%q findings=%+v", outMixedPEM, mixedFindings)
	}

	// 3. Malformed / truncated JSON fallback with JSON escape normalization.
	malformedEscaped := []byte(`{"k":"\u0073\u006b\u002d\u0061\u006e\u0074\u002dapi03\u002dabcdef1234567890_XYZ","dsn":"postgres:\/\/u\u003asecret_pw@db:5432\/app","nested":"{\"token\":\"ghp_1234567890abcdef12345678\"","pem":"-----BEGIN PRIVATE KEY-----\nMIIEowIBAAKCAQEA`)
	outMalformed, malFindings := RedactJSON(malformedEscaped)
	if len(malFindings) != 4 {
		t.Fatalf("expected 4 findings in malformed escaped JSON, got %d: %+v (out=%s)", len(malFindings), malFindings, string(outMalformed))
	}
	malStr := string(outMalformed)
	for _, leaked := range []string{"abcdef1234567890_XYZ", "secret_pw", "ghp_1234567890abcdef12345678", "MIIEowIBAA"} {
		if strings.Contains(malStr, leaked) {
			t.Fatalf("malformed JSON leaked secret %q: %s", leaked, malStr)
		}
	}

	// Benign malformed JSON (truncated SHAs, UUIDs, clean URLs with escapes) must not false-positive.
	benignMalformed := []byte(`{"sha":"1b5a3f7e8c9d0a1b2c3d4e5f6a7b8c9d0e1f2a3b","uuid":"a9000000\u002d0000-4000-8000-000000000003","url":"https:\/\/api.example.com\/v1\/tasks"`)
	outBenign, benignFindings := RedactJSON(benignMalformed)
	if len(benignFindings) != 0 || string(outBenign) != string(benignMalformed) {
		t.Fatalf("false positive on benign malformed JSON: findings=%+v out=%s", benignFindings, string(outBenign))
	}
}

func TestRedactorOpaqueBearerEnrollmentAndAssignments(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		input  string
		secret string
	}{
		{"opaque_bearer", "Authorization: Bearer A1b2C3d4E5f6G7h8I9j0K_lMnOpQ", "A1b2C3d4E5f6G7h8I9j0K_lMnOpQ"},
		{"local_service_token", "curl -H 'Authorization: Bearer mtIzNDU2Nzg5MGFiY2RlZmdoaWprbG1ub3BxcnN0dXY'", "mtIzNDU2Nzg5MGFiY2RlZmdoaWprbG1ub3BxcnN0dXY"},
		{"mesh_enroll", "enroll with mesh_enroll_AbCdEfGhIjKlMnOpQrStUvWx", "mesh_enroll_AbCdEfGhIjKlMnOpQrStUvWx"},
		{"pgp_private_block", "-----BEGIN PGP PRIVATE KEY BLOCK-----\nYWJjZGVmZ2g=\n-----END PGP PRIVATE KEY BLOCK-----", "YWJjZGVmZ2g="},
		{"env_secret", "AWS_SECRET_ACCESS_KEY=wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"},
		{"password_assignment", "password: hunter2hunter2", "hunter2hunter2"},
		{"client_secret_json", `"client_secret": "s3cr3tV4lue99"`, "s3cr3tV4lue99"},
		{"api_key_header", "X-Api-Key: abcdef1234567890", "abcdef1234567890"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, findings := RedactText(tc.input)
			if len(findings) == 0 {
				t.Fatalf("expected redaction finding for %q", tc.input)
			}
			if strings.Contains(out, tc.secret) {
				t.Fatalf("secret leaked: %q", out)
			}
			if again, findings2 := RedactText(out); again != out || len(findings2) != 0 {
				t.Fatalf("redaction not idempotent: %q findings=%+v", again, findings2)
			}
		})
	}

	benign := []string{
		"Authorization: Bearer <token>",
		"password=[REDACTED]",
		"token=${GITHUB_TOKEN}",
		"the bearer of good news",
		"TOKENIZERS_PARALLELISM=false",
		"maximum_tokens=4096",
		"title=Secret Garden",
	}
	for _, input := range benign {
		if out, findings := RedactText(input); len(findings) != 0 || out != input {
			t.Fatalf("false positive on %q: out=%q findings=%+v", input, out, findings)
		}
	}
}
