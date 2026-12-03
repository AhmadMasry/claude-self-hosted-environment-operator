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

package accesscheck

import (
	"reflect"
	"strings"
	"testing"
)

const (
	alice   = "user_01EXAMPLE0000000000000001"
	bob     = "user_01EXAMPLE0000000000000002"
	session = "cse_01EXAMPLE0000000000000001"
)

// claims builds a decode-token output. Keys set to "" are left out.
func claims(iss, role, account, sub string) []byte {
	var parts []string
	add := func(k, v string) {
		if v != "" {
			parts = append(parts, `"`+k+`":"`+v+`"`)
		}
	}
	add("iss", iss)
	add("ccr:role", role)
	add("ccr:account_id", account)
	add("ccr:session_id", session)
	if sub != "" {
		parts = append(parts, `"act":{"sub":"`+sub+`"}`)
	}
	return []byte("{" + strings.Join(parts, ",") + "}")
}

func TestParseClaims(t *testing.T) {
	cases := []struct {
		name    string
		data    []byte
		want    Identity
		wantErr bool
	}{
		{name: "user session",
			data: claims("ccr", "session_worker", alice, "user:"+alice),
			want: Identity{AccountID: alice, SessionID: session}},
		{name: "email and unknown claims are ignored",
			data: []byte(`{"iss":"ccr","ccr:role":"session_worker","ccr:account_id":"` + alice +
				`","ccr:session_id":"` + session + `","aud":"env_x","exp":1,"ccr:other":{"a":1},` +
				`"act":{"sub":"user:` + alice + `","email":"person@example.com","name":"x"}}`),
			want: Identity{AccountID: alice, SessionID: session}},
		{name: "agent session",
			data: claims("ccr", "session_worker", "", "agent:svc_1"),
			want: Identity{SessionID: session}},
		{name: "agent session with an account",
			data:    claims("ccr", "session_worker", alice, "agent:svc_1"),
			wantErr: true},
		{name: "other issuer",
			data:    claims("other", "session_worker", alice, "user:"+alice),
			wantErr: true},
		{name: "no issuer",
			data:    claims("", "session_worker", alice, "user:"+alice),
			wantErr: true},
		{name: "other role",
			data:    claims("ccr", "environment_runner", alice, "user:"+alice),
			wantErr: true},
		{name: "account differs from act.sub",
			data:    claims("ccr", "session_worker", bob, "user:"+alice),
			wantErr: true},
		{name: "user session without an account",
			data:    claims("ccr", "session_worker", "", "user:"+alice),
			wantErr: true},
		{name: "account does not match the pattern",
			data:    claims("ccr", "session_worker", "acct_1", "user:acct_1"),
			wantErr: true},
		{name: "no act",
			data:    claims("ccr", "session_worker", alice, ""),
			wantErr: true},
		{name: "act.sub with another prefix",
			data:    claims("ccr", "session_worker", alice, "svc:"+alice),
			wantErr: true},
		{name: "not JSON",
			data:    []byte("not-a-real-token-output"),
			wantErr: true},
		{name: "JSON but not an object",
			data:    []byte(`["ccr"]`),
			wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseClaims(tc.data)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("want an error, got %+v", got)
				}
				if got != (Identity{}) {
					t.Fatalf("an error must come with a zero Identity, got %+v", got)
				}
				for _, v := range []string{alice, bob, "svc_1", "acct_1", "other", "environment_runner", "not-a-real"} {
					if strings.Contains(err.Error(), v) {
						t.Fatalf("error %q contains the claim value %q", err, v)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %+v want %+v", got, tc.want)
			}
		})
	}
}

// The errors TestParseClaimsExactKeys expects.
const (
	errRepeatedClaim = "the token repeats a claim the access check reads"
	errNotObject     = "the token's claims are not a JSON object"
)

// TestParseClaimsExactKeys proves the check reads each claim by its exact
// name, once: a key in another case is another key, and a claim the check
// reads that appears twice at its level is rejected.
func TestParseClaimsExactKeys(t *testing.T) {
	const (
		role    = `"ccr:role":"session_worker"`
		sess    = `"ccr:session_id":"` + session + `"`
		account = `"ccr:account_id":"` + alice + `"`
		act     = `"act":{"sub":"user:` + alice + `"}`
	)
	obj := func(parts ...string) []byte { return []byte("{" + strings.Join(parts, ",") + "}") }
	user := Identity{AccountID: alice, SessionID: session}
	cases := []struct {
		name    string
		data    []byte
		want    Identity
		wantErr string
	}{
		{name: "user token",
			data: obj(`"iss":"ccr"`, role, account, sess, act),
			want: user},
		{name: "agent token",
			data: obj(`"iss":"ccr"`, role, sess, `"act":{"sub":"agent:svc_1"}`),
			want: Identity{SessionID: session}},
		{name: "ISS in place of iss",
			data:    obj(`"ISS":"ccr"`, role, account, sess, act),
			wantErr: "the token's issuer is not ccr"},
		{name: "iss twice, ccr first",
			data:    obj(`"iss":"ccr"`, `"iss":"other"`, role, account, sess, act),
			wantErr: errRepeatedClaim},
		{name: "iss twice, ccr last",
			data:    obj(`"iss":"other"`, `"iss":"ccr"`, role, account, sess, act),
			wantErr: errRepeatedClaim},
		{name: "iss twice, the escaped one first",
			data:    obj(`"\u0069ss":"ccr"`, `"iss":"other"`, role, account, sess, act),
			wantErr: errRepeatedClaim},
		{name: "iss twice, the escaped one last",
			data:    obj(`"iss":"other"`, `"\u0069ss":"ccr"`, role, account, sess, act),
			wantErr: errRepeatedClaim},
		{name: "iss written with an escape alone",
			data: obj(`"\u0069ss":"ccr"`, role, account, sess, act),
			want: user},
		{name: "ccr:account_id twice",
			data:    obj(`"iss":"ccr"`, role, account, `"ccr:account_id":"`+bob+`"`, sess, act),
			wantErr: errRepeatedClaim},
		{name: "act twice",
			data:    obj(`"iss":"ccr"`, role, account, sess, `"act":{"sub":"user:`+bob+`"}`, act),
			wantErr: errRepeatedClaim},
		{name: "sub twice inside act",
			data:    obj(`"iss":"ccr"`, role, account, sess, `"act":{"sub":"user:`+alice+`","sub":"user:`+bob+`"}`),
			wantErr: errRepeatedClaim},
		{name: "Act beside a valid act is ignored",
			data: obj(`"iss":"ccr"`, role, account, sess, `"Act":{"sub":"user:`+bob+`"}`, act),
			want: user},
		{name: "an unknown key repeated is ignored",
			data: obj(`"iss":"ccr"`, role, account, sess, `"aud":"env_x"`, `"aud":"env_y"`, act),
			want: user},
		{name: "iss of the wrong type",
			data:    obj(`"iss":1`, role, account, sess, act),
			wantErr: errNotObject},
		{name: "act of the wrong type",
			data:    obj(`"iss":"ccr"`, role, account, sess, `"act":"user:`+alice+`"`),
			wantErr: errNotObject},
		{name: "act null",
			data:    obj(`"iss":"ccr"`, role, account, sess, `"act":null`),
			wantErr: "the token has no act claim"},
		{name: "trailing data",
			data:    append(obj(`"iss":"ccr"`, role, account, sess, act), `{}`...),
			wantErr: errNotObject},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseClaims(tc.data)
			if tc.wantErr != "" {
				if err == nil || err.Error() != tc.wantErr {
					t.Fatalf("error %v, want %q (identity %+v)", err, tc.wantErr, got)
				}
				if got != (Identity{}) {
					t.Fatalf("an error must come with a zero Identity, got %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %+v want %+v", got, tc.want)
			}
		})
	}
}

// TestClaimsHaveNoEmailField proves the decoded claims cannot hold an email:
// no field of the struct ParseClaims decodes into, at any depth, is one.
func TestClaimsHaveNoEmailField(t *testing.T) {
	var walk func(reflect.Type)
	walk = func(typ reflect.Type) {
		for typ.Kind() == reflect.Pointer {
			typ = typ.Elem()
		}
		if typ.Kind() != reflect.Struct {
			return
		}
		for f := range typ.Fields() {
			if strings.Contains(strings.ToLower(f.Name+" "+f.Tag.Get("json")), "email") {
				t.Fatalf("field %s of %s can hold an email", f.Name, typ)
			}
			walk(f.Type)
		}
	}
	walk(reflect.TypeFor[tokenClaims]())
}
