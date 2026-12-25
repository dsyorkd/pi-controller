package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// A new WordPress site has no administrator until someone finishes its setup page, and whoever opens it first becomes
// the administrator, with the power to upload code. When the caller gives an admin password the agent finishes the
// setup itself, as soon as the site answers, so there is never a window in which the page is open to anyone.

var (
	appEmailPattern = regexp.MustCompile(`^[A-Za-z0-9._%+-]{1,64}@[A-Za-z0-9.-]{1,200}\.[A-Za-z]{2,24}$`)
	appTitlePattern = regexp.MustCompile(`^[^\x00-\x1f<>&"']{1,100}$`)
	adminUserCheck  = checkPattern(regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`), "must be lowercase letters, digits and underscores, starting with a letter (32 at most)")
)

// allowEmpty lets an empty value through, so a setting can be left out.
func allowEmpty(check func(string) error) func(string) error {
	return func(v string) error {
		if v == "" {
			return nil
		}
		return check(v)
	}
}

var (
	emailCheck = checkPattern(appEmailPattern, "must be an email address")
	titleCheck = checkPattern(appTitlePattern, "must be 1 to 100 characters without quotes, angle brackets or &")
)

// finisher returns the step to run once the app's container has started, or nil when the caller asked for none.
func (a *appSpec) finisher(given map[string]string) func(ctx context.Context, m *AppManager, web int) error {
	if a.finish == nil {
		return nil
	}
	v := map[string]string{}
	for _, st := range a.settings {
		val := given[st.name]
		if val == "" {
			val = st.def
		}
		v[st.name] = val
	}
	if v["admin_password"] == "" || v["site_setup"] == "skip" {
		return nil
	}
	return func(ctx context.Context, m *AppManager, web int) error { return a.finish(ctx, m, v, web) }
}

// beforeRun returns the step that makes the app's folders on the node, or nil when the app has none.
func (a *appSpec) beforeRun(given map[string]string, appDir string) func() error {
	if a.prepareData == nil {
		return nil
	}
	v := map[string]string{}
	for _, st := range a.settings {
		val := given[st.name]
		if val == "" {
			val = st.def
		}
		v[st.name] = val
	}
	return func() error { return a.prepareData(v, appDir) }
}

// errSetupDone says the site was already set up by someone else before the agent got there.
var errSetupDone = errors.New("the site was already set up by someone else; check its administrators")

const setupPoll = 3 * time.Second

// finishWordPress submits WordPress's own setup form with a password the caller generated. It never prints the
// password. The result is checked through the login page, which stops redirecting to the setup page once installed.
func finishWordPress(ctx context.Context, m *AppManager, v map[string]string, web int) error {
	base := m.siteBase(web)
	client := m.siteClient()
	form := url.Values{
		"weblog_title":    {v["site_title"]},
		"user_name":       {v["admin_user"]},
		"admin_password":  {v["admin_password"]},
		"admin_password2": {v["admin_password"]},
		"admin_email":     {v["admin_email"]},
		"blog_public":     {"0"}, // a new lab site stays out of search engines
		"Submit":          {"Install WordPress"},
		"language":        {""},
	}
	var last error
	for {
		done, err := wordPressInstalled(ctx, client, base)
		if err == nil && done {
			// Installed, but by whom? Only the administrator made here proves the site is ours: if someone else got
			// there first (even while the site was still starting) their login is the one that works.
			if adminLoginWorks(ctx, client, base, v["admin_user"], v["admin_password"]) {
				return nil
			}
			return errSetupDone
		}
		if err == nil {
			req, rerr := http.NewRequestWithContext(ctx, http.MethodPost, base+"/wp-admin/install.php?step=2", strings.NewReader(form.Encode()))
			if rerr != nil {
				return rerr
			}
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			resp, perr := client.Do(req)
			if perr == nil {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
				resp.Body.Close()
				last = fmt.Errorf("the setup form answered %d", resp.StatusCode)
			} else {
				last = perr
			}
			// Ask at once whether the form took, and whose site it is; if it did not, wait before the next try.
			if done, cerr := wordPressInstalled(ctx, client, base); cerr == nil && done {
				continue
			}
		} else {
			last = err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("could not finish the WordPress setup before the time ran out: %v", last)
		case <-time.After(m.setupPoll):
		}
	}
}

// adminLoginWorks signs in with the administrator made for this deploy. WordPress answers a good login with a
// redirect to the dashboard and a bad one with the login form again.
func adminLoginWorks(ctx context.Context, client *http.Client, base, user, password string) bool {
	form := url.Values{"log": {user}, "pwd": {password}, "wp-submit": {"Log In"}, "testcookie": {"1"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/wp-login.php", strings.NewReader(form.Encode()))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(&http.Cookie{Name: "wordpress_test_cookie", Value: "WP Cookie check"})
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	return resp.StatusCode >= 300 && resp.StatusCode < 400 && strings.Contains(resp.Header.Get("Location"), "wp-admin")
}

// wordPressInstalled asks the login page: it redirects to the setup page until a site exists.
func wordPressInstalled(ctx context.Context, client *http.Client, base string) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/wp-login.php", nil)
	if err != nil {
		return false, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	switch {
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return false, nil
	case resp.StatusCode == http.StatusOK:
		return true, nil
	}
	return false, fmt.Errorf("the site answered %d", resp.StatusCode)
}

func (m *AppManager) siteBase(web int) string {
	if m.siteURL != nil {
		return m.siteURL(web)
	}
	return fmt.Sprintf("http://127.0.0.1:%d", web)
}

func (m *AppManager) siteClient() *http.Client {
	return &http.Client{
		Timeout:       30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}
