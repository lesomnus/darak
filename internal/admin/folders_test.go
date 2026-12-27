package admin

import (
	"context"
	"slices"
	"testing"
)

const folderRoster = `{"schema":2,"groups":[
	{"name":"public","gid":19999,"members":["alice"],"anonymous":"read","folders":[
		{"path":"reports","group":"team-a"},
		{"path":"deep/er","group":"team-a"},
		{"path":"../etc","group":"team-a"},
		{"path":"/abs","group":"team-a"},
		{"path":"x/.trash","group":"team-a"},
		{"path":"gone","group":"nobody"}
	],"shares":[{"path":"lent","to":"team-a","at":"from-public"}]},
	{"name":"team-a","gid":10001,"members":["bob"]}
],"users":[{"name":"alice","uid":3001},{"name":"bob","uid":3002}]}`

func folderAdmin(t *testing.T, roster string) *Admin {
	t.Helper()
	return newTestAdmin(t, &fakeRunner{out: map[string]string{"usersync roster": roster}}, fakeResolver{})
}

func TestFolderRootsDropMalformed(t *testing.T) {
	got := folderAdmin(t, folderRoster).FolderRoots(context.Background())
	want := []string{"teams/public/reports", "teams/public/deep/er"}
	if !slices.Equal(got, want) {
		t.Errorf("FolderRoots() = %v; want %v", got, want)
	}
}

func TestDomainRootsAreSharesAndFolders(t *testing.T) {
	got := folderAdmin(t, folderRoster).DomainRoots(context.Background())
	want := []string{
		"teams/public/lent", "teams/team-a/from-public",
		"teams/public/reports", "teams/public/deep/er",
	}
	if !slices.Equal(got, want) {
		t.Errorf("DomainRoots() = %v; want %v", got, want)
	}
}

// A roster from a usersync that prints no folders is one with none.
func TestFolderRootsWithoutAny(t *testing.T) {
	if got := shareAdmin(t).FolderRoots(context.Background()); len(got) != 0 {
		t.Errorf("FolderRoots() = %v; want none", got)
	}
}
