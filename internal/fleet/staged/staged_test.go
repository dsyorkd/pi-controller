package staged

import (
	"errors"
	"testing"
	"time"

	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
)

type fakeGroup struct {
	settings map[string]string
	deleted  []string
}

func (f *fakeGroup) Barrier(time.Duration) error { return nil }

func (f *fakeGroup) ClaimExpecting(key, value string, expect *string, _ time.Duration) error {
	cur, ok := f.settings[key]
	if (expect == nil && ok) || (expect != nil && cur != *expect) {
		return replicated.ErrClaimed
	}
	f.settings[key] = value
	return nil
}

func (f *fakeGroup) Replicate(cmd replicated.Command) error {
	delete(f.settings, cmd.Key)
	f.deleted = append(f.deleted, cmd.Key)
	return nil
}

type rec struct{ Epoch int }

func newStore() (Store, *fakeGroup) {
	g := &fakeGroup{settings: map[string]string{}}
	return Store{Owner: "o", Key: "k", Node: g, Repl: g, Timeout: time.Second,
		Setting: func(k string) (string, bool, error) { v, ok := g.settings[k]; return v, ok, nil }}, g
}

func TestARecordIsWrittenOnlyOverTheOneThatWasRead(t *testing.T) {
	s, _ := newStore()
	if err := s.Claim(nil, rec{1}); err != nil {
		t.Fatal(err)
	}
	if err := s.Claim(nil, rec{2}); !errors.Is(err, ErrStale) {
		t.Fatalf("second create: %v", err)
	}
	if err := s.Claim(rec{9}, rec{2}); !errors.Is(err, ErrStale) {
		t.Fatalf("wrong old: %v", err)
	}
	if err := s.Claim(rec{1}, rec{2}); err != nil {
		t.Fatal(err)
	}
	var got rec
	if found, err := s.Get(&got); err != nil || !found || got.Epoch != 2 {
		t.Fatalf("get: %v %v %+v", found, err, got)
	}
	if err := s.Delete(rec{1}); !errors.Is(err, ErrStale) {
		t.Fatalf("delete stale: %v", err)
	}
	if err := s.Delete(rec{2}); err != nil {
		t.Fatal(err)
	}
	if found, _ := s.Get(&got); found {
		t.Fatal("record still there")
	}
}

func TestAcksAndLists(t *testing.T) {
	a, ok := ParseAck(Ack{Nonce: "n", Level: 3}.String())
	if !ok || a.Nonce != "n" || a.Level != 3 {
		t.Fatalf("%+v %v", a, ok)
	}
	if _, ok := ParseAck("junk"); ok {
		t.Fatal("junk read as an ack")
	}
	late, err := Late([]string{"a", "b", "c"}, "n", 2, func(id string) (Ack, bool, error) {
		switch id {
		case "a":
			return Ack{"n", 2}, true, nil
		case "b":
			return Ack{"old", 5}, true, nil
		}
		return Ack{}, false, nil
	})
	if err != nil || len(late) != 2 || late[0] != "b" || late[1] != "c" {
		t.Fatalf("late: %v %v", late, err)
	}
	if got := Without([]string{"a", "b"}, "a"); len(got) != 1 || got[0] != "b" || !Has(got, "b") {
		t.Fatalf("%v", got)
	}
}
