package adapter

import (
	"encoding/xml"
	"strings"
	"testing"
)

func TestRenamedReferencesPreserveLegacyValidation(t *testing.T) {
	a, _, _ := fixture(t)
	s := source(t, a)
	b, err := a.Ticket(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	var v ticket
	if err := xml.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Meta) != 1 || v.Meta[0].Type != "twojlimitarr" || len(v.Files) != 1 || v.Files[0].Poster != "twojlimitarr" {
		t.Fatal("new references must advertise TwojLimitarr")
	}
	for _, label := range []string{"twojlimitarr", "twojlimit-adapter"} {
		t.Run(label, func(t *testing.T) {
			v.Meta[0].Type = label
			b, err := xml.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			if id, err := a.ReadTicket(b); err != nil || id != s.ID {
				t.Fatalf("valid reference rejected: %s %v", id, err)
			}
			tampered := strings.ReplaceAll(string(b), s.ID, strings.Repeat("0", 64))
			if _, err := a.ReadTicket([]byte(tampered)); err == nil {
				t.Fatal("tampered reference accepted")
			}
		})
	}
	v.Meta = append(v.Meta, meta{Type: "twojlimitarr", Text: v.Meta[0].Text})
	b, err = xml.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.ReadTicket(b); err == nil {
		t.Fatal("mixed legacy and new reference metadata must be rejected")
	}
}
