package auth

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

type fakeRunner struct {
	stdin string
	name  string
	args  []string

	out string
	err error

	bounded bool // whether it was given a time to be done by
}

func (f *fakeRunner) Run(ctx context.Context, stdin, name string, args ...string) (string, error) {
	f.stdin, f.name, f.args = stdin, name, args
	_, f.bounded = ctx.Deadline()
	return f.out, f.err
}

func TestAuthenticate(t *testing.T) {
	for name, tt := range map[string]struct {
		out     string
		err     error
		want    bool
		wantErr bool
	}{
		"accepted":              {out: "OK\n", want: true},
		"accepted with message": {out: "OK user=alice\n", want: true},
		// A no without a reason is what an outage looks like; see
		// TestWhatNtlmAuthSays for the ones that have one.
		"rejected":              {out: "ERR\n", wantErr: true},
		"rejected with message": {out: "ERR Wrong password\n", wantErr: true},
		// A helper that cannot run is not a wrong password. Reporting it as one
		// would make every user look like they had forgotten theirs at once, and
		// send whoever is debugging it to the wrong place.
		"helper failed": {err: errors.New("exit status 1"), wantErr: true},
		// Likewise an answer in a shape this does not recognise: the assumption
		// about what is being asked no longer holds, and guessing "denied" would
		// hide that behind what looks like ordinary user error.
		"no verdict": {out: "NT_STATUS_OK\n", wantErr: true},
		"empty":      {out: "", wantErr: true},
		// squid's "broken helper" answer, and the reply the WRONG helper protocol
		// gives. The first version of this code spoke ntlm-server-1, which answers
		// "Authenticated: No" to a correct password — reporting that as a denial
		// would have made every login look like a typo.
		"broken helper":  {out: "BH\n", wantErr: true},
		"wrong protocol": {out: "Authenticated: No\n.\n", wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			r := &fakeRunner{out: tt.out, err: tt.err}
			got, err := NTLM{Runner: r}.Authenticate(context.Background(), "skim", "hunter2")

			if tt.wantErr {
				if err == nil {
					t.Fatalf("want an error, got ok=%v", got)
				}
				if !errors.Is(err, ErrUnavailable) {
					t.Errorf("error should be ErrUnavailable so a caller can tell it from a denial: %v", err)
				}
				if got {
					t.Error("a failed check must never report success")
				}
				return
			}
			if err != nil {
				t.Fatalf("Authenticate: %v", err)
			}
			if got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

// What ntlm_auth of Samba 4.22.11 (Debian trixie) wrote, asked as NTLM asks it and
// copied as it came but for the lines about reading smb.conf, of which one case
// keeps its four. It exited with 0 every time it answered at all.
const (
	saidRight  = ":  (0x0)\nOK\n"
	saidWrong  = "NT_STATUS_WRONG_PASSWORD: When trying to update a password, this return status indicates that the value provided as the current password is not correct. (0xc000006a)\nERR\n"
	saidNobody = "NT_STATUS_NO_SUCH_USER: The specified account does not exist. (0xc0000064)\nERR\n"
	saidOff    = "NT_STATUS_ACCOUNT_DISABLED: The referenced account is currently disabled and cannot be logged on to. (0xc0000072)\nERR\n"
	saidLocked = "NT_STATUS_ACCOUNT_LOCKED_OUT: The user account has been automatically locked because too many invalid logon attempts or password change attempts have been requested. (0xc0000234)\nERR\n"
	saidEnded  = "NT_STATUS_ACCOUNT_EXPIRED: The user account has expired. (0xc0000193)\nERR\n"
	saidOld    = "NT_STATUS_PASSWORD_EXPIRED: The user account password has expired. (0xc0000071)\nERR\n"
	saidChange = "NT_STATUS_PASSWORD_MUST_CHANGE: The user password must be changed before logging on the first time. (0xc0000224)\nERR\n"
	// Not recorded, unlike the rest: it is a domain controller's, and is written
	// here from Samba's own table of statuses.
	saidEither = "NT_STATUS_LOGON_FAILURE: The attempted logon is invalid. This is either due to a bad username or authentication information. (0xc000006d)\nERR\n"
	// The same for a right password and a wrong one, with winbindd killed and in
	// the moment before one that was just started listens.
	saidGone = "could not obtain winbind domain name!\nReading winbind reply failed! (0x01)\n:  (0x0)\nERR\n"

	readingConf = "lp_load_ex: refreshing parameters\nInitialising global parameters\nProcessing section \"[global]\"\nadded interface eth0 ip=172.16.0.5 bcast=172.16.0.255 netmask=255.255.255.0\n"
)

// Only an answer about the person is a wrong password. That nobody could be asked
// is not, though ntlm_auth says ERR to that as well.
func TestWhatNtlmAuthSays(t *testing.T) {
	for name, tt := range map[string]struct {
		out     string
		err     error
		want    bool
		wantErr bool
	}{
		"a right password":                  {out: saidRight, want: true},
		"a wrong password":                  {out: saidWrong},
		"after what it says of smb.conf":    {out: readingConf + saidWrong},
		"a name with no account":            {out: saidNobody},
		"either, by a domain controller":    {out: saidEither},
		"a disabled account":                {out: saidOff},
		"a locked account":                  {out: saidLocked},
		"an account past its end":           {out: saidEnded},
		"a password past its end":           {out: saidOld},
		"a password that is to be changed":  {out: saidChange},
		"winbindd killed, or not ready yet": {out: saidGone, wantErr: true},
		// It says nothing at all, and is ended.
		"winbindd stopped": {err: errors.New("signal: killed"), wantErr: true},

		// Not seen, and so not known to be about the person.
		"a status that is not known": {out: "NT_STATUS_NO_LOGON_SERVERS: No logon servers are currently available to service the logon request. (0xc000005e)\nERR\n", wantErr: true},
		"a known one, in prose":      {out: "could not tell NT_STATUS_WRONG_PASSWORD: from the rest (0xc000006a)\nERR\n", wantErr: true},
		"a reason and no verdict":    {out: "NT_STATUS_WRONG_PASSWORD: Wrong. (0xc000006a)\n", wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			r := &fakeRunner{out: tt.out, err: tt.err}
			got, err := NTLM{Runner: r}.Authenticate(context.Background(), "alice", "hunter2")
			if got != tt.want || (err != nil) != tt.wantErr || (err != nil && !errors.Is(err, ErrUnavailable)) {
				t.Errorf("= %v, %v; want %v, an error: %v", got, err, tt.want, tt.wantErr)
			}
			if !r.bounded {
				t.Error("it may take for ever")
			}
		})
	}
}

// At debug level 10 ntlm_auth writes the line it was sent. Nothing it wrote is
// repeated, and the level is said whatever smb.conf has.
func TestWhatNtlmAuthWroteIsNotRepeated(t *testing.T) {
	r := &fakeRunner{out: "Got 'alice hunter2' from squid (length: 13).\n"}
	_, err := NTLM{Runner: r}.Authenticate(context.Background(), "alice", "hunter2")
	if err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("= %v", err)
	}
	if !slices.Contains(r.args, "--debuglevel=3") {
		t.Errorf("asked with %q", r.args)
	}
}

// argv is world-readable through /proc. A password passed as `--password=` would
// be visible to every user on the machine for the lifetime of the call — which
// on a file server means every user whose files this is meant to protect.
func TestPasswordNeverReachesTheCommandLine(t *testing.T) {
	const secret = "correct horse battery staple"
	r := &fakeRunner{out: "OK\n"}
	if _, err := (NTLM{Runner: r}).Authenticate(context.Background(), "skim", secret); err != nil {
		t.Fatal(err)
	}

	for _, a := range append([]string{r.name}, r.args...) {
		if strings.Contains(a, secret) {
			t.Fatalf("the password appears in argv: %q", a)
		}
		if strings.Contains(strings.ToLower(a), "password") {
			t.Errorf("argv carries a password-ish flag: %q", a)
		}
	}
	if !strings.Contains(r.stdin, "correct%20horse%20battery%20staple") {
		t.Errorf("the password should be passed over stdin, encoded: %q", r.stdin)
	}
}

// The request is one line, with a space between the two fields. Encoding makes
// both of those unrepresentable inside a value, so no credential can restructure
// the request no matter what it contains.
func TestCredentialsCannotRestructureTheRequest(t *testing.T) {
	r := &fakeRunner{out: "OK\n"}
	_, err := (NTLM{Runner: r}).Authenticate(context.Background(), "skim", "x\nbob y\n")
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(r.stdin, "\n"); n != 1 {
		t.Errorf("stdin has %d newlines, want exactly the terminator: %q", n, r.stdin)
	}
	if n := strings.Count(r.stdin, " "); n != 1 {
		t.Errorf("stdin has %d spaces, want exactly the field separator: %q", n, r.stdin)
	}
}

// ntlm_auth unescapes both fields unconditionally, so a literal '%' that is not
// encoded arrives as the start of an escape and the password is simply wrong.
// This is a correctness requirement, not only a safety one — and it was found by
// measuring the real helper, not by reading about it.
func TestPercentIsEncoded(t *testing.T) {
	r := &fakeRunner{out: "OK\n"}
	if _, err := (NTLM{Runner: r}).Authenticate(context.Background(), "skim", "a%b"); err != nil {
		t.Fatal(err)
	}
	user, pass, ok := strings.Cut(strings.TrimSuffix(r.stdin, "\n"), " ")
	if !ok {
		t.Fatalf("stdin has no field separator: %q", r.stdin)
	}
	if user != "skim" {
		t.Errorf("user field = %q", user)
	}
	if pass != "a%25b" {
		t.Errorf("password field = %q, want a%%25b", pass)
	}
}

// A name that could not belong to an account, and an empty password, are refused
// before anything is executed. The empty case matters on its own: ntlm_auth will
// accept it against an account whose hash was never set, and that is not an
// invariant to inherit from another component.
func TestRefusedWithoutRunning(t *testing.T) {
	for name, tt := range map[string]struct{ user, pass string }{
		"empty user":      {"", "pw"},
		"uppercase":       {"Skim", "pw"},
		"leading dash":    {"-skim", "pw"},
		"newline in name": {"skim\nAuthenticated: yes", "pw"},
		"path separator":  {"../root", "pw"},
		"leading dot":     {".hidden", "pw"},
		"dot dot":         {"..", "pw"},
		"too long":        {strings.Repeat("a", 33), "pw"},
		"empty password":  {"skim", ""},
	} {
		t.Run(name, func(t *testing.T) {
			r := &fakeRunner{out: "OK\n"}
			got, err := (NTLM{Runner: r}).Authenticate(context.Background(), tt.user, tt.pass)
			if err != nil {
				t.Fatalf("should be a plain denial, not an error: %v", err)
			}
			if got {
				t.Error("must not authenticate")
			}
			if r.name != "" {
				t.Errorf("nothing should have been executed, ran %q %v", r.name, r.args)
			}
		})
	}
}

// `firstname.lastname` is what most organisations call people, and usersync
// creates exactly those accounts (its roster.NamePattern allows a dot). If this
// package refused them, the account would exist, mount over SMB, and answer the
// web login with the same 401 as a wrong password -- with nothing anywhere
// saying why.
func TestDottedNamesAreAllowedThrough(t *testing.T) {
	for _, user := range []string{"minseok.yang", "seunghyun.hwang", "a.b.c"} {
		t.Run(user, func(t *testing.T) {
			r := &fakeRunner{out: "OK\n"}
			ok, err := (NTLM{Runner: r}).Authenticate(context.Background(), user, "pw")
			if err != nil {
				t.Fatal(err)
			}
			if !ok {
				t.Error("must authenticate")
			}
			if r.name == "" {
				t.Fatal("refused before running; the name never reached ntlm_auth")
			}
			if !strings.Contains(r.stdin, user) {
				t.Errorf("stdin %q does not carry the name", r.stdin)
			}
		})
	}
}

func TestBinaryIsOverridable(t *testing.T) {
	r := &fakeRunner{out: "OK\n"}
	if _, err := (NTLM{Runner: r, Path: "/usr/bin/ntlm_auth"}).Authenticate(context.Background(), "skim", "pw"); err != nil {
		t.Fatal(err)
	}
	if r.name != "/usr/bin/ntlm_auth" {
		t.Errorf("ran %q, want the configured path", r.name)
	}
}
