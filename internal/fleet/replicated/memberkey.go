package replicated

import (
	"fmt"
	"strings"
)

// Records the fleet keeps about its members' own keys, as shared settings.
const (
	// MemberKeyPrefix is followed by a member's id: its public key for receiving a secret sealed to it.
	MemberKeyPrefix = "fleet.member.key."
	// SecretAckPrefix is followed by a member's id: how far that member has got in a change of the fleet secret.
	SecretAckPrefix = "fleet.secret.ack."
	// SecretWrapPrefix is followed by a member's id: the new fleet secret sealed to that member's key.
	SecretWrapPrefix = "fleet.secret.wrap."
	// SecretRotationKey is the record that says a change of the fleet secret is under way and how far it has got.
	SecretRotationKey = "fleet.secret.rotation"
	// SigningKeyChangeKey is the record of a change of the sign-in signing key under way.
	SigningKeyChangeKey = "fleet.keychange.signing"
	// SigningKeyChangeAckPrefix is followed by a member's id: how far that member has got in that change.
	SigningKeyChangeAckPrefix = "fleet.keychange.signing.ack."
	// SharedSigningKey is the sign-in signing key every serving member uses, sealed under the fleet secret.
	SharedSigningKey = "fleet.jwt_secret"
	// NextSigningKey is the new signing key while a change is under way, sealed the same way.
	NextSigningKey = "fleet.jwt_secret.next"
	// StoredKeyChangeKey and StoredKeyChangeAckPrefix are the same for the key that seals stored secrets.
	StoredKeyChangeKey       = "fleet.keychange.stored"
	StoredKeyChangeAckPrefix = "fleet.keychange.stored.ack."
	// SharedStoredKey is the key that seals stored secrets, shared by every serving member (secrets.key), and
	// NextStoredKey the new one while a change runs.
	SharedStoredKey = "fleet.secrets_key"
	NextStoredKey   = "fleet.secrets_key.next"
	// NodeKeysRequiredKey says every member must have a pinned public key (setting fleet.nodekey.<id>, written by
	// whichever member admits or renews a node: that member holds the CA's root key anyway).
	NodeKeysRequiredKey = "fleet.nodekeys.required"
	// CompromisedPrefix is followed by a node id: the fleet secret generation that was current when the node was
	// removed as compromised. Until the fleet secret has moved past it, keys that node could read are not renewed.
	CompromisedPrefix = "fleet.compromised."
)

// leaderOnlyKeys are the exact records that only the leader writes. Listing them exactly (not by prefix) means a new
// setting that happens to start the same way is not silently protected, and one of these is not silently left out.
var leaderOnlyKeys = map[string]bool{
	SecretRotationKey:   true,
	SigningKeyChangeKey: true,
	SharedSigningKey:    true,
	NextSigningKey:      true,
	StoredKeyChangeKey:  true,
	SharedStoredKey:     true,
	NextStoredKey:       true,
	NodeKeysRequiredKey: true,
}

// GuardMemberRecords wraps a forward guard with the rules for the records above. A forwarded write is accepted only
// when the member that sent it is the member the record is about (its key, its own acknowledgement); the rotation record
// the signing-key records, the compromised markers and the wraps are written by the leader alone, so a forwarded write to them is refused. The id comes from the
// certificate the member connected with, which the transport has already checked against the fleet CA and the revoked
// list, so a member's key counts only if that certificate wrote it.
func GuardMemberRecords(next ForwardGuard) ForwardGuard {
	return func(peerID string, cmd Command) error {
		switch cmd.Type {
		case CmdSetSetting, CmdDeleteSetting, CmdConsumeSetting, CmdClaimSetting:
			if err := checkMemberRecord(peerID, cmd.Key); err != nil {
				return err
			}
		}
		if next == nil {
			return nil
		}
		return next(peerID, cmd)
	}
}

func checkMemberRecord(peerID, key string) error {
	for _, prefix := range []string{MemberKeyPrefix, SecretAckPrefix, SigningKeyChangeAckPrefix, StoredKeyChangeAckPrefix} {
		if strings.HasPrefix(key, prefix) {
			if peerID == "" || strings.TrimPrefix(key, prefix) != peerID {
				return fmt.Errorf("replicated: only member %q may change %s", strings.TrimPrefix(key, prefix), key)
			}
			return nil
		}
	}
	if leaderOnlyKeys[key] || strings.HasPrefix(key, SecretWrapPrefix) || strings.HasPrefix(key, CompromisedPrefix) {
		return fmt.Errorf("replicated: only the leader may change %s", key)
	}
	return nil
}
