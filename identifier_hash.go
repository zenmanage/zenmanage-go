package zenmanage

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// identifierHashAlgorithm is the one algorithm this release can match. Its name
// covers the whole function: SHA-256 of the UTF-8 bytes of salt + ":" +
// identifier, written as 64 lowercase hex characters.
const identifierHashAlgorithm = "sha256"

// IdentifierHash is the marker a rules file carries when the identifiers of its
// context and segment rules are digests, not the identifiers themselves.
//
// The salt is public: it is in every payload of the environment, so hashing
// keeps the list of targeted identifiers from being read, but doesn't stop
// anyone confirming an identifier they already have.
type IdentifierHash struct {
	// Algorithm names the hash function. Anything but "sha256" is unknown to
	// this release.
	Algorithm string `json:"algorithm,omitempty"`
	// Salt is text, used as it arrived. It is empty when the payload had none, or
	// had one that isn't a string.
	Salt string `json:"salt,omitempty"`
}

// UnmarshalJSON reads the marker and never fails: a marker this release can't
// use is still a marker, and its context and segment rules then match nothing.
// It must not fail the rules file, whose attribute rules and rollouts still work.
func (h *IdentifierHash) UnmarshalJSON(data []byte) error {
	*h = IdentifierHash{}
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil
	}
	if algorithm, ok := fields["algorithm"].(string); ok {
		h.Algorithm = algorithm
	}
	if salt, ok := fields["salt"].(string); ok {
		h.Salt = salt
	}
	return nil
}

// usable reports whether this release can hash an identifier the way the file did.
func (h *IdentifierHash) usable() bool {
	return h != nil && h.Algorithm == identifierHashAlgorithm && h.Salt != ""
}

// digest returns the digest of an identifier: lowercase hex of
// SHA-256(salt + ":" + identifier). The identifier is hashed as the caller gave
// it, with no trimming, case folding or normalization.
func (h *IdentifierHash) digest(identifier string) string {
	sum := sha256.Sum256([]byte(h.Salt + ":" + identifier))
	return hex.EncodeToString(sum[:])
}

// identifierMatcher compares a context's identifier with the identifiers a rule
// lists. It is built once per evaluation, from the marker of the rules file in
// use, so the identifier is hashed at most once and never kept across a change
// of salt.
type identifierMatcher struct {
	marker *IdentifierHash
	raw    string
	hashed string
	done   bool
}

func newIdentifierMatcher(marker *IdentifierHash, identifier string) *identifierMatcher {
	return &identifierMatcher{marker: marker, raw: identifier}
}

// matchable reports whether identifiers can be compared at all. Without a marker
// they are compared as they are. With a marker this release can't use, there is
// nothing to compare: guessing at raw comparison would serve the wrong values.
func (m *identifierMatcher) matchable() bool {
	return m.marker == nil || m.marker.usable()
}

// identifier returns what a rule's listed identifiers are compared with: the
// context's identifier, or its digest when the file carries a usable marker.
func (m *identifierMatcher) identifier() string {
	if m.marker == nil {
		return m.raw
	}
	if !m.done {
		m.hashed = m.marker.digest(m.raw)
		m.done = true
	}
	return m.hashed
}
