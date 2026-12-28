package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/api/middleware"
	"github.com/dsyorkd/pi-controller/internal/services"
)

// cookieName is the refresh cookie for the test requests, which are made to example.com (port 443 once a trusted proxy
// says they came over HTTPS).
const cookieName = "pi_refresh_443"

// trustTestProxy makes the proxy address httptest uses (192.0.2.1) a trusted one.
func trustTestProxy(ac *middleware.AuthConfig) { ac.TrustedProxies = []string{"192.0.2.0/24"} }

// webPost is a request the way this controller's own page makes it.
func webPost(e *rotationEnv, path, token, body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", path, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Client-Type", "web")
	req.Header.Set("X-Forwarded-Proto", "https")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.srv.Router().ServeHTTP(rec, req)
	return rec
}

func cookieNamed(rec *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func webLogin(t *testing.T, e *rotationEnv) (*httptest.ResponseRecorder, *http.Cookie) {
	t.Helper()
	rec := webPost(e, "/api/v1/auth/login", "", `{"username":"admin","password":"`+rotationPassword+`"}`, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	ck := cookieNamed(rec, cookieName)
	require.NotNil(t, ck)
	return rec, ck
}

func refreshWithCookie(e *rotationEnv, ck *http.Cookie, headers map[string]string) *httptest.ResponseRecorder {
	h := map[string]string{"Cookie": ck.Name + "=" + ck.Value}
	for k, v := range headers {
		h[k] = v
	}
	return webPost(e, "/api/v1/auth/refresh", "", "", h)
}

func TestTheWebPageGetsItsRefreshTokenOnlyInAnHttpOnlyCookie(t *testing.T) {
	e := newRotationEnvWith(t, trustTestProxy)
	rec, ck := webLogin(t, e)

	assert.True(t, ck.HttpOnly)
	assert.True(t, ck.Secure)
	assert.Equal(t, http.SameSiteStrictMode, ck.SameSite)
	assert.Equal(t, "/api/v1/auth", ck.Path)
	assert.Positive(t, ck.MaxAge)
	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.NotEmpty(t, body["access_token"])
	assert.NotContains(t, body, "refresh_token", "a script on the page must never be given it")
}

func TestOverPlainHttpTheWebPageStillGetsTheTokenInTheBodySoReloadsKeepWorking(t *testing.T) {
	e := newRotationEnvWith(t, trustTestProxy)
	req := httptest.NewRequest("POST", "/api/v1/auth/login", bytes.NewBufferString(`{"username":"admin","password":"`+rotationPassword+`"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Client-Type", "web")
	rec := httptest.NewRecorder()
	e.srv.Router().ServeHTTP(rec, req) // example.com over http: a Secure cookie would be dropped
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Nil(t, cookieNamed(rec, cookieName))
	assert.Contains(t, rec.Body.String(), "refresh_token")
}

func TestOtherClientsStillGetTheRefreshTokenInTheBody(t *testing.T) {
	e := newRotationEnvWith(t, trustTestProxy)
	rec := post(e.srv, "POST", "/api/v1/auth/login", "", `{"username":"admin","password":"`+rotationPassword+`"}`)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Nil(t, cookieNamed(rec, cookieName))
	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.NotEmpty(t, body["refresh_token"])
}

func TestTheCookieRefreshesAndIsReplacedEachTime(t *testing.T) {
	e := newRotationEnvWith(t, trustTestProxy)
	old := services.SessionOverlap
	services.SessionOverlap = 10 * time.Millisecond
	t.Cleanup(func() { services.SessionOverlap = old })
	_, ck := webLogin(t, e)

	rec := refreshWithCookie(e, ck, map[string]string{"Origin": "http://example.com"}) // httptest's host is example.com
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	next := cookieNamed(rec, cookieName)
	require.NotNil(t, next)
	assert.NotEqual(t, ck.Value, next.Value)
	assert.NotContains(t, rec.Body.String(), "refresh_token")

	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, http.StatusUnauthorized, refreshWithCookie(e, ck, nil).Code, "the old one is spent")
}

func TestTheCookieIsRefusedFromAnotherSite(t *testing.T) {
	e := newRotationEnvWith(t, trustTestProxy)
	_, ck := webLogin(t, e)

	assert.Equal(t, http.StatusForbidden, refreshWithCookie(e, ck, map[string]string{"Origin": "https://evil.example"}).Code)
	assert.Equal(t, http.StatusForbidden, refreshWithCookie(e, ck, map[string]string{"Sec-Fetch-Site": "cross-site"}).Code)

	// Without the header that marks the web page, the cookie alone does nothing.
	req := httptest.NewRequest("POST", "/api/v1/auth/refresh", bytes.NewBufferString(""))
	req.AddCookie(ck)
	req.Header.Set("X-Forwarded-Proto", "https")
	rec := httptest.NewRecorder()
	e.srv.Router().ServeHTTP(rec, req)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// None of those used the token, so it still works from the page.
	assert.Equal(t, http.StatusOK, refreshWithCookie(e, ck, map[string]string{"Origin": "http://example.com"}).Code)
}

func TestSigningOutClearsTheCookie(t *testing.T) {
	e := newRotationEnvWith(t, trustTestProxy)
	rec, _ := webLogin(t, e)
	var body struct {
		Access string `json:"access_token"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))

	out := webPost(e, "/api/v1/auth/logout", body.Access, "", nil)
	require.Equal(t, http.StatusNoContent, out.Code)
	gone := cookieNamed(out, cookieName)
	require.NotNil(t, gone)
	assert.Negative(t, gone.MaxAge)
	assert.Empty(t, gone.Value)

	all := webPost(e, "/api/v1/auth/logout-all", body.Access, "", nil)
	if all.Code == http.StatusNoContent {
		assert.Negative(t, cookieNamed(all, cookieName).MaxAge)
	}
}

func TestAForgedForwardedProtoFromAnyoneElseIsNotBelieved(t *testing.T) {
	e := newRotationEnv(t) // no trusted proxy
	req := httptest.NewRequest("POST", "/api/v1/auth/login", bytes.NewBufferString(`{"username":"admin","password":"`+rotationPassword+`"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Client-Type", "web")
	req.Header.Set("X-Forwarded-Proto", "https") // anyone can send this
	rec := httptest.NewRecorder()
	e.srv.Router().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	for _, c := range rec.Result().Cookies() {
		assert.NotContains(t, c.Name, "pi_refresh", "no cookie was set, so a forged header cannot swap the page's token for one that is dropped")
	}
	assert.Contains(t, rec.Body.String(), "refresh_token")
}

func TestTwoControllersOnOneHostKeepTheirOwnCookies(t *testing.T) {
	e := newRotationEnvWith(t, trustTestProxy)
	login := func(host string) *http.Cookie {
		req := httptest.NewRequest("POST", "https://"+host+"/api/v1/auth/login", bytes.NewBufferString(`{"username":"admin","password":"`+rotationPassword+`"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Client-Type", "web")
		req.Header.Set("X-Forwarded-Proto", "https")
		rec := httptest.NewRecorder()
		e.srv.Router().ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		for _, c := range rec.Result().Cookies() {
			if strings.HasPrefix(c.Name, "pi_refresh") {
				return c
			}
		}
		t.Fatal("no cookie")
		return nil
	}
	a, b := login("pi.local:8080"), login("pi.local:9090")
	assert.Equal(t, "pi_refresh_8080", a.Name)
	assert.Equal(t, "pi_refresh_9090", b.Name)
	assert.NotEqual(t, a.Name, b.Name)
}

func TestTheCookieAloneSignsOutWithoutAnAccessToken(t *testing.T) {
	e := newRotationEnvWith(t, trustTestProxy)
	_, ck := webLogin(t, e)

	// Another site cannot do it, and neither can a request that is not the page's.
	assert.Equal(t, http.StatusForbidden, webPost(e, "/api/v1/auth/signout", "", "", map[string]string{"Cookie": ck.Name + "=" + ck.Value, "Origin": "https://evil.example"}).Code)
	assert.Equal(t, http.StatusOK, refreshWithCookie(e, ck, map[string]string{"Origin": "http://example.com"}).Code, "the session was still good")

	// The page, with no access token at all, ends its session and the cookie goes.
	_, ck = webLogin(t, e)
	rec := webPost(e, "/api/v1/auth/signout", "", "", map[string]string{"Cookie": ck.Name + "=" + ck.Value, "Origin": "http://example.com"})
	require.Equal(t, http.StatusNoContent, rec.Code)
	gone := cookieNamed(rec, cookieName)
	require.NotNil(t, gone)
	assert.Negative(t, gone.MaxAge)
	assert.Equal(t, http.StatusUnauthorized, refreshWithCookie(e, ck, nil).Code, "the session on the controller is over")
}
