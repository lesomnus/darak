// Command darak serves the file server's web API.
//
// It runs privileged, because it has to start a helper as each requesting user,
// and it does no file access of its own: every path is resolved by that helper,
// with that user's credentials. See docs/helper-protocol.md and nas-design.md.
//
// `darak ui` is the other half: the interface, served unprivileged from a
// directory (ui.go). The API server either starts it as a child (-ui-dir) or is
// pointed at one deployed elsewhere (-ui-upstream).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/lesomnus/darak/internal/activity"
	"github.com/lesomnus/darak/internal/admin"
	"github.com/lesomnus/darak/internal/auth"
	"github.com/lesomnus/darak/internal/helperpool"
	"github.com/lesomnus/darak/internal/identity"
	"github.com/lesomnus/darak/internal/live"
	"github.com/lesomnus/darak/internal/run"
	"github.com/lesomnus/darak/internal/server"
	"github.com/lesomnus/darak/internal/share"
	"github.com/lesomnus/darak/internal/sso"
	"github.com/lesomnus/darak/internal/token"
	"github.com/lesomnus/darak/internal/uiproc"
	"github.com/lesomnus/darak/internal/vfs"
)

func main() {
	run := realMain
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "ui":
			run = func() error { return runUI(os.Args[2:]) }
		case "healthcheck":
			run = func() error { return healthcheck(os.Getenv("DARAK_HEALTH_URL")) }
		}
	}
	if err := run(); err != nil {
		slog.Error("darak", "err", err)
		os.Exit(1)
	}
}

// logLevels are what -log-level takes, from the most that is written to the least.
var logLevels = []slog.Level{slog.LevelDebug, slog.LevelInfo, slog.LevelWarn, slog.LevelError}

// setLogLevel has the log written from this level up. It is the level of the
// logger slog starts with and not another logger, so a line looks as it always
// has. Only these names: slog reads others, such as info+2, which nothing here
// writes anything at.
func setLogLevel(name string) error {
	names := make([]string, len(logLevels))
	for i, v := range logLevels {
		names[i] = strings.ToLower(v.String())
		if name == names[i] {
			slog.SetLogLoggerLevel(v)
			return nil
		}
	}
	return fmt.Errorf("-log-level %q: want one of %s", name, strings.Join(names, ", "))
}

func realMain() error {
	var (
		addr          = flag.String("addr", ":8080", "listen address")
		root          = flag.String("root", "/srv/data", "the data tree to serve")
		helperBin     = flag.String("helper", "darak-helper", "path to the helper binary")
		ntlmAuthBin   = flag.String("ntlm-auth", "ntlm_auth", "path to ntlm_auth")
		smbpasswdBin  = flag.String("smbpasswd", "smbpasswd", "path to smbpasswd, used when somebody changes their own password")
		sessionTTL    = flag.Duration("session-ttl", 12*time.Hour, "how long a login lasts")
		secureCookies = flag.Bool("secure-cookies", true, "mark the session cookie Secure (turn off only for plain-HTTP development)")
		hsts          = flag.Duration("hsts", 0, "send Strict-Transport-Security with this max-age, e.g. 24h, telling browsers to open this host over HTTPS only; 0 sends none. While they remember it, an expired or replaced certificate locks everybody out with no way past the warning, and taking the flag away does not make them forget. Not sent with -secure-cookies=false unless -tls-cert is set")
		idleTimeout   = flag.Duration("helper-idle-timeout", helperpool.DefaultIdleTimeout, "how long an unused helper is kept")
		maxHelpers    = flag.Int("max-helpers", helperpool.DefaultMaxHelpers, "cap on concurrently running helpers")
		credsTTL      = flag.Duration("creds-ttl", helperpool.DefaultCredsTTL, "how long a credential lookup is reused; also the delay before a group change takes effect")
		maxUpload     = flag.Int64("max-upload", 64<<30, "largest accepted request body in bytes")
		uploadIdle    = flag.Duration("upload-idle-timeout", 5*time.Minute, "how long an upload may go without a byte of it arriving before it is given up; not a limit on the whole upload. 0 is no limit, and a client that stops then holds a helper for as long as it likes")
		sharesFile    = flag.String("shares", "/var/lib/darak/shares.json", "where share links are kept; must NOT be on the data volume")
		freeFailures  = flag.Int("password-free-failures", server.DefaultFreeFailures, "how many times in a row a password may be wrong, on signing in, on changing it and on a share link's form, before the next attempt has to wait: 1s, doubling with each further failure up to -password-max-wait. Counted per account (or link) and client address, in memory, by each replica for itself. 0 turns the limit off")
		maxWait       = flag.Duration("password-max-wait", server.DefaultMaxWait, "the longest an attempt at a password has to wait after failures; 0 turns the limit off")
		forwardedFor  = flag.Bool("forwarded-for", false, "take a client's address from the last entry of X-Forwarded-For, the one the reverse proxy appends, instead of from the connection. Only for a server that nothing but its reverse proxy can reach: anybody else could put any address there and never have to wait")
		cookieKeyFile = flag.String("cookie-key-file", "", "file holding the session-cookie signing key (HMAC), from which the one for share-unlock cookies is derived; empty uses a random per-process key — single replica only")
		epochsFile    = flag.String("session-epochs", "/var/lib/darak/session-epochs.json", "shared file of which sessions were closed: per-user not-before times, and the sessions that were signed out of; must NOT be on the data volume. Empty keeps them in memory: for a single replica only, and forgotten on restart. While the file cannot be read every session is refused; repair it or delete it (deleting forgets which sessions were closed; they still end at their own expiry)")
		uiDir         = flag.String("ui-dir", "", "the built interface, served by `darak ui` started as -ui-user; empty serves none unless -ui-upstream")
		uiUser        = flag.String("ui-user", "65533:65533", "who the interface process runs as: a name, or uid:gid; never root, and not -anonymous-user's uid. The default is not nobody because nobody is the usual -anonymous-user")
		uiUpstream    = flag.String("ui-upstream", "", "URL of a `darak ui` deployed separately, proxied at /; exclusive with -ui-dir")
		tlsCert       = flag.String("tls-cert", "", "PEM certificate chain; serves HTTPS when set together with -tls-key")
		tlsKey        = flag.String("tls-key", "", "PEM private key")
		allowRemapped = flag.Bool("allow-remapped-uids", false, "start even though uids here are not the numbers on disk (see the error this suppresses)")
		adminGroup    = flag.String("admin-group", admin.DefaultGroup, "POSIX group whose members may use the operator page; empty disables it")
		anonymousUser = flag.String("anonymous-user", "", "OS account to serve unauthenticated web requests as, for public (roster `anonymous:`) folders; must exist in NSS, be in no group, and have no SMB credential. Empty disables anonymous access entirely")
		liveOverlay   = flag.String("live-overlay", "", "the live layer of the roster: where a permission changed from the web (members, owners, readers, suspensions) is written, for usersync to merge over the git roster and apply in every pod within seconds. Must be the path usersync.yaml's `overlay:` names. Empty means permissions are changed in the roster only")
		liveStatus    = flag.String("live-status", "", "directory each pod's usersync reports what it applied in (usersync watch --status-dir), so a change can be shown as landed everywhere rather than just written")
		usageInterval = flag.Duration("usage-interval", 30*time.Minute, "how often per-user disk usage is remeasured")
		activityDir   = flag.String("activity", "/var/lib/darak/activity", "where the who-changed-what record is kept; empty disables it")
		activityKeep  = flag.Duration("activity-keep", activity.DefaultKeep, "how long to keep activity records (permanent retention is a backup's job)")
		smbLog        = flag.String("smb-log", "/var/log/samba/audit.log", "smbd's log, read for full_audit records; empty disables the SMB half")
		logLevel      = flag.String("log-level", "info", "the least that is written to the log: debug, info, warn or error. debug adds why each key that does not work was refused; anybody can send those, so it is for finding something out and not for every day. warn and error leave out records of who changed or was shown a password")
		trusted       []string
		brandName     = flag.String("brand-name", server.DefaultBrandName, "what the interface calls this installation, in the corner and in the page title")
		brandLogo     = flag.String("brand-logo", "", "image file to draw in the corner instead of the built-in mark (svg, png, jpg, webp, gif, avif, ico; read once at startup)")

		oidcIssuer     = flag.String("oidc-issuer", "", "OpenID Connect issuer URL; enables signing in with the company account (everything else here is ignored when empty)")
		oidcClientID   = flag.String("oidc-client-id", "", "the application registered with the provider")
		oidcSecretFile = flag.String("oidc-client-secret-file", "", "file holding the client secret; a file rather than a flag because argv is world-readable through /proc")
		oidcRedirect   = flag.String("oidc-redirect-url", "", "the callback URL registered with the provider, e.g. https://darak.example.com/api/sso/callback")
		oidcDomains    = flag.String("oidc-email-domains", "", "comma-separated address domains to accept; required with -oidc-issuer, because an address's local part names the account it signs in to")
		tokenRoster    = flag.String("token-roster", "", "the identity service's data plane over HTTP (lesomnus/roster, server.http — not roster.yaml), whose keys people may use on the file routes instead of a password. Needs -oidc-issuer to be that service's issuer. Empty takes no keys")
		tokenKeyFile   = flag.String("token-roster-key-file", "", "file holding this server's own key at -token-roster")
		tokenTenant    = flag.String("token-roster-tenant", "", "whose people these are at -token-roster, by alias")
		tokenGroup     = flag.String("token-roster-group", "", "the group there that holds /darak.FileService/Read and /Write, by alias; somebody who signs in with the company account is put in it, so that they can make a key. Empty leaves that to whoever runs the service")
		tokenApp       = flag.String("token-roster-app", "", "what this server is called at -token-roster, by alias. With -token-roster-account, people make, see and end their keys from the web here")
		tokenAccount   = flag.String("token-roster-account", "", "the account app of -token-roster, as a browser reaches it, e.g. https://account.example.com: where a person says yes to a key being made. Its `account.terminal` has to be on")
		tokenAudience  = flag.String("token-audience", "", "what -oidc-issuer calls this server's API, a URL such as https://nas.example.com/api: an app somebody is signed in to may use the file routes as them with an access token for it and nothing else. It is the API's own name and must not be a client id. Needs -token-roster; empty takes none")
		loginsFile     = flag.String("sso-logins", "/var/lib/darak/sso-logins.json", "who last signed in to each account with the company account, which is what a key is matched to an account by; must NOT be on the data volume")
		oldPinsFile    = flag.String("sso-old-pins", "/var/lib/darak/identities.json", "the mapping file darak kept before accounts were the roster's to say (lesomnus/darak#59): read once, when -sso-logins does not exist yet, so that keys keep finding their accounts. Never written. Empty reads none")
		journalFile    = flag.String("identity-journal", "/var/lib/darak/identity-journal.jsonl", "append-only record of who started signing in to which account; empty disables it")
		usersyncBin    = flag.String("usersync", "usersync", "the usersync binary, which reads the roster: whose an account is (sso_subject) is asked of it")
	)
	flag.Func("trusted-origin", "an origin besides this server's own whose pages may change things here as whoever is signed in, as a browser writes it: https://files.example.com, with the port if it is not the usual one and no path. "+
		"Repeatable; none by default. Needed only where a proxy in front replaces the Host header: a browser that sends no Sec-Fetch-Site (one from before 2023, or any over plain HTTP) is then judged by comparing its Origin with a Host it never saw, and every change it makes is refused with 403. "+
		"Passing Host through is the better fix; otherwise give the address people open this server at, and never another service's", func(v string) error {
		trusted = append(trusted, v)
		return nil
	})
	flag.Parse()

	// First, so that it holds for everything said below.
	if err := setLogLevel(*logLevel); err != nil {
		return err
	}

	// Starting a process as another user needs privilege. Without it every
	// request would fail at its first file access, which is a confusing way to
	// discover a deployment mistake.
	if os.Geteuid() != 0 {
		return errors.New("must run as root: helpers are started as the requesting user")
	}
	// A shifted user namespace makes every uid mean a different number on disk,
	// so files would be written owned by somebody the roster does not name — and
	// nothing would fail at the time. It surfaces much later, as files their
	// owner cannot open.
	if err := helperpool.CheckIdentityMapping(); err != nil {
		if !*allowRemapped {
			return err
		}
		slog.Warn("starting with remapped uids because -allow-remapped-uids was given", "err", err)
	}

	// Resolve the helper up front for the same reason. This is an operator-
	// supplied executable, not anything from a request — no path from a user is
	// ever resolved in this process.
	binPath, err := exec.LookPath(*helperBin)
	if err != nil {
		return fmt.Errorf("helper binary %q: %w", *helperBin, err)
	}

	pool, err := helperpool.New(helperpool.Config{
		Bin:         binPath,
		Root:        *root,
		IdleTimeout: *idleTimeout,
		MaxHelpers:  *maxHelpers,
		CredsTTL:    *credsTTL,
		Settle:      helperpool.DefaultSettle,
	})
	if err != nil {
		return err
	}
	defer pool.Close()

	// Share links live outside the served tree on purpose: nas-design.md §7
	// requires the data volume to stay free of application state, because that
	// volume is what later becomes a shared filesystem several gateways mount.
	shares, err := share.NewFileStore(*sharesFile)
	if err != nil {
		return err
	}

	// The cookie-signing key is shared across replicas so a cookie one issues
	// verifies on another. An empty path leaves it to a random per-process key
	// (Sessions handles that), which is correct for a single replica only. The
	// read lives in the server package (with the other local-state file access)
	// so this command never resolves a path itself.
	cookieKey, err := server.ReadCookieKey(*cookieKeyFile)
	if err != nil {
		return err
	}

	// The interface is never served from this process: serving it means resolving
	// a request's path, and this process is root (internal/uiproc).
	var web http.Handler
	switch {
	case *uiDir != "" && *uiUpstream != "":
		return errors.New("-ui-dir and -ui-upstream are exclusive: one says where the interface is")
	case *uiUpstream != "":
		target, err := url.Parse(*uiUpstream)
		if err != nil || target.Scheme == "" || target.Host == "" {
			return fmt.Errorf("-ui-upstream %q: want an absolute URL like http://ui:8080", *uiUpstream)
		}
		web = uiproc.Proxy(target, nil)
	case *uiDir != "":
		creds, err := uiproc.ParseUser(*uiUser)
		if err != nil {
			return err
		}
		if *anonymousUser != "" {
			same, err := creds.SameUIDAs(*anonymousUser)
			if err != nil {
				return fmt.Errorf("-anonymous-user %q: %w", *anonymousUser, err)
			}
			if same {
				return fmt.Errorf("-ui-user %q is the same uid as -anonymous-user %q; give the interface a uid of its own, "+
					"or the two can signal and trace each other", *uiUser, *anonymousUser)
			}
		}
		self, err := os.Executable()
		if err != nil {
			return fmt.Errorf("cannot find this binary to start `darak ui`: %w", err)
		}
		sup, err := uiproc.Start(uiproc.Config{Bin: self, Dir: *uiDir, Creds: creds})
		if err != nil {
			return err
		}
		defer sup.Close()
		web = sup.Handler()
	}

	// Read now rather than per request: this process resolves no path of its own
	// once it is serving, and an operator who mistyped -brand-logo should find
	// out here instead of from a broken image.
	brand, err := server.LoadBrand(*brandName, *brandLogo)
	if err != nil {
		return err
	}

	// The operator surface is optional and off by nothing but an empty flag:
	// with no admin group there is no page, and every route behind it answers
	// exactly as it does for a signed-in user who is not an admin.
	// The live layer: permissions changed from the web, merged over the git
	// roster by usersync. Optional — without it, the web shows permissions and
	// changes them nowhere.
	var liveStore *live.Store
	if *liveOverlay != "" {
		liveStore, err = live.Open(*liveOverlay)
		if err != nil {
			return fmt.Errorf("live overlay at %s: %w", *liveOverlay, err)
		}
	}

	var adm *admin.Admin
	if *adminGroup != "" {
		adm, err = admin.New(admin.Config{
			Group:       *adminGroup,
			Root:        *root,
			Live:        liveStore,
			LiveStatus:  *liveStatus,
			UsersyncBin: *usersyncBin,
		})
		if err != nil {
			return err
		}
	}

	// The who-changed-what record. Two sources, because there are two ways in
	// and each already knows the AUTHENTICATED identity: smbd's full_audit for
	// SMB (including a mounted share, which is still SMB underneath), and
	// darak's own handlers for the web, which run as the session's user.
	//
	// There is no kernel-level option here worth reaching for: the audit
	// subsystem is not namespaced and a container cannot register with it, and
	// fanotify needs CAP_SYS_ADMIN and reports a pid rather than a name.
	var acts *activity.Store
	if *activityDir != "" {
		acts, err = activity.NewStore(*activityDir, *activityKeep)
		if err != nil {
			return err
		}
		defer acts.Close()
	}

	// Single sign-on, which is off unless an issuer is given.
	//
	// It adds a way to prove WHO somebody is. It adds no way to be allowed
	// anything: the account behind an assertion is looked up here, and whether
	// that account may sign in at all is still answered by the same tdbsam the
	// password path asks (nas-design.md ADR-2). So `status: disabled` in the
	// roster continues to close SMB, the password login and this one together.
	var (
		ssoProvider *sso.Provider
		logins      *identity.Logins
		ledger      server.Ledger
		journal     *identity.Journal
		gate        server.AccountGate
	)
	if *oidcIssuer != "" {
		secret := ""
		if *oidcSecretFile != "" {
			secret, err = sso.ReadSecret(*oidcSecretFile)
			if err != nil {
				return err
			}
		}
		ssoProvider, err = sso.New(sso.Config{
			Issuer:       *oidcIssuer,
			ClientID:     *oidcClientID,
			ClientSecret: secret,
			RedirectURL:  *oidcRedirect,
			Domains:      splitList(*oidcDomains),
		})
		if err != nil {
			return err
		}
		if *journalFile != "" {
			journal, err = identity.NewJournal(*journalFile)
			if err != nil {
				return err
			}
		}
		// A malformed record is fatal; see identity.OpenLogins.
		var imported []identity.Login
		logins, imported, err = identity.OpenLogins(*loginsFile, *oldPinsFile, *oidcIssuer)
		if err != nil {
			return err
		}
		for _, l := range imported {
			if err := journal.Append(identity.JournalEntry{
				Action: "import", Account: l.Account, Issuer: l.Issuer, Subject: l.Subject,
			}); err != nil {
				slog.Warn("could not record an identity change", "err", err, "account", l.Account)
			}
		}
		if len(imported) > 0 {
			slog.Info("brought who signed in to which account over from the old pins", "accounts", len(imported), "from", *oldPinsFile)
		}
		ledger = admin.NewLedger(run.Exec{}, *usersyncBin)
		theGate := auth.Gate{
			Resolver:   helperpool.NSSResolver{},
			Runner:     run.Exec{},
			PdbeditBin: "pdbedit",
		}
		gate = theGate

		// Discovery now rather than on the first click, so a mistyped issuer is
		// an error in the log at boot. It is a warning and not a failure: the
		// password path has to keep working, and it is needed most when the
		// provider is the thing that is down.
		warmCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := ssoProvider.Warm(warmCtx)
		cancel()
		if err != nil {
			slog.Warn("the identity provider could not be reached; SSO will retry, "+
				"and password sign-in is unaffected", "err", err)
		}
	}

	// Left nil as an interface and not as a nil *token.Checker in one, which
	// would read as configured.
	var (
		tokens  server.Tokens
		keyring server.Keyring

		terminal server.Terminal
	)
	if *tokenRoster != "" {
		if ssoProvider == nil {
			return errors.New("-token-roster requires -oidc-issuer: signing in is what links a key's owner to an account")
		}
		key, err := sso.ReadSecret(*tokenKeyFile)
		if err != nil {
			return fmt.Errorf("-token-roster-key-file: %w", err)
		}
		tc := token.Config{
			Roster: *tokenRoster, Key: key, Tenant: *tokenTenant, Group: *tokenGroup,
			App: *tokenApp, Account: *tokenAccount,
		}
		if *tokenAudience != "" {
			// An ID token is for a client, and every app has one for everybody who
			// uses it.
			if *tokenAudience == *oidcClientID {
				return errors.New("-token-audience is the client id; the API needs a name of its own, or an ID token would be taken for an access token")
			}
			tc.Issuer, tc.Audience = ssoProvider, *tokenAudience
		}
		checker, err := token.New(tc)
		if err != nil {
			return err
		}
		tokens = checker
		if *tokenAccount != "" {
			keyring = checker
			terminal = server.Terminal{App: *tokenApp, Account: *tokenAccount}
		}
	} else if *tokenAccount != "" || *tokenApp != "" || *tokenAudience != "" {
		return errors.New("-token-roster-app, -token-roster-account and -token-audience require -token-roster")
	}

	fs := &vfs.FS{Pool: pool}
	if adm != nil {
		// A reader group is a read-only mount of the team's folder inside the
		// reader's own folder, so a reader asking for teams/<team> has to be sent
		// there. The roster is what knows; the kernel still decides.
		fs.Reroute = adm.ReroutePath
		// A share is a read-write mount of one team's subdirectory in another
		// team's folder. Both ends are permission domains of their own, so the
		// trash stays on the near side of the mount boundary. So is a folder the
		// roster gives to another team where it is: its group is not the team's
		// around it, so that team's trash is not theirs to put anything in.
		fs.Shares = adm.DomainRoots
	}
	if acts != nil {
		fs.Record = func(ctx context.Context, user, action, p, to string) {
			key, app := server.Through(ctx)
			e := activity.Event{
				User: user, Action: activity.Action(action),
				Path: p, To: to, Source: activity.SourceWeb,
				Key: key, App: app,
			}
			// A failure to write the note must not fail the operation that
			// already succeeded -- so it is logged, loudly, and dropped.
			if err := acts.Record(e); err != nil {
				slog.Warn("could not record activity", "err", err, "user", user, "path", p)
			}
		}
	}

	srv, err := server.New(server.Config{
		FS:               fs,
		Activity:         acts,
		Tokens:           tokens,
		Keyring:          keyring,
		Terminal:         terminal,
		Shares:           shares,
		Admin:            adm,
		UI:               web,
		Brand:            brand,
		Auth:             auth.NTLM{Runner: run.Exec{}, Path: *ntlmAuthBin},
		Passwords:        &auth.PasswordStore{Runner: run.Exec{}, Path: *smbpasswdBin},
		SSO:              ssoProvider,
		Ledger:           ledger,
		Logins:           logins,
		Journal:          journal,
		Gate:             gate,
		SessionTTL:       *sessionTTL,
		SecureCookies:    *secureCookies,
		HSTS:             *hsts,
		TrustedOrigins:   trusted,
		CookieKey:        cookieKey,
		SessionEpochPath: *epochsFile,
		MaxUpload:        *maxUpload,
		FreeFailures:     *freeFailures,
		MaxWait:          *maxWait,
		ForwardedFor:     *forwardedFor,
		UploadIdle:       *uploadIdle,
		AnonymousUser:    *anonymousUser,
		Evict:            pool.Evict,
	})
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go housekeeping(ctx, pool, srv, shares)
	if acts != nil && *smbLog != "" {
		go acts.Tail(ctx.Done(), *smbLog, *root, func(err error) {
			slog.Warn("could not record an SMB activity event", "err", err)
		})
	}
	if adm != nil {
		go measureUsage(ctx, adm, *usageInterval)
	}

	h := &http.Server{
		Addr:    *addr,
		Handler: srv.Handler(),
		// A stalled client must not hold a helper slot open indefinitely, but an
		// upload can legitimately take a long time — so bound the handshake and
		// the headers, and leave the body to MaxUpload and UploadIdle.
		ReadHeaderTimeout: 20 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}

	// Half a TLS configuration is a deployment that silently serves plain HTTP
	// while everyone believes otherwise.
	if (*tlsCert == "") != (*tlsKey == "") {
		return errors.New("-tls-cert and -tls-key must be given together")
	}
	serveTLS := *tlsCert != ""
	if !serveTLS && *secureCookies {
		// Secure cookies are never sent over plain HTTP, so the session would be
		// issued and then never come back — a login that appears to work and does
		// nothing. Say so rather than letting it be debugged from scratch.
		slog.Warn("serving plain HTTP with -secure-cookies=true; put TLS in front of this, " +
			"or logins will succeed and no session will ever be sent back")
	}

	errc := make(chan error, 1)
	go func() {
		slog.Info("listening", "addr", *addr, "root", *root, "tls", serveTLS)
		var err error
		if serveTLS {
			err = h.ListenAndServeTLS(*tlsCert, *tlsKey)
		} else {
			err = h.ListenAndServe()
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		// From here a signal does what it does by itself. A long upload can hold
		// Shutdown for all of its time, and whoever asks again means now.
		stop()
		slog.Info("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return h.Shutdown(shutdownCtx)
	}
}

// splitList reads a comma-separated flag, dropping empties so a trailing comma
// does not become an entry nothing can ever match.
func splitList(s string) []string {
	out := []string{}
	for _, part := range strings.Split(s, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// housekeeping trims what would otherwise only grow.
//
// Both are also self-limiting on their own — the pool reaps before starting a
// helper, and an expired session never resolves — so this is about not holding
// processes and memory for a system that has gone quiet, not about correctness.
func housekeeping(ctx context.Context, pool *helperpool.Pool, srv *server.Server, shares *share.Store) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			pool.Reap()
			srv.Sessions().Sweep()
			srv.SweepSSO()
			if err := shares.Sweep(); err != nil {
				slog.Warn("could not persist the share store", "err", err)
			}
		}
	}
}

// measureUsage keeps the per-user usage report fresh.
//
// It runs here rather than inside the handler because measuring is the one
// operator query whose cost scales with the size of the data instead of the
// number of accounts. A request serves whatever the last pass produced, tagged
// with when that was, so the page stays responsive on a full and slow disk --
// which is precisely when someone opens it.
//
// The first pass runs immediately so the page is not empty for the first
// interval after a restart.
func measureUsage(ctx context.Context, adm *admin.Admin, every time.Duration) {
	for {
		adm.RefreshUsage(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}
