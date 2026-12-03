// Package handles holds the pure rules for paymail-style handles: what is a
// valid handle, which handles are reserved, and the skeleton that decides
// whether two handles look alike.
package handles

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
	"unicode/utf8"
)

// BRFC ids of the two capabilities this server publishes. BRFCID derives them.
const (
	BRFCLookup        = "0ace65da5987"
	BRFCReverseLookup = "43dcf83ddc5f"
)

// BRFCID is the paymail BRFC id: double SHA-256 of title+author+version,
// byte-reversed, hex, first 12 characters.
func BRFCID(title, author, version string) string {
	s := strings.TrimSpace(title) + strings.TrimSpace(author) + strings.TrimSpace(version)
	h1 := sha256.Sum256([]byte(s))
	h2 := sha256.Sum256(h1[:])
	for i, j := 0, len(h2)-1; i < j; i, j = i+1, j-1 {
		h2[i], h2[j] = h2[j], h2[i]
	}
	return hex.EncodeToString(h2[:])[:12]
}

// Validate's errors.
var (
	// ErrInvalidHandle reports a handle outside the allowed syntax: 3 to 32
	// characters of [a-z0-9._-], starting and ending with a letter or digit.
	ErrInvalidHandle = errors.New("invalid handle")
	// ErrReservedHandle reports a handle that folds to the skeleton of a
	// reserved name such as admin or support.
	ErrReservedHandle = errors.New("reserved handle")
)

// handleRE admits 1-32 characters, starting and ending with a letter or digit:
// the app sells handles down to one character (the len1 and len2 tiers).
var handleRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9._-]{0,30}[a-z0-9])?$`)

var reserved = []string{
	"admin", "administrator", "root", "support", "help", "postmaster", "abuse",
	"security", "info", "available", "api", "bsvalias", "system", "official", "noreply",
}

var reservedSkeletons = func() map[string]bool {
	m := make(map[string]bool, len(reserved))
	for _, r := range reserved {
		m[Skeleton(r)] = true
	}
	return m
}()

// Validate reports whether handle may be registered at all. It does not look
// at what is already registered.
func Validate(handle string) error {
	if !handleRE.MatchString(handle) {
		return ErrInvalidHandle
	}
	if reservedSkeletons[Skeleton(handle)] {
		return ErrReservedHandle
	}
	return nil
}

var (
	separators = strings.NewReplacer(".", "", "_", "", "-", "")
	multiFold  = strings.NewReplacer("rn", "m", "vv", "w")
	singleFold = strings.NewReplacer("0", "o", "1", "l", "i", "l", "5", "s", "2", "z", "8", "b")
)

// shortSkeleton is the longest folded handle that keeps its repeated
// characters. At that length a repeat is plain to see (a, aa and aaa are three
// handles, and the most expensive ones), so it does not make a look-alike.
const shortSkeleton = 3

// Skeleton folds s to the form under which look-alike handles collide. It
// accepts any string, including a partial search query, and may return "".
// Runs of one character fold to one (deggen is degen), except in a skeleton
// of shortSkeleton characters or fewer, which keeps them.
// It is a fold, not a sanitizer: every character it does not fold away is
// preserved, so a caller that builds a regex from the result must escape it
// with regexp.QuoteMeta first. Folding is ASCII-only, so a non-ASCII query
// yields a skeleton that matches nothing stored (Validate rejects non-ASCII
// handles outright).
func Skeleton(s string) string {
	s = strings.ToLower(s)
	s = separators.Replace(s)
	s = multiFold.Replace(s)
	s = singleFold.Replace(s)
	keepRuns := utf8.RuneCountInString(s) <= shortSkeleton
	var b strings.Builder
	var last rune = -1
	for _, r := range s {
		if keepRuns || r != last {
			b.WriteRune(r)
		}
		last = r
	}
	return b.String()
}

// TopTier is the longest length with a price tier of its own; every longer
// handle shares it.
const TopTier = 7

// Tier is a paid handle's price tier: its length, capped at TopTier. The store
// products are named after it (handle.len<N>).
func Tier(handle string) int {
	return min(max(len(handle), 1), TopTier)
}

var (
	generatedRE  = regexp.MustCompile(`^([a-z]+)[0-9]{2}$`)
	adjectiveSet = setOf(adjectives)
	animalSet    = setOf(animals)
)

func setOf(words []string) map[string]bool {
	m := make(map[string]bool, len(words))
	for _, w := range words {
		m[w] = true
	}
	return m
}

// IsGenerated reports whether handle has the exact shape of a handle the app
// generates for free: <adjective><animal><two digits>, from the word lists in
// words.go. It mirrors isGeneratedPattern in the wallet's
// src/handles/generator.ts, which also refuses to sell a name of this shape, so
// the free namespace and the paid one never overlap. Every other handle is paid.
func IsGenerated(handle string) bool {
	m := generatedRE.FindStringSubmatch(strings.ToLower(handle))
	if m == nil {
		return false
	}
	letters := m[1]
	for i := 1; i < len(letters); i++ {
		if adjectiveSet[letters[:i]] && animalSet[letters[i:]] {
			return true
		}
	}
	return false
}
