package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	pb "github.com/dsyorkd/pi-controller/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeWordPress answers like a new site: the login page redirects to the setup page until the form is submitted.
type fakeWordPress struct {
	mu        sync.Mutex
	installed bool
	owner     url.Values // the administrator whoever set the site up chose; nil for a site set up by someone else
	submitted url.Values
	downFor   int // requests answered with 500 first, like a database that is not up yet
	posts     int
}

func (f *fakeWordPress) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.downFor > 0 {
		f.downFor--
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	switch {
	case r.URL.Path == "/wp-login.php" && r.Method == http.MethodPost:
		_ = r.ParseForm()
		if f.installed && f.owner != nil && r.PostForm.Get("log") == f.owner.Get("user_name") && r.PostForm.Get("pwd") == f.owner.Get("admin_password") {
			http.Redirect(w, r, "/wp-admin/", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	case r.URL.Path == "/wp-login.php":
		if !f.installed {
			http.Redirect(w, r, "/wp-admin/install.php", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	case r.URL.Path == "/wp-admin/install.php" && r.URL.Query().Get("step") == "2" && r.Method == http.MethodPost:
		f.posts++
		_ = r.ParseForm()
		f.submitted = r.PostForm
		f.owner = r.PostForm
		f.installed = true
		w.WriteHeader(http.StatusOK)
	default:
		http.NotFound(w, r)
	}
}

func newFinishApps(t *testing.T, site http.Handler) (*AppManager, *fakeRunner) {
	t.Helper()
	srv := httptest.NewServer(site)
	t.Cleanup(srv.Close)
	d := &dockerState{hasDocker: true}
	runner := &fakeRunner{hook: d.hook}
	m := newTestApps(t, runner)
	m.siteURL = func(int) string { return srv.URL }
	m.setupPoll = 5 * time.Millisecond
	return m, runner
}

func wpRequest(extra map[string]string) *pb.DeployAppRequest {
	s := map[string]string{"db_host": "192.168.1.50", "db_password": "dbpassw0rd", "web_port": "8080"}
	for k, v := range extra {
		s[k] = v
	}
	return &pb.DeployAppRequest{App: "wordpress", Settings: s}
}

func TestWordPressSetupIsFinishedWithTheGivenPasswordAndNeverLeaksIt(t *testing.T) {
	site := &fakeWordPress{downFor: 2}
	m, runner := newFinishApps(t, site)
	require.NoError(t, m.Deploy(wpRequest(map[string]string{"admin_password": "AdminPassw0rd", "admin_user": "owner", "admin_email": "me@lab.example", "site_title": "Lab"})))
	m.Wait()

	site.mu.Lock()
	defer site.mu.Unlock()
	assert.True(t, site.installed)
	assert.Equal(t, 1, site.posts)
	assert.Equal(t, "AdminPassw0rd", site.submitted.Get("admin_password"))
	assert.Equal(t, "owner", site.submitted.Get("user_name"))
	assert.Equal(t, "me@lab.example", site.submitted.Get("admin_email"))
	assert.Equal(t, "Lab", site.submitted.Get("weblog_title"))

	for _, c := range runner.calls {
		assert.NotContains(t, strings.Join(c.args, " "), "AdminPassw0rd", "the admin password is never on a command line")
		for _, e := range c.env {
			assert.NotContains(t, e, "AdminPassw0rd", "nor in the container's environment")
		}
	}
	st, err := m.Status(context.Background(), "wordpress")
	require.NoError(t, err)
	assert.Equal(t, pb.AppPhase_APP_PHASE_RUNNING, st.Phase)
	assert.NotContains(t, st.Message, "first-time setup")
}

func TestWordPressSetupIsLeftAloneWithoutAnAdminPassword(t *testing.T) {
	site := &fakeWordPress{}
	m, _ := newFinishApps(t, site)
	require.NoError(t, m.Deploy(wpRequest(nil)))
	m.Wait()
	site.mu.Lock()
	defer site.mu.Unlock()
	assert.False(t, site.installed, "without a password the owner finishes the setup, as before")
	assert.Zero(t, site.posts)
}

func TestSomeoneElseFinishingTheSetupFirstIsReported(t *testing.T) {
	site := &fakeWordPress{installed: true}
	m, _ := newFinishApps(t, site)
	require.NoError(t, m.Deploy(wpRequest(map[string]string{"admin_password": "AdminPassw0rd"})))
	m.Wait()
	st, err := m.Status(context.Background(), "wordpress")
	require.NoError(t, err)
	assert.Equal(t, pb.AppPhase_APP_PHASE_RUNNING, st.Phase, "the site runs")
	assert.Contains(t, st.Message, "already set up by someone else")
	assert.Zero(t, site.posts, "nothing is submitted over an existing site")
}

func TestASiteThatNeverAnswersEndsWithAWarningNotAFailedDeploy(t *testing.T) {
	site := &fakeWordPress{downFor: 1 << 30}
	m, _ := newFinishApps(t, site)
	m.timeout = 150 * time.Millisecond
	require.NoError(t, m.Deploy(wpRequest(map[string]string{"admin_password": "AdminPassw0rd"})))
	m.Wait()
	st, err := m.Status(context.Background(), "wordpress")
	require.NoError(t, err)
	assert.Equal(t, pb.AppPhase_APP_PHASE_RUNNING, st.Phase)
	assert.Contains(t, st.Message, "Finish it yourself right away")
	assert.NotContains(t, st.Message, "AdminPassw0rd")
}

func TestWordPressAdminSettingsAreChecked(t *testing.T) {
	m := newTestApps(t, &fakeRunner{})
	for name, extra := range map[string]map[string]string{
		"short password": {"admin_password": "short"},
		"bad email":      {"admin_password": "AdminPassw0rd", "admin_email": "not an email"},
		"bad user":       {"admin_password": "AdminPassw0rd", "admin_user": "Bad User"},
		"markup title":   {"admin_password": "AdminPassw0rd", "site_title": "<script>"},
	} {
		err := m.Deploy(wpRequest(extra))
		require.Error(t, err, name)
		var inv invalidAppError
		assert.ErrorAs(t, err, &inv, name)
	}
}

// Real WordPress, gated: PI_WP_REAL=<base url> points at a freshly started wordpress container with its database.
func TestRealWordPressSetupIsFinished(t *testing.T) {
	base := os.Getenv("PI_WP_REAL")
	if base == "" {
		t.Skip("set PI_WP_REAL to the address of a new WordPress site to run this")
	}
	m := newTestApps(t, &fakeRunner{})
	m.siteURL = func(int) string { return base }
	m.setupPoll = time.Second
	v := map[string]string{"site_title": "Lab", "admin_user": "owner", "admin_password": "AdminPassw0rd", "admin_email": "me@lab.example"}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	require.NoError(t, finishWordPress(ctx, m, v, 0))
	done, err := wordPressInstalled(ctx, m.siteClient(), base)
	require.NoError(t, err)
	assert.True(t, done)
	// The same administrator again is still ours; any other password finds the site taken.
	require.NoError(t, finishWordPress(ctx, m, v, 0))
	other := map[string]string{"site_title": "Lab", "admin_user": "owner", "admin_password": "SomeOtherPassw0rd", "admin_email": "me@lab.example"}
	assert.ErrorIs(t, finishWordPress(ctx, m, other, 0), errSetupDone)
}

func TestASecondWebServerOnTheSameDatabaseDoesNotTouchTheSetup(t *testing.T) {
	site := &fakeWordPress{installed: true}
	m, _ := newFinishApps(t, site)
	require.NoError(t, m.Deploy(wpRequest(map[string]string{"admin_password": "AdminPassw0rd", "site_setup": "skip"})))
	m.Wait()
	st, err := m.Status(context.Background(), "wordpress")
	require.NoError(t, err)
	assert.NotContains(t, st.Message, "someone else")
	assert.Zero(t, site.posts)
	assert.Error(t, m.Deploy(wpRequest(map[string]string{"site_setup": "later"})), "only auto and skip are accepted")
}

// Someone else finishing the setup while the site is still starting must not be taken for this deploy's own work.
func TestASetupDoneByAnotherPersonWhileTheSiteWasStartingIsNotReportedAsOurs(t *testing.T) {
	site := &fakeWordPress{installed: true, downFor: 3}
	m, _ := newFinishApps(t, site)
	require.NoError(t, m.Deploy(wpRequest(map[string]string{"admin_password": "AdminPassw0rd"})))
	m.Wait()
	st, err := m.Status(context.Background(), "wordpress")
	require.NoError(t, err)
	assert.Contains(t, st.Message, "already set up by someone else")
	assert.Zero(t, site.posts)
}

// Our own form goes in, but another person's setup wins the race: their administrator is the one that works.
func TestALostRaceForTheSetupFormIsReportedAsTaken(t *testing.T) {
	site := &racedWordPress{fakeWordPress: &fakeWordPress{}}
	m, _ := newFinishApps(t, site)
	require.NoError(t, m.Deploy(wpRequest(map[string]string{"admin_password": "AdminPassw0rd"})))
	m.Wait()
	st, err := m.Status(context.Background(), "wordpress")
	require.NoError(t, err)
	assert.Contains(t, st.Message, "already set up by someone else")
}

// racedWordPress lets someone else's setup win just as ours is submitted.
type racedWordPress struct{ *fakeWordPress }

func (f *racedWordPress) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/wp-admin/install.php" && r.Method == http.MethodPost {
		f.mu.Lock()
		f.installed = true
		f.owner = url.Values{"user_name": {"someone"}, "admin_password": {"TheirPassword1"}}
		f.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		return
	}
	f.fakeWordPress.ServeHTTP(w, r)
}

// brokenSetup is a site whose setup form always fails, as when the database refuses the new tables.
type brokenSetup struct {
	mu    sync.Mutex
	posts int
	gets  int
}

func (f *brokenSetup) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.URL.Path == "/wp-login.php" && r.Method == http.MethodGet:
		f.gets++
		http.Redirect(w, r, "/wp-admin/install.php", http.StatusFound)
	case r.URL.Path == "/wp-admin/install.php" && r.Method == http.MethodPost:
		f.posts++
		http.Error(w, "database error", http.StatusInternalServerError)
	default:
		http.NotFound(w, r)
	}
}

func TestAFailingSetupFormIsRetriedWithAWaitAndStopsWhenTheTimeIsUp(t *testing.T) {
	site := &brokenSetup{}
	m, _ := newFinishApps(t, site)
	m.setupPoll = 50 * time.Millisecond
	m.timeout = 500 * time.Millisecond
	start := time.Now()
	require.NoError(t, m.Deploy(wpRequest(map[string]string{"admin_password": "AdminPassw0rd"})))
	m.Wait()
	took := time.Since(start)

	site.mu.Lock()
	defer site.mu.Unlock()
	assert.GreaterOrEqual(t, site.posts, 2, "it keeps trying")
	assert.LessOrEqual(t, site.posts, 12, "but waits between tries: 500ms at one try per 50ms is about ten")
	assert.LessOrEqual(t, site.gets, 24)
	assert.Less(t, took, 3*time.Second, "and gives up when the time is up")
	st, err := m.Status(context.Background(), "wordpress")
	require.NoError(t, err)
	assert.Contains(t, st.Message, "Finish it yourself right away")
}
