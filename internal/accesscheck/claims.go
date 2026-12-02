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
	"encoding/json"
	"errors"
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
	Iss       string `json:"iss"`
	Role      string `json:"ccr:role"`
	AccountID string `json:"ccr:account_id"`
	SessionID string `json:"ccr:session_id"`
	Act       *struct {
		Sub string `json:"sub"`
	} `json:"act"`
}

// ParseClaims checks the claims decode-token printed and returns the session's
// identity. decode-token verifies only the signature and expiry, so the issuer,
// role and account are checked here. No error names a claim's value: a claim
// may hold an email.
func ParseClaims(data []byte) (Identity, error) {
	var c tokenClaims
	if err := json.Unmarshal(data, &c); err != nil {
		return Identity{}, errors.New("the token's claims are not a JSON object")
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
