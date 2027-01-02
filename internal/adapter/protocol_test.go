package adapter

import (
	"encoding/xml"
	"testing"
)

func TestTicketRequiresOneFetchbayReference(t *testing.T) {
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
	if len(v.Meta) != 1 || v.Meta[0].Type != "fetchbay" || len(v.Files) != 1 || v.Files[0].Poster != "fetchbay" {
		t.Fatal("new references must advertise Fetchbay")
	}
	if id, err := a.ReadTicket(b); err != nil || id != s.ID {
		t.Fatalf("valid reference rejected: %s %v", id, err)
	}
	ref := v.Meta[0]
	other := meta{Type: "other", Text: ref.Text}
	for name, metadata := range map[string][]meta{
		"missing":     nil,
		"wrong label": {other},
		"duplicate":   {ref, ref},
		"mixed":       {other, ref},
	} {
		t.Run(name, func(t *testing.T) {
			candidate := v
			candidate.Meta = metadata
			b, err := xml.Marshal(candidate)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := a.ReadTicket(b); err == nil {
				t.Fatal("invalid reference accepted")
			}
		})
	}
}
