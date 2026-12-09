// SPDX-License-Identifier: AGPL-3.0-or-later
package imvault

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

// The Imvault key scopes Witmoot uses. Imvault labels them Read, Upload and
// Change on its API keys page.
const (
	ScopeRead   = "read"
	ScopeUpload = "upload"
	ScopeWrite  = "write"
)

// RequiredScopes are the scopes a member's key needs, in the order Imvault
// lists them: Read lists, checks and fetches library images, Upload adds the
// images attached to posts, and Change removes an upload when its post is not
// saved.
var RequiredScopes = []string{ScopeRead, ScopeUpload, ScopeWrite}

// maxReportedScopes bounds the scope list Witmoot will read from /me.
// Imvault declares at most 64.
const maxReportedScopes = 64

// scopeLabel is how Imvault's keys page names a scope.
func scopeLabel(scope string) string {
	switch scope {
	case ScopeRead:
		return "Read"
	case ScopeUpload:
		return "Upload"
	case ScopeWrite:
		return "Change"
	}
	return ""
}

// scopeUse says what Witmoot does with a scope, to finish "Witmoot needs X to".
func scopeUse(scope string) string {
	switch scope {
	case ScopeRead:
		return "show your library and attach your images"
	case ScopeUpload:
		return "add the images you attach to posts"
	case ScopeWrite:
		return "remove an upload when its post is not saved"
	}
	return ""
}

// scopeAction finishes "This Imvault key does not allow".
func scopeAction(scope string) string {
	switch scope {
	case ScopeRead:
		return "reading your Imvault library"
	case ScopeUpload:
		return "uploading images"
	case ScopeWrite:
		return "removing images"
	}
	return "this request"
}

const createFullKey = "create a key with the Read, Upload and Change permissions in Imvault and connect it under Account, Images"

// Account is what Imvault reports about a key's owner and the key.
type Account struct {
	Username string
	// Scopes lists what the key may do. It is nil when Imvault did not
	// report scopes, which means an Imvault older than scopes, whose keys can
	// do everything.
	Scopes []string
	// ScopesReported is false for an Imvault older than scopes.
	ScopesReported bool
}

// Missing returns the required scopes the key lacks, in RequiredScopes order.
// A key from an Imvault that does not report scopes lacks nothing.
func (a Account) Missing() []string {
	if !a.ScopesReported {
		return nil
	}
	held := make(map[string]bool, len(a.Scopes))
	for _, scope := range a.Scopes {
		held[scope] = true
	}
	var missing []string
	for _, scope := range RequiredScopes {
		if !held[scope] {
			missing = append(missing, scope)
		}
	}
	return missing
}

// MissingScopesError refuses a key that lacks scopes Witmoot needs. Its
// message is shown to the member as written.
type MissingScopesError struct {
	Missing []string
}

func (e *MissingScopesError) Error() string {
	labels := make([]string, 0, len(e.Missing))
	uses := make([]string, 0, len(e.Missing))
	for _, scope := range e.Missing {
		labels = append(labels, scopeLabel(scope))
		uses = append(uses, scopeLabel(scope)+" to "+scopeUse(scope))
	}
	noun := "permission"
	if len(labels) > 1 {
		noun = "permissions"
	}
	return "This Imvault key is missing the " + joinWords(labels) + " " + noun + ". Witmoot needs " +
		joinWords(uses) + ". In Imvault, " + createFullKey + "."
}

// ScopeError reports that Imvault refused a request because the key lacks a
// scope. Its message is shown to the member as written.
type ScopeError struct {
	// Scope is the scope Imvault named, or "" when it named none Witmoot
	// recognises.
	Scope string
}

func (e *ScopeError) Error() string {
	return "This Imvault key does not allow " + scopeAction(e.Scope) + "; " + createFullKey + "."
}

// joinWords joins words as "A", "A and B" or "A, B and C".
func joinWords(words []string) string {
	switch len(words) {
	case 0:
		return ""
	case 1:
		return words[0]
	}
	return strings.Join(words[:len(words)-1], ", ") + " and " + words[len(words)-1]
}

// decodeAccount reads /me. A "scopes" member that is present must be an array
// of strings; absent means an Imvault older than scopes.
func decodeAccount(data []byte) (Account, error) {
	var raw struct {
		Username string          `json:"username"`
		Scopes   json.RawMessage `json:"scopes"`
	}
	if err := json.Unmarshal(data, &raw); err != nil || raw.Username == "" {
		return Account{}, ErrUnavailable
	}
	account := Account{Username: raw.Username}
	if raw.Scopes == nil {
		return account, nil
	}
	account.ScopesReported = true
	if bytes.Equal(bytes.TrimSpace(raw.Scopes), []byte("null")) {
		// An Imvault that reports scopes but names none: the key can do
		// nothing Witmoot needs.
		return account, nil
	}
	var scopes []string
	if err := json.Unmarshal(raw.Scopes, &scopes); err != nil || len(scopes) > maxReportedScopes {
		return Account{}, ErrUnavailable
	}
	account.Scopes = scopes
	return account, nil
}

// refusedScope reports whether resp is Imvault refusing a key for lacking a
// scope (RFC 6750 403 insufficient_scope), and returns the error to show.
func refusedScope(resp *http.Response) (*ScopeError, bool) {
	if resp.StatusCode != http.StatusForbidden {
		return nil, false
	}
	for _, value := range resp.Header.Values("WWW-Authenticate") {
		params, ok := bearerParams(value)
		if !ok || params["error"] != "insufficient_scope" {
			continue
		}
		scope := params["scope"]
		if scopeLabel(scope) == "" {
			scope = ""
		}
		return &ScopeError{Scope: scope}, true
	}
	return nil, false
}

// maxChallengeLen bounds a WWW-Authenticate value Witmoot will parse.
const maxChallengeLen = 1024

// bearerParams parses one Bearer challenge's auth-params (RFC 9110 section
// 11.6.1): `Bearer realm="imvault", error="insufficient_scope", scope="write"`.
// It reports false for anything else, including a challenge with another
// scheme, repeated parameters or unbalanced quotes.
func bearerParams(value string) (map[string]string, bool) {
	if len(value) > maxChallengeLen {
		return nil, false
	}
	scheme, rest, _ := strings.Cut(strings.TrimSpace(value), " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return nil, false
	}
	params := map[string]string{}
	for {
		rest = strings.TrimLeft(rest, " \t")
		if rest == "" {
			return params, true
		}
		name, after, ok := strings.Cut(rest, "=")
		name = strings.ToLower(strings.TrimRight(name, " \t"))
		if !ok || !isToken(name) {
			return nil, false
		}
		after = strings.TrimLeft(after, " \t")
		var val string
		if strings.HasPrefix(after, `"`) {
			var b strings.Builder
			i := 1
			closed := false
			for ; i < len(after); i++ {
				c := after[i]
				if c == '\\' && i+1 < len(after) {
					i++
					b.WriteByte(after[i])
					continue
				}
				if c == '"' {
					closed = true
					i++
					break
				}
				b.WriteByte(c)
			}
			if !closed {
				return nil, false
			}
			val, rest = b.String(), after[i:]
		} else {
			end := strings.IndexAny(after, ", \t")
			if end < 0 {
				end = len(after)
			}
			val, rest = after[:end], after[end:]
			if !isToken(val) {
				return nil, false
			}
		}
		if _, repeated := params[name]; repeated {
			return nil, false
		}
		params[name] = val
		rest = strings.TrimLeft(rest, " \t")
		if rest != "" {
			if rest[0] != ',' {
				return nil, false
			}
			rest = rest[1:]
		}
	}
}

// isToken reports whether s is an RFC 9110 token.
func isToken(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0:
		default:
			return false
		}
	}
	return true
}

// ScopeProblem returns the sentence to show a member for err when it is an
// Imvault scope refusal, and false otherwise.
func ScopeProblem(err error) (string, bool) {
	var scope *ScopeError
	if errors.As(err, &scope) {
		return scope.Error(), true
	}
	var missing *MissingScopesError
	if errors.As(err, &missing) {
		return missing.Error(), true
	}
	return "", false
}
