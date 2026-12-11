// Package i18n resolves and renders the desktop UI's user-visible strings.
//
// Locale detection order is AGENT_MESH_LANG, the persisted desktop locale,
// LANG/LC_ALL, then English. Catalogs are namespace-dot keyed Go maps; the UI
// must render labels through T so a locale switch changes every screen.
package i18n

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
)

const (
	// ZhCN is Simplified Chinese.
	ZhCN = "zh-CN"
	// En is English.
	En = "en"
	// DefaultLocale is used when nothing else resolves.
	DefaultLocale = En
)

var (
	mu      sync.RWMutex
	current = DefaultLocale
)

// catalogFor returns the catalog for a normalized locale.
func catalogFor(locale string) map[string]string {
	if locale == ZhCN {
		return catalogZhCN
	}
	return catalogEn
}

// normalize maps a POSIX or BCP-47 language tag to a supported catalog locale.
// It returns "" when the tag is not supported.
func normalize(tag string) string {
	tag = strings.ToLower(strings.TrimSpace(tag))
	if tag == "" {
		return ""
	}
	// Strip an encoding suffix (zh_CN.UTF-8) and split the region/modifier.
	if i := strings.IndexAny(tag, ".@"); i >= 0 {
		tag = tag[:i]
	}
	parts := strings.FieldsFunc(tag, func(r rune) bool { return r == '-' || r == '_' })
	if len(parts) == 0 {
		return ""
	}
	switch parts[0] {
	case "zh":
		return ZhCN
	case "en":
		return En
	}
	return ""
}

// Detect resolves the startup locale. The optional persisted argument is the
// locale saved in the desktop config (from --lang or a previous save).
func Detect(persisted ...string) string {
	if v := normalize(os.Getenv("AGENT_MESH_LANG")); v != "" {
		return v
	}
	if len(persisted) > 0 {
		if v := normalize(persisted[0]); v != "" {
			return v
		}
	}
	for _, key := range []string{"LC_ALL", "LANG"} {
		if v := normalize(os.Getenv(key)); v != "" {
			return v
		}
	}
	return DefaultLocale
}

// SetLocale activates locale. It accepts supported tags such as "zh", "zh-CN",
// "zh_CN.UTF-8" and "en"; unsupported or empty tags return an error.
func SetLocale(locale string) error {
	normalized := normalize(locale)
	if normalized == "" {
		return fmt.Errorf("i18n: unsupported locale %q (supported: %s, %s)", locale, ZhCN, En)
	}
	mu.Lock()
	current = normalized
	mu.Unlock()
	return nil
}

// Current returns the active locale.
func Current() string {
	mu.RLock()
	defer mu.RUnlock()
	return current
}

// Supported reports whether locale maps to a catalog.
func Supported(locale string) bool { return normalize(locale) != "" }

// T renders key in the active locale. Missing keys return the key itself so a
// gap is visible instead of blank UI. args are formatted with fmt.Sprintf.
func T(key string, args ...any) string {
	mu.RLock()
	locale := current
	mu.RUnlock()
	msg, ok := catalogFor(locale)[key]
	if !ok {
		msg = catalogFor(DefaultLocale)[key]
	}
	if !ok || msg == "" {
		return key
	}
	if len(args) == 0 {
		return msg
	}
	return fmt.Sprintf(msg, args...)
}

// HasKey reports whether key exists in the active locale's catalog.
func HasKey(key string) bool {
	mu.RLock()
	defer mu.RUnlock()
	_, ok := catalogFor(current)[key]
	return ok
}

// Keys returns the active locale's keys in sorted order.
func Keys() []string {
	mu.RLock()
	defer mu.RUnlock()
	return sortedKeys(catalogFor(current))
}

func sortedKeys(catalog map[string]string) []string {
	keys := make([]string, 0, len(catalog))
	for key := range catalog {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
