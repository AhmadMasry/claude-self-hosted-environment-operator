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
