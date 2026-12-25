package app_test

import (
	"context"
	"strings"
	"testing"
)

// Phone numbers: stored encrypted, returned only to their owner, never unique
// while unverified (no enumeration, no squatting), included in the data export.
func TestPhoneNumberPrivacy(t *testing.T) {
	e := setup(t)
	alice, bob := e.user("alice"), e.user("bob")
	const number = "+919876543210"
	save := func(u *user, phone *string, country string) resp {
		in := map[string]any{"username": u.Username, "name": u.Name}
		if phone != nil {
			in["phone"] = *phone
			in["phoneCountry"] = country
		}
		return e.q(u, `mutation($i:ProfileInput!){ upsertProfile(input:$i){ phone phoneCountry headline } }`, map[string]any{"i": in})
	}
	str := func(s string) *string { return &s }
	type prof struct {
		Phone, PhoneCountry *string
		Headline            string
	}
	var p prof

	// Typed with spaces and dashes; stored and returned as E.164.
	e.ok(alice, `mutation($i:ProfileInput!){ upsertProfile(input:$i){ phone phoneCountry } }`, map[string]any{"i": map[string]any{
		"username": alice.Username, "name": alice.Name, "phone": "+91 98765-43210", "phoneCountry": "in"}}, "upsertProfile", &p)
	if p.Phone == nil || *p.Phone != number || p.PhoneCountry == nil || *p.PhoneCountry != "IN" {
		t.Fatalf("owner should read back the normalised number, got %v %v", p.Phone, p.PhoneCountry)
	}

	// Nobody else can read it: not by profile, search, network or followers.
	for _, q := range []string{
		`{ profile(username:"` + alice.Username + `"){ phone phoneCountry } }`,
		`{ search(query:"` + alice.Username + `"){ people { phone phoneCountry } } }`,
		`{ suggestedPeople(page:{first:50}){ items { phone phoneCountry } } }`,
	} {
		r := e.q(bob, q, nil)
		if len(r.Errors) > 0 {
			t.Fatalf("%s: %+v", q, r.Errors)
		}
		for _, raw := range r.Data {
			if strings.Contains(string(raw), "9876543210") || strings.Contains(string(raw), `"IN"`) {
				t.Fatalf("phone leaked to another member via %s: %s", q, raw)
			}
		}
	}

	// At rest: no plaintext anywhere in the row.
	var cipher []byte
	var rowText string
	if err := e.db.QueryRow(context.Background(), `SELECT phone_e164_ciphertext, row_to_json(p)::text FROM profiles p WHERE user_id = $1`, alice.ID).Scan(&cipher, &rowText); err != nil {
		t.Fatal(err)
	}
	if len(cipher) < 30 || strings.Contains(string(cipher), "9876543210") || strings.Contains(rowText, "9876543210") {
		t.Fatalf("phone number is not encrypted at rest")
	}

	// A second member may store the same number (unverified numbers are not
	// unique, so this cannot be used to find out who is registered).
	if r := save(bob, str(number), "IN"); len(r.Errors) > 0 {
		t.Fatalf("same unverified number on a second account must be accepted: %+v", r.Errors)
	}

	// Copying Alice's ciphertext onto Bob's row must not decrypt for Bob.
	if _, err := e.db.Exec(context.Background(), `UPDATE profiles SET phone_e164_ciphertext = $2 WHERE user_id = $1`, bob.ID, cipher); err != nil {
		t.Fatal(err)
	}
	e.ok(bob, `{ myProfile { phone phoneCountry } }`, nil, "myProfile", &p)
	if p.Phone != nil {
		t.Fatalf("a ciphertext moved to another account must not open, got %q", *p.Phone)
	}

	// Omitting the field keeps the number; other fields still update.
	e.ok(alice, `mutation($i:ProfileInput!){ upsertProfile(input:$i){ phone phoneCountry headline } }`, map[string]any{"i": map[string]any{
		"username": alice.Username, "name": alice.Name, "headline": "new headline"}}, "upsertProfile", &p)
	if p.Phone == nil || *p.Phone != number || p.Headline != "new headline" {
		t.Fatalf("omitting phone must keep it: %v", p.Phone)
	}

	// Invalid input is a field error, not a stored value.
	for _, bad := range []string{"12345", "+0123456789", "+1415555012345678", "+91abc", "tel:+919876543210"} {
		if r := save(alice, str(bad), "IN"); r.kind() != "validation" {
			t.Fatalf("%q should be rejected, got %q", bad, r.kind())
		}
	}
	if r := save(alice, str(number), "India"); r.kind() != "validation" {
		t.Fatalf("bad country should be rejected, got %q", r.kind())
	}

	// Export contains the readable number for its owner.
	var export string
	e.ok(alice, `{ exportMyData }`, nil, "exportMyData", &export)
	if !strings.Contains(export, number) {
		t.Fatalf("export should include the owner's phone number")
	}

	// Empty string removes it.
	e.ok(alice, `mutation($i:ProfileInput!){ upsertProfile(input:$i){ phone phoneCountry } }`, map[string]any{"i": map[string]any{
		"username": alice.Username, "name": alice.Name, "phone": ""}}, "upsertProfile", &p)
	if p.Phone != nil || p.PhoneCountry != nil {
		t.Fatalf("empty phone must remove the number")
	}
	record(t, map[string]any{"encryptedAtRest": true, "ownerOnly": true, "uniqueWhenUnverified": false})
}
