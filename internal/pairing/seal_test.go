package pairing

import (
	"crypto/ecdh"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"testing"
)

// vector is testdata/seal-vector.json — the portal's sealer reproduces it from the
// same inputs (its `pairing-seal.test.ts`), so a drift on
// either side of the scheme fails a test on that side.
type vector struct {
	RecipientPrivateKey string `json:"recipientPrivateKey"`
	RecipientPublicKey  string `json:"recipientPublicKey"`
	Binding             struct {
		PairingID string `json:"pairingId"`
		AgentID   string `json:"agentId"`
		OrgSlug   string `json:"orgSlug"`
		AgentSlug string `json:"agentSlug"`
		// OrganizationID is the second binding's fifth line (#3426).
		OrganizationID string `json:"organizationId"`
	} `json:"binding"`
	Plaintext string `json:"plaintext"`
	Sealed    Sealed `json:"sealed"`
}

func (v vector) binding() Binding {
	return Binding{PairingID: v.Binding.PairingID, AgentID: v.Binding.AgentID, OrgSlug: v.Binding.OrgSlug, AgentSlug: v.Binding.AgentSlug, OrganizationID: v.Binding.OrganizationID}
}

func loadVector(t *testing.T) (vector, *ecdh.PrivateKey) {
	t.Helper()
	return loadVectorFile(t, "testdata/seal-vector.json")
}

func loadVectorFile(t *testing.T, path string) (vector, *ecdh.PrivateKey) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var v vector
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	priv, err := base64.RawURLEncoding.DecodeString(v.RecipientPrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ecdh.X25519().NewPrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return v, key
}

func TestTheSharedVectorOpensToItsPlaintext(t *testing.T) {
	v, key := loadVector(t)
	if PublicKey(key) != v.RecipientPublicKey {
		t.Fatalf("the vector's public key is not its private key's: %s", PublicKey(key))
	}
	got, err := Open(v.Sealed, key, v.binding())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if got != v.Plaintext {
		t.Fatalf("opened %q, want the vector's plaintext", got)
	}
}

func TestASealOpensOnlyForItsPairingAndItsKey(t *testing.T) {
	v, key := loadVector(t)
	other, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	tampered := v.Sealed
	body, _ := base64.RawURLEncoding.DecodeString(tampered.Ciphertext)
	body[0] ^= 0x01
	tampered.Ciphertext = base64.RawURLEncoding.EncodeToString(body)
	wrongAlg := v.Sealed
	wrongAlg.Alg = "rot13"
	for name, attempt := range map[string]func() (string, error){
		"another pairing": func() (string, error) {
			b := v.binding()
			b.PairingID = "00000000-0000-4000-8000-000000000000"
			return Open(v.Sealed, key, b)
		},
		"another agent": func() (string, error) {
			b := v.binding()
			b.AgentID = "00000000-0000-4000-8000-000000000000"
			return Open(v.Sealed, key, b)
		},
		"another org": func() (string, error) {
			b := v.binding()
			b.OrgSlug = "evil"
			return Open(v.Sealed, key, b)
		},
		"another agent slug": func() (string, error) {
			b := v.binding()
			b.AgentSlug = "archer"
			return Open(v.Sealed, key, b)
		},
		"another key":     func() (string, error) { return Open(v.Sealed, other, v.binding()) },
		"a tampered body": func() (string, error) { return Open(tampered, key, v.binding()) },
		"another scheme":  func() (string, error) { return Open(wrongAlg, key, v.binding()) },
	} {
		if got, err := attempt(); !errors.Is(err, ErrUnopenable) || got != "" {
			t.Errorf("%s: opened %q, err %v — want ErrUnopenable and nothing", name, got, err)
		}
	}
}

// The second binding (#3426): the organization's id is the fifth line, so a
// delivery relabelled into another organization, or stripped of it, does not open.
func TestTheSecondBindingOpensOnlyWithItsOrganization(t *testing.T) {
	v, key := loadVectorFile(t, "testdata/seal-vector-v2.json")
	if v.Binding.OrganizationID == "" {
		t.Fatal("the second vector names no organization")
	}
	got, err := Open(v.Sealed, key, v.binding())
	if err != nil || got != v.Plaintext {
		t.Fatalf("Open: %q, %v — want the vector's plaintext", got, err)
	}
	for name, organization := range map[string]string{"another organization": "00000000-0000-4000-8000-000000000000", "no organization": ""} {
		b := v.binding()
		b.OrganizationID = organization
		if got, err := Open(v.Sealed, key, b); !errors.Is(err, ErrUnopenable) || got != "" {
			t.Errorf("%s: opened %q, err %v — want ErrUnopenable", name, got, err)
		}
	}
	// And the first vector does not open with an organization added.
	first, firstKey := loadVector(t)
	b := first.binding()
	b.OrganizationID = v.Binding.OrganizationID
	if _, err := Open(first.Sealed, firstKey, b); !errors.Is(err, ErrUnopenable) {
		t.Errorf("the first binding opened with an organization added: %v", err)
	}
}

func TestAFreshKeyIsThirtyTwoBytesOnTheWire(t *testing.T) {
	key, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	if len(PublicKey(key)) != 43 {
		t.Fatalf("public key %q is not 43 base64url characters", PublicKey(key))
	}
}

func TestMalformedPartsAreUnopenable(t *testing.T) {
	v, key := loadVector(t)
	bad := func(edit func(*Sealed)) Sealed {
		s := v.Sealed
		edit(&s)
		return s
	}
	for name, sealed := range map[string]Sealed{
		"peer not base64":       bad(func(s *Sealed) { s.EphemeralPublicKey = "***" }),
		"peer not a curve key":  bad(func(s *Sealed) { s.EphemeralPublicKey = "AAAA" }),
		"nonce not base64":      bad(func(s *Sealed) { s.Nonce = "***" }),
		"nonce the wrong size":  bad(func(s *Sealed) { s.Nonce = "AAAA" }),
		"ciphertext not base64": bad(func(s *Sealed) { s.Ciphertext = "***" }),
	} {
		if _, err := Open(sealed, key, v.binding()); !errors.Is(err, ErrUnopenable) {
			t.Errorf("%s: %v, want ErrUnopenable", name, err)
		}
	}
}
