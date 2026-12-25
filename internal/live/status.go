//darak:local-state
//
// This file reads a directory the operator names with -live-status, which the
// rest of the server must never do. It qualifies for the same reason the share
// store does: the directory is a flag, not anything a request supplies, it is
// outside the served tree, and no user owns what is in it — usersync in each
// pod writes one file there saying what it last applied. The files are read,
// never written, and their contents are never used as a path.
//
// See internal/lint for the check this marker is read by.

package live

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// PodStatus is what one pod's usersync reports after each reconcile cycle
// (usersync watch --status-dir). It is the only way to know a change has
// actually been applied: the overlay file landing says what is wanted, this
// says what each pod did with it.
type PodStatus struct {
	Name         string    `json:"name"`
	Generation   uint64    `json:"generation"`
	RosterSHA256 string    `json:"roster_sha256"`
	At           time.Time `json:"at"`
	OK           bool      `json:"ok"`
	Error        string    `json:"error,omitempty"`
	// ClosedSessions names the accounts whose SMB sessions that cycle ended,
	// because their access narrowed. A revocation is not complete until those
	// are gone: smbd fixes a connection's groups when it is made.
	ClosedSessions []string `json:"closed_sessions,omitempty"`
}

// OwnerPodStatus is what a team's owner who is no administrator is shown of a
// PodStatus: enough to follow a change of their own until it is everywhere.
type OwnerPodStatus struct {
	// Name tells this pod from the others in the same report, and says nothing
	// of which it is.
	Name       string `json:"name"`
	Generation uint64 `json:"generation"`
	OK         bool   `json:"ok"`
	// Error is there when the pod failed, and says no more than that.
	Error string `json:"error,omitempty"`
}

// ownerPodFailed is all an owner is told of a pod's error. What usersync says
// names paths, shares and accounts, and whoever can do something about it is an
// administrator, who reads the original.
const ownerPodFailed = "적용하지 못했습니다"

// ForOwners is pods as an owner is shown them.
//
// A report is about everything the pod did, for every team: ClosedSessions
// names the accounts whose access narrowed anywhere, and an owner's say ends at
// their own team. This is the one place that decides what they are given, and it
// names what that is, in a type of its own. So a field added to PodStatus stays
// with administrators until somebody puts it here, and a test asks them to
// decide.
//
// The labels are by place, and pods come sorted by name, so a pod keeps its own
// for as long as the same ones report.
func ForOwners(pods []PodStatus) []OwnerPodStatus {
	out := make([]OwnerPodStatus, 0, len(pods))
	for i, p := range pods {
		o := OwnerPodStatus{Name: fmt.Sprintf("서버 %d", i+1), Generation: p.Generation, OK: p.OK}
		if !p.OK {
			o.Error = ownerPodFailed
		}
		out = append(out, o)
	}
	return out
}

// maxStatusFiles bounds what a misconfigured directory can make this read.
const maxStatusFiles = 32

// ReadStatuses returns every pod's last report, sorted by name. A directory
// that does not exist yet is no reports, not an error — the pods may simply
// not have run a cycle with the flag. A file that does not parse is reported
// as a failed pod rather than skipped, so a broken reporter is visible.
func ReadStatuses(dir string) ([]PodStatus, error) {
	if dir == "" {
		return nil, nil
	}
	ents, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []PodStatus
	for _, e := range ents {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".json") || strings.HasPrefix(name, ".") {
			continue
		}
		if len(out) == maxStatusFiles {
			break
		}
		pod := strings.TrimSuffix(name, ".json")
		b, err := os.ReadFile(filepath.Join(dir, name))
		var st PodStatus
		if err == nil {
			err = json.Unmarshal(b, &st)
		}
		if err != nil {
			out = append(out, PodStatus{Name: pod, Error: "상태 파일을 읽을 수 없습니다: " + err.Error()})
			continue
		}
		if st.Name == "" {
			st.Name = pod
		}
		out = append(out, st)
	}
	slices.SortFunc(out, func(a, b PodStatus) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// Applied reports whether every pod has applied generation gen successfully,
// and whether any has failed at or past it. With no pods reporting, neither is
// true — the caller says it cannot tell, rather than claiming success.
func Applied(pods []PodStatus, gen uint64) (all bool, failed bool) {
	if len(pods) == 0 {
		return false, false
	}
	all = true
	for _, p := range pods {
		if p.Generation < gen {
			all = false
			continue
		}
		if !p.OK {
			all, failed = false, true
		}
	}
	return all, failed
}
