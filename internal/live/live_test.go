package live

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

var at = time.Date(2026, 12, 12, 14, 3, 0, 0, time.UTC)

func TestUpdateBumpsTheGenerationAndPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "roster.live.json")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	gen, err := s.Update(func(o *Overlay) (bool, error) {
		o.Set("team-a", Members, Entry{Name: "bob", Op: Add, By: "alice", At: at})
		return true, nil
	})
	if err != nil || gen != 1 {
		t.Fatalf("Update = %d, %v; want generation 1", gen, err)
	}
	// Nothing changed: no write, same generation.
	gen, err = s.Update(func(o *Overlay) (bool, error) { return false, nil })
	if err != nil || gen != 1 {
		t.Fatalf("no-op Update = %d, %v; want 1", gen, err)
	}

	// A second process sees what the first wrote.
	other, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	o, _ := other.Read()
	if o.Generation != 1 || len(o.Groups) != 1 || o.Groups[0].Members[0].Name != "bob" {
		t.Fatalf("reopened overlay = %+v", o)
	}
	b, _ := os.ReadFile(path)
	if !strings.Contains(string(b), `"op": "add"`) {
		t.Errorf("file is not the documented shape:\n%s", b)
	}
}

// Two stores on the same file — two replicas — must not erase each other's
// changes: each writes on top of the other's latest, not its own snapshot.
func TestConcurrentWritersDoNotLoseChanges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "roster.live.json")
	a, _ := Open(path)
	b, _ := Open(path)
	if _, err := a.Update(func(o *Overlay) (bool, error) {
		o.Set("team-a", Members, Entry{Name: "bob", Op: Add, At: at})
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
	gen, err := b.Update(func(o *Overlay) (bool, error) {
		o.Suspend(User{Name: "carol", At: at})
		return true, nil
	})
	if err != nil || gen != 2 {
		t.Fatalf("second writer: %d, %v", gen, err)
	}
	o, _ := a.Read()
	if len(o.Groups) != 1 || len(o.Users) != 1 {
		t.Fatalf("a change was lost: %+v", o)
	}
}

func TestOneEntryPerNameAndClearReturnsToGit(t *testing.T) {
	var o Overlay
	o.Set("team-a", Members, Entry{Name: "bob", Op: Add, At: at})
	o.Set("team-a", Members, Entry{Name: "bob", Op: Remove, At: at})
	if l := o.Groups[0].Members; len(l) != 1 || l[0].Op != Remove {
		t.Fatalf("members = %+v; want the latest decision only", l)
	}
	o.Clear("team-a", Members, "bob")
	if len(o.Groups) != 0 {
		t.Fatalf("an emptied group should leave the file: %+v", o.Groups)
	}
}

func TestPruneDropsWhatGitAgreesWith(t *testing.T) {
	var o Overlay
	o.Set("team-a", Members, Entry{Name: "bob", Op: Add, At: at})
	o.Set("team-a", Owners, Entry{Name: "bob", Op: Add, At: at})
	o.Set("gone", Members, Entry{Name: "x", Op: Add, At: at})
	o.Suspend(User{Name: "carol", At: at})
	o.Prune([]Issue{
		{Kind: IssueRedundant, Group: "team-a", Field: "members", Name: "bob"},
		{Kind: IssueDangling, Group: "gone"},
		{Kind: IssueRedundant, Field: "status", Name: "carol"}, // how usersync names an account
		{Kind: IssueInvalid, Group: "team-a", Field: "owners", Name: "bob"}, // kept: a person must look
	})
	if len(o.Groups) != 1 || len(o.Groups[0].Members) != 0 || len(o.Groups[0].Owners) != 1 {
		t.Errorf("groups after prune = %+v", o.Groups)
	}
	if len(o.Users) != 0 {
		t.Errorf("users after prune = %+v", o.Users)
	}
}

func TestReadStatusesAndApplied(t *testing.T) {
	dir := t.TempDir()
	if pods, err := ReadStatuses(filepath.Join(dir, "missing")); err != nil || pods != nil {
		t.Fatalf("missing dir = %v, %v", pods, err)
	}
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("usersync-smb.json", `{"name":"usersync-smb","generation":3,"ok":true,"closed_sessions":["carol"]}`)
	write("darak.json", `{"name":"darak","generation":2,"ok":true}`)
	write(".tmp-x.json", `garbage`)
	pods, err := ReadStatuses(dir)
	if err != nil || len(pods) != 2 || pods[0].Name != "darak" {
		t.Fatalf("pods = %+v, %v", pods, err)
	}
	if all, failed := Applied(pods, 3); all || failed {
		t.Errorf("darak is behind: all=%v failed=%v", all, failed)
	}
	write("darak.json", `{"name":"darak","generation":3,"ok":false,"error":"boom"}`)
	pods, _ = ReadStatuses(dir)
	if all, failed := Applied(pods, 3); all || !failed {
		t.Errorf("darak failed: all=%v failed=%v", all, failed)
	}
	write("darak.json", `{"name":"darak","generation":4,"ok":true}`)
	pods, _ = ReadStatuses(dir)
	if all, _ := Applied(pods, 3); !all {
		t.Errorf("both at or past 3: %+v", pods)
	}
	if all, failed := Applied(nil, 1); all || failed {
		t.Error("no reports must not read as applied")
	}
}

// What a team's owner is shown of a pod's report, field by field. A field that is
// added to it has to be put here by somebody, and is not shown until they say so
// in ForOwners as well.
func TestEveryFieldOfAReportIsClassifiedForOwners(t *testing.T) {
	const shown, replaced, withheld = "shown", "replaced", "withheld"
	classified := map[string]string{
		"Name":           replaced, // by a label
		"Generation":     shown,
		"RosterSHA256":   withheld,
		"At":             withheld,
		"OK":             shown,
		"Error":          replaced, // by a fixed word
		"ClosedSessions": withheld,
	}
	full := PodStatus{
		Name: "secret-pod", Generation: 7, RosterSHA256: "secret-sha", At: time.Date(1999, 1, 2, 3, 4, 5, 0, time.UTC),
		Error: "secret error", ClosedSessions: []string{"secret-account"},
	}
	v := reflect.ValueOf(full)
	for i := range v.NumField() {
		f := v.Type().Field(i)
		if classified[f.Name] == "" {
			t.Errorf("PodStatus.%s: is it for a team's owner? Say here, and in ForOwners if it is", f.Name)
		}
		if v.Field(i).IsZero() && f.Name != "OK" {
			t.Errorf("PodStatus.%s is not set below, so nothing is said of it", f.Name)
		}
	}

	b, err := json.Marshal(ForOwners([]PodStatus{full, {Name: "secret-other", Generation: 8, OK: true}}))
	if err != nil {
		t.Fatal(err)
	}
	const want = `[{"name":"서버 1","generation":7,"ok":false,"error":"적용하지 못했습니다"},{"name":"서버 2","generation":8,"ok":true}]`
	if string(b) != want {
		t.Errorf("an owner is shown\n %s, want\n %s", b, want)
	}
}
