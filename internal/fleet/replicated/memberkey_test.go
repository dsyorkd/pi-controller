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
		"own key":                {"pi-03", MemberKeyPrefix + "pi-03", true},
		"someone else's key":     {"pi-03", MemberKeyPrefix + "pi-04", false},
		"own acknowledgement":    {"pi-03", SecretAckPrefix + "pi-03", true},
		"another's ack":          {"pi-03", SecretAckPrefix + "pi-04", false},
		"no peer id":             {"", MemberKeyPrefix + "", false},
		"the rotation record":    {"pi-03", SecretRotationKey, false},
		"a wrap for oneself":     {"pi-03", SecretWrapPrefix + "pi-03", false},
		"an unrelated setting":   {"pi-03", "fleet.something", true},
		"a look-alike prefix":    {"pi-03", "fleet.member.keys.pi-04", true},
		"a key with a long tail": {"pi-03", MemberKeyPrefix + "pi-03/x", false},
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
