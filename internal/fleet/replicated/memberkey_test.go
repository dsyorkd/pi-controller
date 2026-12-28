package replicated

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMemberRecordsCanBeWrittenOnlyByTheirOwnMember(t *testing.T) {
	called := 0
	guard := GuardMemberRecords(func(string, Command) error { called++; return nil })
	set := func(key string) Command { return Command{Type: CmdSetSetting, Key: key, Value: "v"} }

	for name, tc := range map[string]struct {
		peer, key string
		ok        bool
	}{
		"own key":                  {"pi-03", MemberKeyPrefix + "pi-03", true},
		"someone else's key":       {"pi-03", MemberKeyPrefix + "pi-04", false},
		"own acknowledgement":      {"pi-03", SecretAckPrefix + "pi-03", true},
		"another's ack":            {"pi-03", SecretAckPrefix + "pi-04", false},
		"no peer id":               {"", MemberKeyPrefix + "", false},
		"the rotation record":      {"pi-03", SecretRotationKey, false},
		"a wrap for oneself":       {"pi-03", SecretWrapPrefix + "pi-03", false},
		"the signing-key change":   {"pi-03", SigningKeyChangeKey, false},
		"the shared signing key":   {"pi-03", SharedSigningKey, false},
		"the stored-key change":    {"pi-03", StoredKeyChangeKey, false},
		"the shared stored key":    {"pi-03", SharedStoredKey, false},
		"the pins-required flag":   {"pi-03", NodeKeysRequiredKey, false},
		"a node's pinned key":      {"pi-03", "fleet.nodekey.pi-04", true},
		"the next stored key":      {"pi-03", NextStoredKey, false},
		"own stored-key ack":       {"pi-03", StoredKeyChangeAckPrefix + "pi-03", true},
		"another's stored-key ack": {"pi-03", StoredKeyChangeAckPrefix + "pi-04", false},
		"the next signing key":     {"pi-03", NextSigningKey, false},
		"a compromised mark":       {"pi-03", CompromisedPrefix + "pi-04", false},
		"own key-change ack":       {"pi-03", SigningKeyChangeAckPrefix + "pi-03", true},
		"another's key-change ack": {"pi-03", SigningKeyChangeAckPrefix + "pi-04", false},
		"a look-alike of the key":  {"pi-03", SharedSigningKey + ".other", true},
		"an unrelated setting":     {"pi-03", "fleet.something", true},
		"a look-alike prefix":      {"pi-03", "fleet.member.keys.pi-04", true},
		"a key with a long tail":   {"pi-03", MemberKeyPrefix + "pi-03/x", false},
	} {
		t.Run(name, func(t *testing.T) {
			err := guard(tc.peer, set(tc.key))
			assert.Equal(t, tc.ok, err == nil, "%v", err)
		})
	}
	assert.Positive(t, called, "writes that pass are handed to the next guard")

	for _, typ := range []string{CmdDeleteSetting, CmdConsumeSetting, CmdClaimSetting} {
		err := guard("pi-03", Command{Type: typ, Key: MemberKeyPrefix + "pi-04"})
		assert.Error(t, err, "every way to write a setting is covered")
	}

	next := errors.New("the next guard refused")
	err := GuardMemberRecords(func(string, Command) error { return next })("pi-03", set("fleet.something"))
	require.ErrorIs(t, err, next)
}
