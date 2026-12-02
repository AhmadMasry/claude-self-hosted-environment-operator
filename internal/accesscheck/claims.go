/*
Copyright 2026 Ahmad Masry.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package accesscheck is the access check a protected fixed fleet or warm pool
// runs in place of Claude: it verifies the session's identity, decides with
// the environment's access list, records the pod's account in its lock, and
// then starts Claude or refuses.
package accesscheck

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
)

// accountID is the tagged account ID, as internal/authz accepts it.
var accountID = regexp.MustCompile(`^user_[A-Za-z0-9_-]{1,128}$`)

// Identity is who a verified session belongs to.
type Identity struct {
	// AccountID is the session creator's tagged account ID. It is empty for
	// a session an agent created.
	AccountID string
	SessionID string
}

// tokenClaims holds the only claims the check reads. It has no field for an
// email, so act.email is never decoded.
type tokenClaims struct {
	Iss       string
	Role      string
	AccountID string
	SessionID string
	Act       *actClaim
}

type actClaim struct {
	Sub string
}

var (
	errClaimsNotObject = errors.New("the token's claims are not a JSON object")
	errClaimRepeated   = errors.New("the token repeats a claim the access check reads")
)

// ParseClaims checks the claims decode-token printed and returns the session's
// identity. decode-token verifies only the signature and expiry, so the issuer,
// role and account are checked here. No error names a claim's value: a claim
// may hold an email.
func ParseClaims(data []byte) (Identity, error) {
	var c tokenClaims
	var act json.RawMessage
	if err := readObject(data, map[string]any{
		"iss":            &c.Iss,
		"ccr:role":       &c.Role,
		"ccr:account_id": &c.AccountID,
		"ccr:session_id": &c.SessionID,
		"act":            &act,
	}); err != nil {
		return Identity{}, err
	}
	if act != nil && string(act) != "null" {
		c.Act = &actClaim{}
		if err := readObject(act, map[string]any{"sub": &c.Act.Sub}); err != nil {
			return Identity{}, err
		}
	}
	switch {
	case c.Iss != "ccr":
		return Identity{}, errors.New("the token's issuer is not ccr")
	case c.Role != "session_worker":
		return Identity{}, errors.New("the token's role is not session_worker")
	case c.Act == nil:
		return Identity{}, errors.New("the token has no act claim")
	}
	if strings.HasPrefix(c.Act.Sub, "agent:") {
		if c.AccountID != "" {
			return Identity{}, errors.New("the token of an agent session names an account")
		}
		return Identity{SessionID: c.SessionID}, nil
	}
	user, ok := strings.CutPrefix(c.Act.Sub, "user:")
	switch {
	case !ok:
		return Identity{}, errors.New("the token's act.sub is neither a user nor an agent")
	case !accountID.MatchString(c.AccountID):
		return Identity{}, errors.New("the token's account ID is not a tagged account ID")
	case c.AccountID != user:
		return Identity{}, errors.New("the token's account ID differs from its act.sub")
	}
	return Identity{AccountID: c.AccountID, SessionID: c.SessionID}, nil
}

// readObject reads one JSON object and decodes the value of each key named in
// fields into its target. Keys match exactly, case included; any other key's
// value is skipped without being decoded. A key of fields that appears twice
// is an error, reported once the whole object has been read, so that input
// that is not a JSON object is reported as such.
func readObject(data []byte, fields map[string]any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return errClaimsNotObject
	}
	seen := make(map[string]bool, len(fields))
	repeated := false
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return errClaimsNotObject
		}
		key, _ := tok.(string)
		var skip json.RawMessage
		target, read := fields[key]
		switch {
		case !read:
			target = &skip
		case seen[key]:
			repeated = true
			target = &skip
		default:
			seen[key] = true
		}
		if err := dec.Decode(target); err != nil {
			return errClaimsNotObject
		}
	}
	if _, err := dec.Token(); err != nil {
		return errClaimsNotObject
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errClaimsNotObject
	}
	if repeated {
		return errClaimRepeated
	}
	return nil
}
