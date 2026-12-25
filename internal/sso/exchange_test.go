package sso

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

// A provider that looked at the code and said no has answered, and one that
// could not be asked has not. A refusal of this server itself is the second: its
// configuration is wrong, and nobody's sign-in is.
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
		"a 4xx that does not say why":              {says(400, `no`), ErrRejected, "400"},
		"a wrong secret, as a 400":                 {says(400, `{"error":"invalid_client"}`), ErrUnavailable, "invalid_client"},
		"a wrong secret, as a 401":                 {says(401, `{"error":"invalid_client"}`), ErrUnavailable, "invalid_client"},
		"a 401 that does not say why":              {says(401, `no`), ErrUnavailable, "401"},
		"a provider that is broken":                {says(500, `{"error":"invalid_grant"}`), ErrUnavailable, "invalid_grant"},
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
