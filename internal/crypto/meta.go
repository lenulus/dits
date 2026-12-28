package crypto

import (
	"crypto/ed25519"
	"errors"

	"github.com/lenulus/dits/internal/domain"
)

// metaPrefix starts unlike an event's JSON or a name's message, so that a
// signature for one can never be used for another.
const metaPrefix = "dits project settings v1\n"

// SignMeta signs a project's settings, as JSON.
func (id *Identity) SignMeta(data []byte) ([]byte, error) {
	key, err := id.PrivKey()
	if err != nil {
		return nil, err
	}
	return ed25519.Sign(key, append([]byte(metaPrefix), data...)), nil
}

// VerifyMeta returns the actor that signed a project's settings.
func VerifyMeta(data []byte, publicKey string, signature []byte) (domain.ActorID, error) {
	key, err := ParsePublicKey(publicKey)
	if err != nil {
		return "", err
	}
	if !ed25519.Verify(key, append([]byte(metaPrefix), data...), signature) {
		return "", errors.New("invalid signature")
	}
	return ActorIDForKey(key), nil
}
