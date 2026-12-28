package crypto

import (
	"crypto/ed25519"
	"errors"
	"fmt"
	"time"

	"github.com/lenulus/dits/internal/domain"
)

// SignName makes the record with which an identity announces its name.
func (id *Identity) SignName(name string, at time.Time) (domain.ActorName, error) {
	n := domain.ActorName{ActorID: id.ActorID, Name: name, PublicKey: id.PublicKey, NamedAt: at.UTC()}
	if err := domain.ValidateActorName(name); err != nil {
		return n, err
	}
	key, err := id.PrivKey()
	if err != nil {
		return n, err
	}
	n.Signature = ed25519.Sign(key, nameMessage(n))
	return n, nil
}

// VerifyName checks that a name was chosen by the actor it is for. The record
// needs no other source of trust, because an actor ID is derived from its key.
func VerifyName(n domain.ActorName) error {
	if err := domain.ValidateActorName(n.Name); err != nil {
		return err
	}
	key, err := ParsePublicKey(n.PublicKey)
	if err != nil {
		return err
	}
	if ActorIDForKey(key) != n.ActorID {
		return fmt.Errorf("the key does not belong to %s", n.ActorID)
	}
	if !ed25519.Verify(key, nameMessage(n), n.Signature) {
		return errors.New("invalid signature")
	}
	return nil
}

// nameMessage starts unlike an event's JSON, so that a signature for one can
// never be used for the other.
func nameMessage(n domain.ActorName) []byte {
	return fmt.Appendf(nil, "dits actor name v1\n%s\n%s\n%s", n.ActorID, n.Name, n.NamedAt.UTC().Format(time.RFC3339Nano))
}
