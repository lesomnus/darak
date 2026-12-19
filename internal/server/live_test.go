package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lesomnus/darak/internal/admin"
	"github.com/lesomnus/darak/internal/live"
	"github.com/lesomnus/darak/internal/vfs"
)

// liveHarness is adminHarness with the live layer's two directories real: an
// overlay for darak to write and a status directory for "pods" to report in.
func liveHarness(t *testing.T, opts ...func(*Config)) (*harness, *live.Store, string, *[]string) {
	t.Helper()
	h, run := adminHarness(t)
	store := liveStore(t)
	statusDir := t.TempDir()
	var mu sync.Mutex
	evicted := &[]string{}
	adm, err := admin.New(admin.Config{
		Root: h.root, Runner: run, Live: store, LiveStatus: statusDir,
		Resolver: mapResolver{
			"alice": {UID: 3001, GID: 3001, Groups: []uint32{3001, 2000}},
			"bob":   {UID: 3002, GID: 3002, Groups: []uint32{3002, 10001}},
			"carol": {UID: 3003, GID: 3003, Groups: []uint32{3003}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	run.out["usersync roster --annotated"] = "# effective\ngroups: []\n"
	cfg := Config{
		FS: &vfs.FS{Pool: h.doer}, Auth: fakeAuth{ok: true}, Admin: adm,
		Evict: func(u string) { mu.Lock(); *evicted = append(*evicted, u); mu.Unlock() },
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	h.srv = s.Handler()
	return h, store, statusDir, evicted
}

func report(t *testing.T, dir, pod string, gen uint64, ok bool, closed ...string) {
	t.Helper()
	b, _ := json.Marshal(live.PodStatus{Name: pod, Generation: gen, OK: ok, ClosedSessions: closed, At: time.Now()})
	if err := os.WriteFile(filepath.Join(dir, pod+".json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSuspendWritesTheLiveLayerAndEndsTheHelper(t *testing.T) {
	h, store, _, evicted := liveHarness(t)
	alice := h.login("alice")

	rec := h.do("POST", "/api/admin/users/bob/suspend", strings.NewReader(`{"suspended":true,"reason":"퇴사"}`), alice)
	if rec.Code != http.StatusOK {
		t.Fatalf("suspend = %d %s", rec.Code, rec.Body)
	}
	o, _ := store.Read()
	if len(o.Users) != 1 || o.Users[0].Name != "bob" || o.Users[0].By != "alice" {
		t.Fatalf("overlay = %+v", o)
	}
	if len(*evicted) != 1 || (*evicted)[0] != "bob" {
		t.Errorf("evicted = %v, want bob's helper ended", *evicted)
	}
	// Not yourself.
	if rec := h.do("POST", "/api/admin/users/alice/suspend", strings.NewReader(`{"suspended":true}`), alice); rec.Code != http.StatusConflict {
		t.Errorf("self-suspend = %d, want 409", rec.Code)
	}
	// Not an owner.
	bob := h.login("bob")
	if rec := h.do("POST", "/api/admin/users/carol/suspend", strings.NewReader(`{"suspended":true}`), bob); rec.Code != http.StatusNotFound {
		t.Errorf("owner suspending = %d, want 404", rec.Code)
	}
}

func TestReaderRevocationEndsEveryReadersHelper(t *testing.T) {
	h, _, _, evicted := liveHarness(t)
	alice := h.login("alice")
	// Revoking team-a as a reader of team-b ends the helper of everybody in
	// team-a — they held the view's group in it. (The harness roster has no such
	// reader, so the write is a no-op; ending a helper needlessly costs one
	// respawn, and is done regardless.)
	rec := h.do("POST", "/api/teams/grants", strings.NewReader(
		`{"grants":[{"team":"team-b","field":"readers","name":"team-a","on":false}]}`), alice)
	if rec.Code != http.StatusOK {
		t.Fatalf("grants = %d %s", rec.Code, rec.Body)
	}
	if len(*evicted) != 1 || (*evicted)[0] != "bob" {
		t.Errorf("evicted = %v, want team-a's member bob", *evicted)
	}
}

// The status stream follows what the pods report — not what this server hopes.
func TestStatusStreamFollowsThePods(t *testing.T) {
	h, _, dir, _ := liveHarness(t)
	alice := h.login("alice")
	stages := func(gen string) []string {
		req := httptest.NewRequest("GET", "/api/teams/status?generation="+gen, nil)
		req.AddCookie(alice)
		rec := httptest.NewRecorder()
		h.srv.ServeHTTP(rec, req)
		var out []string
		for _, line := range strings.Split(rec.Body.String(), "\n") {
			if rest, ok := strings.CutPrefix(line, "data: "); ok {
				var ev struct{ Stage string }
				_ = json.Unmarshal([]byte(rest), &ev)
				out = append(out, ev.Stage)
			}
		}
		return out
	}
	if got := stages("1"); len(got) != 1 || got[0] != "unknown" {
		t.Errorf("no pods reporting = %v, want [unknown]", got)
	}
	report(t, dir, "usersync-smb", 1, true, "carol")
	report(t, dir, "darak", 1, true)
	if got := stages("1"); len(got) != 1 || got[0] != "applied" {
		t.Errorf("both at 1 = %v, want [applied]", got)
	}
	report(t, dir, "darak", 2, false)
	if got := stages("2"); len(got) != 1 || got[0] != "failed" {
		t.Errorf("a pod failed at 2 = %v, want [failed]", got)
	}
	if rec := h.do("GET", "/api/teams/status?generation=x", nil, alice); rec.Code != http.StatusBadRequest {
		t.Errorf("bad generation = %d", rec.Code)
	}
}

func TestAdminLiveReportsEverything(t *testing.T) {
	h, _, dir, _ := liveHarness(t)
	alice := h.login("alice")
	report(t, dir, "usersync-smb", 0, true)
	rec := h.do("GET", "/api/admin/live", nil, alice)
	if rec.Code != http.StatusOK {
		t.Fatalf("live = %d %s", rec.Code, rec.Body)
	}
	var st admin.LiveState
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if !st.Enabled || len(st.Pods) != 1 || !strings.Contains(st.Effective, "# effective") {
		t.Errorf("live = %+v", st)
	}
}
