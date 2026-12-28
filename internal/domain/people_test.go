package domain

import (
	"strings"
	"testing"
)

func TestPeople(t *testing.T) {
	p := NewPeople("actor_1", []ActorName{
		{ActorID: "actor_3", Name: "sam"}, {ActorID: "actor_1", Name: "alice"},
		{ActorID: "actor_2", Name: "Bob"}, {ActorID: "actor_4", Name: "Sam"},
	})
	for ref, want := range map[string]ActorID{
		"bob": "actor_2", "BOB": "actor_2", "alice": "actor_1", "me": "actor_1", "actor_9": "actor_9",
	} {
		if got, err := p.Find(ref); got != want || err != nil {
			t.Errorf("Find(%q) = %q, %v; want %q", ref, got, err, want)
		}
	}
	for ref, want := range map[string]string{"sam": "actor_3, actor_4", "carol": "Bob", "": "say who"} {
		if got, err := p.Find(ref); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Find(%q) = %q, %v; want an error with %q", ref, got, err, want)
		}
	}
	for id, want := range map[ActorID]string{
		"actor_1": "you", "actor_2": "Bob", "actor_3": "sam (actor_3)", "actor_9": "actor_9",
	} {
		if got := p.Show(id); got != want {
			t.Errorf("Show(%s) = %q, want %q", id, got, want)
		}
	}
}

func TestValidateActorName(t *testing.T) {
	for _, name := range []string{"alice", "Build-Bot.2", "a"} {
		if err := ValidateActorName(name); err != nil {
			t.Error(err)
		}
	}
	for _, name := range []string{"", "a b", "me", "You", "actor_12", "Actor_x", "-x", "b\u043eb", "x\x1b[31m", "x\n", strings.Repeat("a", 41)} {
		if ValidateActorName(name) == nil {
			t.Errorf("%q was accepted", name)
		}
	}
}
