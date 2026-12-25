package sso

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

// A provider that looked at the code and said no has answered, and one that
// could not be asked has not. A refusal that is not of the code is the second:
// this server's configuration is wrong or it asks too often, and nobody's sign-in
// is at fault.
func TestARefusedCodeIsNotAnUnreachableProvider(t *testing.T) {
	says := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
	}
	for name, tc := range map[string]struct {
		token http.HandlerFunc
		want  error
		// said is what has to be in the error, which is what the log gets.
		said string
	}{
		"a code already used, or a wrong verifier": {says(400, `{"error":"invalid_grant"}`), ErrRejected, "invalid_grant"},
		"a 400 that does not say why":              {says(400, `no`), ErrUnavailable, "400"},
		"too many requests":                        {says(429, `{"error":"slow_down"}`), ErrUnavailable, "slow_down"},
		"a client that may not do this":            {says(400, `{"error":"unauthorized_client"}`), ErrUnavailable, "unauthorized_client"},
		"a request it does not understand":         {says(400, `{"error":"invalid_request"}`), ErrUnavailable, "invalid_request"},
		"a wrong secret, as a 400":                 {says(400, `{"error":"invalid_client"}`), ErrUnavailable, "invalid_client"},
		"a wrong secret, as a 401":                 {says(401, `{"error":"invalid_client"}`), ErrUnavailable, "invalid_client"},
		"a 401 that does not say why":              {says(401, `no`), ErrUnavailable, "401"},
		"a provider that is broken":                {says(500, `{"error":"server_error"}`), ErrUnavailable, "server_error"},
		"a connection that is dropped":             {func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, ErrUnavailable, "EOF"},
	} {
		t.Run(name, func(t *testing.T) {
			i := newIssuer(t)
			i.token = tc.token
			got, err := i.signIn(t, Config{})
			if !errors.Is(err, tc.want) || errors.Is(err, ErrRejected) == errors.Is(err, ErrUnavailable) {
				t.Fatalf("signIn = %+v, %v; want %v", got, err, tc.want)
			}
			if !strings.Contains(err.Error(), tc.said) {
				t.Errorf("err = %v; want %q in it", err, tc.said)
			}
		})
	}
}
