package domain

import (
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite testdata golden files")

// who is a kind of principal in the truth table.
type who string

const (
	anon            who = "anon"
	admin           who = "admin"
	ownerUser       who = "owner-user"
	owningMember    who = "owning-team-member"
	sharingMember   who = "sharing-team-member"
	otherTeamMember who = "other-team-member"
	unrelated       who = "unrelated-user"
	departedCreator who = "departed-creator"
)

var everyone = []who{anon, admin, ownerUser, owningMember, sharingMember, otherTeamMember, unrelated, departedCreator}

// Team "to" owns team projects, team "ts" is the team of every level with
// team visibility, and team "tx" appears nowhere on the chain. The departed
// creator made the artifact and has since left team "to".
var principals = map[who]*Principal{
	anon:            nil,
	admin:           {Admin: true},
	ownerUser:       {User: "owner"},
	owningMember:    {User: "member", Teams: []TeamID{"to"}},
	sharingMember:   {User: "sharer", Teams: []TeamID{"ts"}},
	otherTeamMember: {User: "other", Teams: []TeamID{"tx"}},
	unrelated:       {User: "stranger"},
	departedCreator: {User: "creator"},
}

var owners = map[string]ProjectOwner{"user": UserOwner("owner"), "team": TeamOwner("to")}

// levelAdmits is V3 written out one level at a time: whom each visibility
// admits under a user-owned and a team-owned project. Admin and grants sit
// outside the levels.
var levelAdmits = map[Visibility]map[string][]who{
	VisInherit: {"user": everyone, "team": everyone},
	VisPublic:  {"user": everyone, "team": everyone},
	VisOwner:   {"user": {ownerUser}, "team": {owningMember}},
	VisTeam:    {"user": {ownerUser, sharingMember}, "team": {owningMember, sharingMember}},
}

func owned(w who, ownerKind string) bool {
	return (w == ownerUser && ownerKind == "user") || (w == owningMember && ownerKind == "team")
}

func yn(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// TestAccessTruthTable checks the resolver against V3, V4, V7 and V10 for
// every visibility at each of three levels, both owner kinds, every kind of
// principal, and with and without a grant. testdata/access_truth_table.golden
// holds every row for review; go test -run TruthTable -update rewrites it.
func TestAccessTruthTable(t *testing.T) {
	containerVis := []Visibility{VisInherit, VisPublic, VisTeam, VisOwner}
	artifactVis := []Visibility{VisPublic, VisTeam, VisOwner}
	var rows []string
	for _, ownerKind := range []string{"user", "team"} {
		for _, pv := range containerVis {
			for _, fv := range containerVis {
				for _, av := range artifactVis {
					levels := []Visibility{av, fv, pv}
					chain := make([]Node, len(levels))
					for i, kind := range []NodeKind{KindArtifact, KindFolder, KindProject} {
						chain[i] = Node{Kind: kind, Owner: owners[ownerKind], Visibility: levels[i]}
						if levels[i] == VisTeam {
							chain[i].Team = "ts"
						}
					}
					restricted := false
					for _, v := range levels {
						restricted = restricted || v == VisTeam || v == VisOwner
					}
					if got := EffectivePublic(chain); got == restricted {
						t.Errorf("EffectivePublic %v = %v", levels, got)
					}
					for _, w := range everyone {
						p := principals[w]
						admitted := true
						for _, v := range levels {
							admitted = admitted && slices.Contains(levelAdmits[v][ownerKind], w)
						}
						shared := w == sharingMember && slices.Contains(levels, VisTeam)
						wantDiscover := w == admin || (w != anon && admitted && (owned(w, ownerKind) || shared))
						wantWrite := w == admin || owned(w, ownerKind)
						wantGrant := owned(w, ownerKind)
						var principal Principal
						if p != nil {
							principal = *p
						}
						for _, grant := range []GrantState{NoGrant, WithGrant} {
							wantRead := w == admin || bool(grant) || admitted
							if got := Access(p, chain, grant); got != wantRead {
								t.Errorf("Access(%s, owner=%s %v, grant=%v) = %v, want %v", w, ownerKind, levels, grant, got, wantRead)
							}
							if w != anon {
								if got := Discoverable(principal, chain); got != wantDiscover {
									t.Errorf("Discoverable(%s, owner=%s %v) = %v", w, ownerKind, levels, got)
								}
								if got := CanWrite(principal, chain); got != wantWrite {
									t.Errorf("CanWrite(%s, owner=%s) = %v", w, ownerKind, got)
								}
								if got := CanGrant(principal, chain); got != wantGrant {
									t.Errorf("CanGrant(%s, owner=%s) = %v", w, ownerKind, got)
								}
							}
							rows = append(rows, fmt.Sprintf("owner=%s project=%s folder=%s artifact=%s who=%s grant=%s read=%s discover=%s write=%s grant-create=%s public=%s",
								ownerKind, pv, fv, av, w, yn(bool(grant)), yn(wantRead), yn(wantDiscover && w != anon), yn(wantWrite && w != anon), yn(wantGrant), yn(!restricted)))
						}
					}
				}
			}
		}
	}
	golden := strings.Join(rows, "\n") + "\n"
	const path = "testdata/access_truth_table.golden"
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(golden), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(want) != golden {
		t.Errorf("%s differs from the generated table; rerun with -update and review the diff", path)
	}
	if len(rows) != 2*4*4*3*len(everyone)*2 {
		t.Fatalf("%d rows", len(rows))
	}
}

func TestGrantOpensOnlyItsArtifact(t *testing.T) {
	folder := []Node{
		{Kind: KindFolder, Owner: UserOwner("o"), Visibility: VisOwner},
		{Kind: KindProject, Owner: UserOwner("o"), Visibility: VisInherit},
	}
	if Access(nil, folder, WithGrant) {
		t.Fatal("a grant opened a folder")
	}
	if Access(nil, nil, WithGrant) {
		t.Fatal("a grant opened an empty chain")
	}
}

func TestParseNodeVisibility(t *testing.T) {
	if _, err := ParseNodeVisibility(KindArtifact, "inherit"); err == nil {
		t.Fatal("artifact took inherit")
	}
	for _, kind := range []NodeKind{KindProject, KindFolder} {
		if v, err := ParseNodeVisibility(kind, "inherit"); err != nil || v != VisInherit {
			t.Fatalf("%s inherit: %v %v", kind, v, err)
		}
	}
	if _, err := ParseNodeVisibility(KindFolder, "everyone"); err == nil {
		t.Fatal("unknown visibility accepted")
	}
}

func TestVisibilityCheck(t *testing.T) {
	if VisTeam.Check("") == nil {
		t.Fatal("team visibility needs team id")
	}
	if VisPublic.Check("t") == nil {
		t.Fatal("public cannot carry team id")
	}
	if err := VisOwner.Check(""); err != nil {
		t.Fatal(err)
	}
}
