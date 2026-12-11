package i18n

import (
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"
)

var placeholderRE = regexp.MustCompile(`%(?:\[[0-9]+\])?[+#0\- 0-9.*]*[a-zA-Z]`)

func placeholders(msg string) []string {
	msg = strings.ReplaceAll(msg, "%%", "")
	raw := placeholderRE.FindAllString(msg, -1)
	sort.Strings(raw)
	return raw
}

func TestCatalogsHaveIdenticalKeys(t *testing.T) {
	zh := sortedKeys(catalogZhCN)
	en := sortedKeys(catalogEn)
	if len(zh) != len(en) {
		t.Fatalf("key counts differ: zh-CN=%d en=%d", len(zh), len(en))
	}
	for i := range zh {
		if zh[i] != en[i] {
			t.Fatalf("key mismatch at %d: zh-CN=%q en=%q", i, zh[i], en[i])
		}
	}
}

func TestCatalogValuesAreNotEmpty(t *testing.T) {
	for name, catalog := range map[string]map[string]string{ZhCN: catalogZhCN, En: catalogEn} {
		for _, key := range sortedKeys(catalog) {
			if catalog[key] == "" {
				t.Errorf("%s: %q has an empty value", name, key)
			}
		}
	}
}

func TestCatalogPlaceholdersMatch(t *testing.T) {
	for _, key := range sortedKeys(catalogZhCN) {
		zh := placeholders(catalogZhCN[key])
		en := placeholders(catalogEn[key])
		if len(zh) != len(en) {
			t.Errorf("%q placeholder count differs: zh-CN=%v en=%v", key, zh, en)
			continue
		}
		for i := range zh {
			if zh[i] != en[i] {
				t.Errorf("%q placeholder %d differs: zh-CN=%q en=%q", key, i, zh[i], en[i])
			}
		}
	}
}

func TestTInterpolates(t *testing.T) {
	if err := SetLocale(En); err != nil {
		t.Fatal(err)
	}
	if got := T("board.cardCount", FormatNumber(3)); got != "3 cards" {
		t.Fatalf("en count = %q", got)
	}
	if err := SetLocale(ZhCN); err != nil {
		t.Fatal(err)
	}
	if got := T("board.cardCount", FormatNumber(3)); got != "3 张卡片" {
		t.Fatalf("zh count = %q", got)
	}
	if got := T("missing.key"); got != "missing.key" {
		t.Fatalf("missing key = %q, want the key itself", got)
	}
	if err := SetLocale(En); err != nil {
		t.Fatal(err)
	}
}

func TestDetectPrecedence(t *testing.T) {
	t.Setenv("AGENT_MESH_LANG", "zh-TW")
	t.Setenv("LANG", "en_US.UTF-8")
	t.Setenv("LC_ALL", "en_US.UTF-8")
	if got := Detect("en"); got != ZhCN {
		t.Fatalf("env must win: %q", got)
	}

	t.Setenv("AGENT_MESH_LANG", "")
	if got := Detect("zh_CN.UTF-8"); got != ZhCN {
		t.Fatalf("persisted must win over LANG: %q", got)
	}

	if got := Detect(""); got != En {
		t.Fatalf("LANG fallback: %q", got)
	}

	t.Setenv("LANG", "zh_CN.UTF-8")
	t.Setenv("LC_ALL", "")
	if got := Detect(""); got != ZhCN {
		t.Fatalf("zh LANG fallback: %q", got)
	}

	t.Setenv("LANG", "C")
	if got := Detect(""); got != En {
		t.Fatalf("unsupported LANG must fall back to en: %q", got)
	}
}

func TestSetLocaleRejectsUnsupported(t *testing.T) {
	before := Current()
	if err := SetLocale("fr"); err == nil {
		t.Fatal("fr must be rejected")
	}
	if Current() != before {
		t.Fatalf("failed SetLocale changed locale to %q", Current())
	}
}

func TestFormatHelpers(t *testing.T) {
	ts := time.Date(2026, 1, 2, 15, 4, 5, 0, time.Local)
	if err := SetLocale(ZhCN); err != nil {
		t.Fatal(err)
	}
	if got := FormatShortDateTime(ts); got != "01-02 15:04" {
		t.Fatalf("zh short datetime = %q", got)
	}
	if got := FormatTimeOfDay(ts); got != "15:04:05" {
		t.Fatalf("zh time = %q", got)
	}
	if got := FormatNumber(1234567); got != "1,234,567" {
		t.Fatalf("number = %q", got)
	}

	if err := SetLocale(En); err != nil {
		t.Fatal(err)
	}
	if got := FormatShortDateTime(ts); got != "Jan 2 15:04" {
		t.Fatalf("en short datetime = %q", got)
	}
	if got := FormatTimeOfDay(ts); got != "3:04:05 PM" {
		t.Fatalf("en time = %q", got)
	}
	if got := FormatRelative(ts.Add(-90*time.Minute), ts); got != "1 hours ago" {
		t.Fatalf("relative = %q", got)
	}
	if got := JoinSentence([]string{"a", "b"}); got != "a, b." {
		t.Fatalf("join = %q", got)
	}
}

func TestKeysMatchesCatalog(t *testing.T) {
	if err := SetLocale(En); err != nil {
		t.Fatal(err)
	}
	keys := Keys()
	if len(keys) != len(catalogEn) {
		t.Fatalf("Keys() = %d, catalog = %d", len(keys), len(catalogEn))
	}
	if !HasKey("nav.board") || HasKey("nav.nope") {
		t.Fatal("HasKey disagrees with the catalog")
	}
}
