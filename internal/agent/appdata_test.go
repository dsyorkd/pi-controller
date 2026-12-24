package agent

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// An earlier deploy left a database behind.
func withOldData(t *testing.T, m *AppManager) string {
	t.Helper()
	dir := filepath.Join(m.dataDir, "mariadb", "data")
	require.NoError(t, os.MkdirAll(dir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ibdata1"), []byte("old"), 0o600))
	return filepath.Join(m.dataDir, "mariadb")
}

func dbRequest(extra map[string]string) *pb.DeployAppRequest {
	s := map[string]string{"password": "a-new-password"}
	for k, v := range extra {
		s[k] = v
	}
	return &pb.DeployAppRequest{App: "mariadb", Settings: s}
}

func dockerRuns(r *fakeRunner) int {
	n := 0
	for _, c := range r.calls {
		if c.name == "docker" && c.args[0] == "run" {
			n++
		}
	}
	return n
}

func TestDeployRefusesToOpenOldDataWithANewPassword(t *testing.T) {
	runner := &fakeRunner{hook: (&dockerState{hasDocker: true}).hook}
	m := newTestApps(t, runner)
	dir := withOldData(t, m)

	err := m.Deploy(dbRequest(nil))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "existing data:")
	assert.Equal(t, 0, dockerRuns(runner), "nothing may start")
	assert.FileExists(t, filepath.Join(dir, "data", "ibdata1"), "the old data is untouched")

	// The refusal reaches the controller as a failed precondition, not a bad request and not a server error.
	var invalid invalidAppError
	assert.False(t, errors.As(err, &invalid))
	assert.Equal(t, codes.FailedPrecondition, status.Code(appError(err)))
	// And the node is not left looking busy.
	st, serr := m.Status(t.Context(), "mariadb")
	require.NoError(t, serr)
	assert.NotEqual(t, pb.AppPhase_APP_PHASE_DEPLOYING, st.Phase)
}

func TestDeployReusesOldDataWhenToldTo(t *testing.T) {
	runner := &fakeRunner{hook: (&dockerState{hasDocker: true}).hook}
	m := newTestApps(t, runner)
	dir := withOldData(t, m)

	require.NoError(t, m.Deploy(dbRequest(map[string]string{SettingExistingData: "reuse"})))
	m.Wait()
	assert.Equal(t, 1, dockerRuns(runner))
	assert.FileExists(t, filepath.Join(dir, "data", "ibdata1"))
}

func TestDeployMovesOldDataAsideAndNeverDeletesIt(t *testing.T) {
	runner := &fakeRunner{hook: (&dockerState{hasDocker: true}).hook}
	m := newTestApps(t, runner)
	dir := withOldData(t, m)

	require.NoError(t, m.Deploy(dbRequest(map[string]string{SettingExistingData: "move_aside"})))
	m.Wait()
	assert.Equal(t, 1, dockerRuns(runner))

	kept, err := filepath.Glob(dir + ".old-*")
	require.NoError(t, err)
	require.Len(t, kept, 1)
	assert.FileExists(t, filepath.Join(kept[0], "data", "ibdata1"), "the old data is kept, with its content")
	assert.NoFileExists(t, filepath.Join(dir, "data", "ibdata1"), "the new deploy starts without the old data")
	st, err := m.Status(t.Context(), "mariadb")
	require.NoError(t, err)
	assert.Contains(t, st.Message, kept[0], "the status says where the old data went")
}

func TestMovingAsideNeverOverwritesAnEarlierMove(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "mariadb")
	now := testNow()
	for i := 0; i < 3; i++ {
		require.NoError(t, os.MkdirAll(dir, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "f"), []byte{byte('a' + i)}, 0o600))
		_, err := moveAside(dir, now)
		require.NoError(t, err)
	}
	kept, err := filepath.Glob(dir + ".old-*")
	require.NoError(t, err)
	assert.Len(t, kept, 3, "each move keeps its own folder")
}

func TestDeployWithNothingThereOrAFreshFolderNeedsNoChoice(t *testing.T) {
	runner := &fakeRunner{hook: (&dockerState{hasDocker: true}).hook}
	m := newTestApps(t, runner)
	require.NoError(t, os.MkdirAll(filepath.Join(m.dataDir, "mariadb", "data"), 0o750)) // empty
	require.NoError(t, m.Deploy(dbRequest(nil)))
	m.Wait()
	assert.Equal(t, 1, dockerRuns(runner))
}

func TestDeployRejectsAnUnknownDataChoice(t *testing.T) {
	m := newTestApps(t, &fakeRunner{hook: (&dockerState{hasDocker: true}).hook})
	err := m.Deploy(dbRequest(map[string]string{SettingExistingData: "delete"}))
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(appError(err)))
	assert.True(t, strings.Contains(err.Error(), SettingExistingData))
}

func TestARefusedPortMovesNothingAside(t *testing.T) {
	runner := &fakeRunner{hook: (&dockerState{hasDocker: true}).hook}
	m := newTestApps(t, runner)
	dir := withOldData(t, m)
	// A bad request is turned away before anything on disk is touched.
	err := m.Deploy(dbRequest(map[string]string{SettingExistingData: "move_aside", "db_port": "0"}))
	require.Error(t, err)
	kept, _ := filepath.Glob(dir + ".old-*")
	assert.Empty(t, kept)
	assert.FileExists(t, filepath.Join(dir, "data", "ibdata1"))
}

func testNow() time.Time { return time.Date(2026, 12, 24, 19, 45, 0, 0, time.UTC) }

// Where the old data went is a note on the message. It is not a failure and never changes the phase.
func TestTheNoteAboutMovedDataNeverChangesThePhase(t *testing.T) {
	d := &dockerState{hasDocker: true, bind: "all"}
	runner := &fakeRunner{hook: d.hook}
	m := newTestApps(t, runner)
	dir := withOldData(t, m)
	ctx := t.Context()

	require.NoError(t, m.Deploy(dbRequest(map[string]string{SettingExistingData: "move_aside"})))
	m.Wait()
	kept, err := filepath.Glob(dir + ".old-*")
	require.NoError(t, err)
	require.Len(t, kept, 1)

	st, err := m.Status(ctx, "mariadb")
	require.NoError(t, err)
	assert.Equal(t, pb.AppPhase_APP_PHASE_RUNNING, st.Phase)
	assert.Contains(t, st.Message, "Listening on every network interface", "the usual message is still there")
	assert.Contains(t, st.Message, kept[0], "and so is the note")

	// Removing the app: it is simply not deployed. The note is gone and the phase is not "failed".
	require.NoError(t, m.Remove(&pb.RemoveAppRequest{App: "mariadb"}))
	m.Wait()
	st, err = m.Status(ctx, "mariadb")
	require.NoError(t, err)
	assert.Equal(t, pb.AppPhase_APP_PHASE_NOT_DEPLOYED, st.Phase)
	assert.Empty(t, st.Message)
}

func TestAFailedDeployAfterMovingDataAsideSaysBothThings(t *testing.T) {
	d := &dockerState{hasDocker: true, runErr: errors.New("exit 125")}
	m := newTestApps(t, &fakeRunner{hook: d.hook})
	dir := withOldData(t, m)

	require.NoError(t, m.Deploy(dbRequest(map[string]string{SettingExistingData: "move_aside"})))
	m.Wait()
	kept, err := filepath.Glob(dir + ".old-*")
	require.NoError(t, err)
	require.Len(t, kept, 1)
	st, err := m.Status(t.Context(), "mariadb")
	require.NoError(t, err)
	assert.Equal(t, pb.AppPhase_APP_PHASE_FAILED, st.Phase)
	assert.Contains(t, st.Message, "docker run failed")
	assert.Contains(t, st.Message, kept[0])
}

func TestANewDeployForgetsTheLastNote(t *testing.T) {
	d := &dockerState{hasDocker: true}
	m := newTestApps(t, &fakeRunner{hook: d.hook})
	withOldData(t, m)
	require.NoError(t, m.Deploy(dbRequest(map[string]string{SettingExistingData: "move_aside"})))
	m.Wait()
	require.NoError(t, m.Remove(&pb.RemoveAppRequest{App: "mariadb"}))
	m.Wait()
	require.NoError(t, m.Deploy(dbRequest(nil))) // nothing to move this time
	m.Wait()
	st, err := m.Status(t.Context(), "mariadb")
	require.NoError(t, err)
	assert.NotContains(t, st.Message, "Earlier data")
}
