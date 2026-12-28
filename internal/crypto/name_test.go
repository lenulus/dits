package crypto

import (
	"testing"
	"time"

	"github.com/lenulus/dits/internal/domain"
	"github.com/stretchr/testify/require"
)

func TestSignedNames(t *testing.T) {
	alice, err := GenerateIdentity()
	require.NoError(t, err)
	mallory, err := GenerateIdentity()
	require.NoError(t, err)

	n, err := alice.SignName("alice", time.Now())
	require.NoError(t, err)
	require.NoError(t, VerifyName(n))

	_, err = alice.SignName("not a name", time.Now())
	require.Error(t, err)

	for what, change := range map[string]func(*domain.ActorName){
		"another name":  func(n *domain.ActorName) { n.Name = "bob" },
		"another actor": func(n *domain.ActorName) { n.ActorID = mallory.ActorID },
		"another time":  func(n *domain.ActorName) { n.NamedAt = n.NamedAt.Add(time.Hour) },
		"another key":   func(n *domain.ActorName) { n.PublicKey = mallory.PublicKey },
		"no signature":  func(n *domain.ActorName) { n.Signature = nil },
		"a broken key":  func(n *domain.ActorName) { n.PublicKey = "zz" },
		"another signer": func(n *domain.ActorName) {
			m := *mallory
			m.ActorID = alice.ActorID
			*n, _ = m.SignName("boss", time.Now())
		},
	} {
		bad := n
		change(&bad)
		require.Error(t, VerifyName(bad), what)
	}
}
