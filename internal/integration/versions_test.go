//go:build integration

package integration

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// Two team members have separate helpers. Both uploads must leave their
// contents recoverable even when the original name fills all 255 bytes.
func TestTeamCanRestoreBothReplacedVersions(t *testing.T) {
	_, trash := treeWorld(t)
	s := newStack(t)
	alice, bob := s.client("alice"), s.client("bob")
	const dir = "teams/team-a/versions"
	live := filepath.Join(dataRoot, dir)
	plantDir(t, live, aliceUID, teamGID, os.ModeSetgid|0o770)
	t.Cleanup(func() { os.RemoveAll(live) })
	name := strings.Repeat("가", 83) + "01.txt"
	plantFile(t, filepath.Join(live, name), "original", aliceUID, teamGID, 0o660)

	start := make(chan struct{})
	var writers sync.WaitGroup
	for author, client := range map[string]*http.Client{"alice": alice, "bob": bob} {
		req, err := http.NewRequest("PUT", s.url+"/api/files/"+dir+"/"+url.PathEscape(name), strings.NewReader(author))
		if err != nil {
			t.Fatal(err)
		}
		writers.Go(func() {
			<-start
			resp, err := client.Do(req)
			if err != nil {
				t.Errorf("%s: %v", author, err)
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent {
				body, _ := io.ReadAll(resp.Body)
				t.Errorf("%s PUT = %d %s", author, resp.StatusCode, body)
			}
		})
	}
	close(start)
	writers.Wait()

	entries, err := os.ReadDir(trash)
	if err != nil || len(entries) != 2 {
		t.Fatalf("team trash = %v, %v, want two entries", entries, err)
	}
	read := func(base string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(live, base))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	current := read(name)
	if current != "alice" && current != "bob" {
		t.Fatalf("current version = %q", current)
	}
	versions := []string{current}
	for i, entry := range entries {
		restored := fmt.Sprintf("restored-%d.txt", i)
		body := fmt.Sprintf(`{"dir":%q,"name":%q}`, dir, restored)
		resp := s.do(bob, "POST", "/api/restore/teams/team-a/.trash/"+url.PathEscape(entry.Name()), strings.NewReader(body))
		resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent {
			t.Fatalf("restore %q = %d", entry.Name(), resp.StatusCode)
		}
		wantGone(t, filepath.Join(trash, entry.Name()))
		versions = append(versions, read(restored))
	}
	slices.Sort(versions)
	if !slices.Equal(versions, []string{"alice", "bob", "original"}) {
		t.Errorf("current file and restored versions = %q", versions)
	}
}
