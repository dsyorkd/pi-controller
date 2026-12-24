package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/services"
)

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
	ck := cookieNamed(rec, "pi_refresh")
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
	e := newRotationEnv(t)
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
	e := newRotationEnv(t)
	req := httptest.NewRequest("POST", "/api/v1/auth/login", bytes.NewBufferString(`{"username":"admin","password":"`+rotationPassword+`"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Client-Type", "web")
	rec := httptest.NewRecorder()
	e.srv.Router().ServeHTTP(rec, req) // example.com over http: a Secure cookie would be dropped
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Nil(t, cookieNamed(rec, "pi_refresh"))
	assert.Contains(t, rec.Body.String(), "refresh_token")
}

func TestOtherClientsStillGetTheRefreshTokenInTheBody(t *testing.T) {
	e := newRotationEnv(t)
	rec := post(e.srv, "POST", "/api/v1/auth/login", "", `{"username":"admin","password":"`+rotationPassword+`"}`)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Nil(t, cookieNamed(rec, "pi_refresh"))
	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.NotEmpty(t, body["refresh_token"])
}

func TestTheCookieRefreshesAndIsReplacedEachTime(t *testing.T) {
	e := newRotationEnv(t)
	old := services.SessionOverlap
	services.SessionOverlap = 10 * time.Millisecond
	t.Cleanup(func() { services.SessionOverlap = old })
	_, ck := webLogin(t, e)

	rec := refreshWithCookie(e, ck, map[string]string{"Origin": "http://example.com"}) // httptest's host is example.com
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	next := cookieNamed(rec, "pi_refresh")
	require.NotNil(t, next)
	assert.NotEqual(t, ck.Value, next.Value)
	assert.NotContains(t, rec.Body.String(), "refresh_token")

	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, http.StatusUnauthorized, refreshWithCookie(e, ck, nil).Code, "the old one is spent")
}

func TestTheCookieIsRefusedFromAnotherSite(t *testing.T) {
	e := newRotationEnv(t)
	_, ck := webLogin(t, e)

	assert.Equal(t, http.StatusForbidden, refreshWithCookie(e, ck, map[string]string{"Origin": "https://evil.example"}).Code)
	assert.Equal(t, http.StatusForbidden, refreshWithCookie(e, ck, map[string]string{"Sec-Fetch-Site": "cross-site"}).Code)

	// Without the header that marks the web page, the cookie alone does nothing.
	req := httptest.NewRequest("POST", "/api/v1/auth/refresh", bytes.NewBufferString(""))
	req.AddCookie(ck)
	rec := httptest.NewRecorder()
	e.srv.Router().ServeHTTP(rec, req)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// None of those used the token, so it still works from the page.
	assert.Equal(t, http.StatusOK, refreshWithCookie(e, ck, map[string]string{"Origin": "http://example.com"}).Code)
}

func TestSigningOutClearsTheCookie(t *testing.T) {
	e := newRotationEnv(t)
	rec, _ := webLogin(t, e)
	var body struct {
		Access string `json:"access_token"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))

	out := webPost(e, "/api/v1/auth/logout", body.Access, "", nil)
	require.Equal(t, http.StatusNoContent, out.Code)
	gone := cookieNamed(out, "pi_refresh")
	require.NotNil(t, gone)
	assert.Negative(t, gone.MaxAge)
	assert.Empty(t, gone.Value)

	all := webPost(e, "/api/v1/auth/logout-all", body.Access, "", nil)
	if all.Code == http.StatusNoContent {
		assert.Negative(t, cookieNamed(all, "pi_refresh").MaxAge)
	}
}
