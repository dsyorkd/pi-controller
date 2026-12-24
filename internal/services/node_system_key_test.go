package services

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTheAuditNamesTheFingerprintOfAPastedPublicKeyAndNeverAPrivateKey(t *testing.T) {
	const pub = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl me@laptop"
	fp := publicKeyFingerprint(pub)
	assert.Contains(t, fp, "SHA256:")
	assert.Equal(t, "add key "+fp+" for alice", SystemChangeRequest{Kind: "ssh", SSHAction: "add_key", SSHUser: "alice", SSHKey: pub}.target())
	priv := "-----BEGIN OPENSSH " + "PRIVATE KEY-----\nabc\n-----END OPENSSH " + "PRIVATE KEY-----"
	assert.Empty(t, publicKeyFingerprint(priv))
	assert.Equal(t, "add a key for alice", SystemChangeRequest{Kind: "ssh", SSHAction: "add_key", SSHUser: "alice", SSHKey: priv}.target())
	assert.Empty(t, publicKeyFingerprint(pub+"\n"+pub), "two lines are not one key")
}
