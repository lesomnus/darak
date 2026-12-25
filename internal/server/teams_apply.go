package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/lesomnus/darak/internal/admin"
	"github.com/lesomnus/darak/internal/live"
)

// Permissions, changed live, with something to watch.
//
// A change is written to the live layer (internal/live) and darak's part is
// over; usersync in every pod merges it over the git roster and applies it
// within its poll interval, then says so in a status file. So a change answers
// with the live layer's GENERATION, and /api/teams/status streams each pod
// reaching it — "웹 반영 ✓ · SMB 반영 ✓ · 세션 종료 ✓" — from what the pods
// report rather than from what this server guesses.
//
// Two things a pod cannot do for darak are done here, at the moment of the
// change: a narrowed user's helper is ended (it holds the groups it started
// with), and a suspended user's web sessions are closed.

// handleTeamsApply writes a batch of membership changes as one generation.
//
//	POST /api/teams/apply  {"changes": [{"team": "...", "user": "...", "member": true|false}]}
//	→ 200 {"generation": N}
func (s *Server) handleTeamsApply(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Admin == nil {
		http.NotFound(w, r)
		return
	}
	var body struct {
		Changes []admin.MembershipChange `json:"changes"`
	}
	if err := decodeSmall(w, r, maxSmallBody, &body); err != nil {
		writeError(w, http.StatusBadRequest, "expected {\"changes\": [...]}")
		return
	}
	if len(body.Changes) == 0 {
		writeError(w, http.StatusBadRequest, "no changes")
		return
	}
	if len(body.Changes) > 256 {
		writeError(w, http.StatusBadRequest, "too many changes at once")
		return
	}
	gen, err := s.cfg.Admin.BatchSetTeamMembership(r.Context(), userOf(r), body.Changes)
	if writeLiveError(w, r, err) {
		return
	}
	for _, c := range body.Changes {
		if !c.Member {
			s.evict(c.User)
		}
	}
	slog.Info("live: membership changed", "by", userOf(r), "changes", len(body.Changes), "generation", gen)
	writeJSON(w, http.StatusOK, map[string]any{"generation": gen})
}

// handleTeamGrants changes owners and readers — and members, for an
// administrator who wants them in the same batch.
//
//	POST /api/teams/grants  {"grants": [{"team","field","name","on"}], "reason": "..."}
//	→ 200 {"generation": N}
func (s *Server) handleTeamGrants(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Admin == nil {
		http.NotFound(w, r)
		return
	}
	var body struct {
		Grants []admin.Grant `json:"grants"`
		Reason string        `json:"reason"`
	}
	if err := decodeSmall(w, r, maxSmallBody, &body); err != nil || len(body.Grants) == 0 {
		writeError(w, http.StatusBadRequest, "expected {\"grants\": [...]}")
		return
	}
	if len(body.Grants) > 256 {
		writeError(w, http.StatusBadRequest, "too many changes at once")
		return
	}
	gen, err := s.cfg.Admin.SetGrants(r.Context(), userOf(r), body.Grants, body.Reason)
	if writeLiveError(w, r, err) {
		return
	}
	for _, g := range body.Grants {
		if g.On {
			continue
		}
		switch g.Field {
		case live.Members:
			s.evict(g.Name)
		case live.Readers:
			// Everybody in the reader group loses the view.
			s.evictMembersOf(r.Context(), g.Name)
		}
	}
	slog.Info("live: grants changed", "by", userOf(r), "grants", len(body.Grants), "generation", gen)
	writeJSON(w, http.StatusOK, map[string]any{"generation": gen})
}

// handleSuspend stops or resumes an account from the live layer.
//
//	POST /api/admin/users/<user>/suspend  {"suspended": true|false, "reason": "..."}
//	→ 200 {"generation": N}
//	→ 503 where it was recorded but the sessions could not be closed
//
// Stopping is immediate on this server: the account's web sessions are closed
// and its helper ended before this answers. Everything else — tdbsam, NSS, open
// SMB sessions — is usersync's, in each pod, and shows up in the status stream.
func (s *Server) handleSuspend(w http.ResponseWriter, r *http.Request, name string, suspended *bool, reason string) {
	if suspended == nil {
		writeError(w, http.StatusBadRequest, "expected {\"suspended\": true|false}")
		return
	}
	if *suspended && name == userOf(r) {
		writeError(w, http.StatusConflict, "refusing to suspend your own account")
		return
	}
	var gen uint64
	var err error
	if *suspended {
		gen, err = s.cfg.Admin.Suspend(r.Context(), userOf(r), name, reason)
	} else {
		gen, err = s.cfg.Admin.Resume(r.Context(), userOf(r), name)
	}
	if writeLiveError(w, r, err) {
		return
	}
	var closeErr error
	if *suspended {
		// The other two do not wait on this: each shuts a way in of its own.
		closeErr = s.sessions.DeleteOthers(name, "")
		s.gates.suspended(name)
		s.evict(name)
	} else {
		s.gates.resumed(name)
	}
	slog.Info("live: account suspension changed", "by", userOf(r), "account", name,
		"suspended", *suspended, "generation", gen)
	if closeErr != nil {
		slog.Error("an account was suspended but its sessions could not be closed", "by", userOf(r), "account", name, "err", closeErr)
		sessionsStillOpen(w, "정지는 기록했습니다.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"generation": gen})
}

// writeLiveError answers a failed live change and reports whether it did.
func writeLiveError(w http.ResponseWriter, r *http.Request, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, admin.ErrNotOwner), errors.Is(err, admin.ErrNotAdmin):
		// 404, like the admin routes: a signed-in stranger learns nothing about
		// which teams exist or who owns them.
		http.NotFound(w, r)
	case errors.Is(err, admin.ErrUnknownUser):
		writeError(w, http.StatusNotFound, "no such managed account")
	case errors.Is(err, admin.ErrInvalidGrant):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, admin.ErrGitSuspended):
		writeError(w, http.StatusConflict, "roster(git)에서 정지된 계정입니다. 해제는 roster 변경으로만 할 수 있습니다.")
	case errors.Is(err, admin.ErrRosterMoved):
		// The person can only try again; the generations are for the operator,
		// who can tell a race from an overlay path that does not match.
		slog.Warn("live: change not written, the roster does not match the overlay", "by", userOf(r), "err", err)
		writeError(w, http.StatusConflict, "변경하는 동안 roster가 바뀌어 아무것도 기록하지 않았습니다. 다시 시도해 주세요.")
	case errors.Is(err, admin.ErrNoLive):
		writeError(w, http.StatusConflict, "이 서버에는 live 레이어가 설정되어 있지 않습니다. 권한은 roster에서만 바꿀 수 있습니다.")
	default:
		writeError(w, http.StatusServiceUnavailable, err.Error())
	}
	return true
}

func (s *Server) evict(user string) {
	if s.cfg.Evict != nil && user != "" {
		s.cfg.Evict(user)
	}
}

func (s *Server) evictMembersOf(ctx context.Context, group string) {
	d, err := s.cfg.Admin.Declaration(ctx)
	if err != nil {
		return
	}
	for _, g := range d.Groups {
		if g.Name == group {
			for _, m := range g.Members {
				s.evict(m)
			}
		}
	}
}

// mayFollowLive reports whether user may follow a change, as an administrator or
// as the owner of a team, and whether it is as the first — the same two answers
// the whoami routes give, asked once as the stream opens.
func (s *Server) mayFollowLive(ctx context.Context, user string) (may, admin bool, err error) {
	admin, err = s.cfg.Admin.IsAdmin(ctx, user)
	if err != nil || admin {
		return admin, admin, err
	}
	teams, err := s.cfg.Admin.OwnedTeams(ctx, user)
	return len(teams) > 0, false, err
}

// handleLiveStatus streams each pod applying a generation, as Server-Sent
// Events.
//
//	GET /api/teams/status?generation=N
//
// Every event carries every pod's report, so the page redraws from the latest
// one; the stream ends on "applied" (every pod at or past N, all well),
// "failed" (a pod at or past N reports an error), "unknown" (no pod reports at
// all — the deployment has no -live-status, or usersync predates it) or after
// two minutes with the last "pending". The change is written either way.
//
// It is for those who can make a change to follow: an administrator, or the
// owner of at least one team; to anybody else this is a 404. The reports name the
// pods, their errors and the accounts whose sessions were closed, in every team,
// so an owner is sent live.ForOwners of them.
func (s *Server) handleLiveStatus(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Admin == nil {
		http.NotFound(w, r)
		return
	}
	may, admin, err := s.mayFollowLive(r.Context(), userOf(r))
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "cannot check who may read this right now")
		return
	}
	if !may {
		http.NotFound(w, r)
		return
	}
	gen, err := strconv.ParseUint(r.URL.Query().Get("generation"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "expected ?generation=N")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Connection", "keep-alive")

	send := func(stage string, pods []live.PodStatus) {
		if pods == nil {
			pods = []live.PodStatus{}
		}
		var view any = live.ForOwners(pods)
		if admin {
			view = pods
		}
		b, _ := json.Marshal(map[string]any{"stage": stage, "generation": gen, "pods": view})
		fmt.Fprintf(w, "data: %s\n\n", b)
		flusher.Flush()
	}
	// check emits the current state and reports whether the stream is over.
	check := func() bool {
		all, failed, pods, err := s.cfg.Admin.Applied(gen)
		switch {
		case err != nil:
			send("unknown", nil)
			return true
		case len(pods) == 0:
			send("unknown", pods)
			return true
		case failed:
			send("failed", pods)
			return true
		case all:
			send("applied", pods)
			return true
		}
		send("pending", pods)
		return false
	}

	if check() {
		return
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	deadline := time.NewTimer(2 * time.Minute)
	defer deadline.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-deadline.C:
			return
		case <-ticker.C:
			if check() {
				return
			}
		}
	}
}

// handleAdminLive reports the live layer, what each pod applied, and the
// effective roster as usersync renders it.
//
//	GET /api/admin/live
func (s *Server) handleAdminLive(w http.ResponseWriter, r *http.Request) {
	st, err := s.cfg.Admin.Live(r.Context())
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, st)
}
