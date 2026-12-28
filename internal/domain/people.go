package domain

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// ActorName is the name an actor chose, signed with its own key. Names are only
// for looking actors up: everything else, events included, refers to the ID.
type ActorName struct {
	ActorID   ActorID   `json:"actor_id"`
	Name      string    `json:"name"`
	PublicKey string    `json:"public_key"`
	NamedAt   time.Time `json:"named_at"`
	Signature []byte    `json:"signature"`
}

// Names are typed in commands and printed in terminals. Plain ASCII also keeps
// apart names that would otherwise look the same.
var actorNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,39}$`)

// ValidateActorName checks that a name can be used, and not taken for an ID.
func ValidateActorName(name string) error {
	if !actorNamePattern.MatchString(name) {
		return fmt.Errorf("invalid name %q: use up to 40 letters, digits, '.', '_' or '-', starting with a letter or digit", name)
	}
	lower := strings.ToLower(name)
	if strings.HasPrefix(lower, "actor_") || lower == "me" || lower == "you" {
		return fmt.Errorf("invalid name %q: it would be taken for something else", name)
	}
	return nil
}

// People looks actors up by name, and names by actor.
type People struct {
	Me    ActorID
	Names []ActorName // sorted by name
}

func NewPeople(me ActorID, names []ActorName) *People {
	names = slices.Clone(names)
	slices.SortFunc(names, func(a, b ActorName) int {
		if c := strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)); c != 0 {
			return c
		}
		return strings.Compare(string(a.ActorID), string(b.ActorID))
	})
	return &People{Me: me, Names: names}
}

// Called returns the actors who chose a name.
func (p *People) Called(name string) []ActorName {
	var out []ActorName
	for _, n := range p.Names {
		if strings.EqualFold(n.Name, name) {
			out = append(out, n)
		}
	}
	return out
}

// NameOf returns the name an actor chose, or "".
func (p *People) NameOf(id ActorID) string {
	for _, n := range p.Names {
		if n.ActorID == id {
			return n.Name
		}
	}
	return ""
}

// Show returns how to refer to an actor in text: "you", its name, or its ID. A
// name that several actors chose comes with the ID.
func (p *People) Show(id ActorID) string {
	if id == p.Me {
		return "you"
	}
	name := p.NameOf(id)
	switch {
	case name == "":
		return string(id)
	case len(p.Called(name)) > 1:
		return fmt.Sprintf("%s (%s)", name, id)
	}
	return name
}

// Find returns the actor meant by a name, an actor ID or "me".
func (p *People) Find(ref string) (ActorID, error) {
	switch lower := strings.ToLower(ref); {
	case ref == "":
		return "", fmt.Errorf("say who: a name or an actor ID")
	case lower == "me" || lower == "you":
		return p.Me, nil
	case strings.HasPrefix(ref, "actor_"):
		return ActorID(ref), nil
	}
	found := p.Called(ref)
	if len(found) == 1 {
		return found[0].ActorID, nil
	}
	if len(found) > 1 {
		ids := make([]string, len(found))
		for i, n := range found {
			ids[i] = string(n.ActorID)
		}
		return "", fmt.Errorf("%d actors are called %q; give the ID: %s", len(found), ref, strings.Join(ids, ", "))
	}
	known := "nobody has chosen a name yet"
	if len(p.Names) > 0 {
		names := make([]string, len(p.Names))
		for i, n := range p.Names {
			names[i] = n.Name
		}
		known = "known: " + strings.Join(names, ", ")
	}
	return "", fmt.Errorf("nobody is called %q (%s); others' names arrive with a sync, and an actor ID always works", ref, known)
}
