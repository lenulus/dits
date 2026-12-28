package workops

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lenulus/dits/internal/domain"
)

// People returns the actors whose names are known here.
func (w *WorkOps) People(ctx context.Context) (*domain.People, error) {
	names, err := w.Proj.DB.GetActorNames(ctx)
	if err != nil {
		return nil, err
	}
	return domain.NewPeople(w.ActorID(), names), nil
}

// FindActor returns the actor meant by a name, an actor ID or "me".
func (w *WorkOps) FindActor(ctx context.Context, ref string) (domain.ActorID, error) {
	p, err := w.People(ctx)
	if err != nil {
		return "", err
	}
	return p.Find(ref)
}

// SetName chooses the name others can use for you. They get it with a sync.
func (w *WorkOps) SetName(ctx context.Context, name string) error {
	if err := domain.ValidateActorName(name); err != nil {
		return err
	}
	if w.Proj.Identity == nil {
		return errors.New("this project has no signing identity, so it cannot have a name")
	}
	p, err := w.People(ctx)
	if err != nil {
		return err
	}
	at := time.Now()
	for _, n := range p.Names {
		if n.ActorID == w.ActorID() {
			if !at.After(n.NamedAt) { // the clock was set back
				at = n.NamedAt.Add(time.Millisecond)
			}
		} else if strings.EqualFold(n.Name, name) {
			return fmt.Errorf("%s is already called %q; choose another name", n.ActorID, n.Name)
		}
	}
	signed, err := w.Proj.Identity.SignName(name, at)
	if err != nil {
		return err
	}
	return w.Proj.DB.SaveActorName(ctx, signed)
}

// useAgent acts as one of several agents that share the project. The first time,
// it also takes the agent's name, with a number if someone else has it already.
//
// The owner of the project may already have that name, as on a machine of its
// own. Then the owner is meant, not a second actor with nearly the same name.
func (w *WorkOps) useAgent(ctx context.Context, agent string) error {
	if !w.Proj.HasAgent(agent) {
		p, err := w.People(ctx)
		if err != nil {
			return err
		}
		if strings.EqualFold(p.NameOf(p.Me), agent) {
			return nil
		}
	}
	if err := w.Proj.UseAgent(ctx, agent); err != nil {
		return err
	}
	_, err := locked(w, ctx, func(ctx context.Context) (struct{}, error) {
		p, err := w.People(ctx)
		if err != nil || p.NameOf(p.Me) != "" {
			return struct{}{}, err
		}
		name := agent
		for i := 2; len(p.Called(name)) > 0; i++ {
			name = fmt.Sprintf("%.36s-%d", agent, i)
		}
		return struct{}{}, w.SetName(ctx, name)
	})
	return err
}
