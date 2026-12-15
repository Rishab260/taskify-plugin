package id_test

import (
	"strings"
	"testing"

	"github.com/rishab/taskify/internal/id"
)

func TestNewID(t *testing.T) {
	id1 := id.New("pln")
	if !strings.HasPrefix(id1, "pln_") {
		t.Fatalf("expected prefix pln_, got %q", id1)
	}
	if len(id1) <= 10 {
		t.Fatalf("expected length > 10, got %d (%q)", len(id1), id1)
	}

	id2 := id.New("pln")
	if id1 == id2 {
		t.Fatalf("expected distinct IDs, got identical %q", id1)
	}

	for _, prefix := range []string{"pln", "tod", "rep", "ses", "act", "dec", "art", "rul", "aud"} {
		got := id.New(prefix)
		if !strings.HasPrefix(got, prefix+"_") {
			t.Fatalf("expected prefix %s_, got %q", prefix, got)
		}
	}
}
